package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/ayflying/pvn/pkg/netmapclient"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/transport"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
)

func TestDirectPreferredWithoutBreakingPrivateRelay(t *testing.T) {
	a, b, r := relayTestHost(t), relayTestHost(t), relayTestHost(t)
	relay, err := relayv2.New(r)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info := peer.AddrInfo{ID: r.ID(), Addrs: r.Addrs()}
	if _, err := client.Reserve(ctx, b, info); err != nil {
		t.Fatal(err)
	}
	const proto = "/lanet/direct-preference/1"
	b.SetStreamHandler(proto, func(st network.Stream) { defer st.Close(); _, _ = io.Copy(st, st) })
	s := New(a, nil, &listRelaySource{peers: []peer.AddrInfo{info}})
	defer s.Close()
	old, err := s.openViaRelay(ctx, b.ID(), proto)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	protos := []libprotocol.ID{proto}
	if st, err := s.OpenExistingDirect(ctx, b.ID(), protos); err == nil {
		st.Close()
		t.Fatal("unexpected relay or new dial")
	}
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	direct, err := s.openStream(ctx, b.ID(), proto)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	if hasCircuit(direct.Conn().RemoteMultiaddr()) {
		t.Fatal("private relay beat direct")
	}
	upgrade, err := s.OpenExistingDirect(ctx, b.ID(), protos)
	if err != nil {
		t.Fatal(err)
	}
	defer upgrade.Close()
	if hasCircuit(upgrade.Conn().RemoteMultiaddr()) {
		t.Fatal("upgrade chose relay")
	}
	s.recordFailure(b.ID(), pathKey(direct.Conn()), errors.New("bad direct"))
	if st, err := s.OpenExistingDirect(ctx, b.ID(), protos); err == nil {
		st.Close()
		t.Fatal("upgraded to blocked path")
	}
	_ = old.SetDeadline(time.Now().Add(time.Second))
	if _, err := old.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	var buf [2]byte
	if _, err := io.ReadFull(old, buf[:]); err != nil || string(buf[:]) != "ok" {
		t.Fatalf("old relay lost: %v", err)
	}
}

type stalledHost struct {
	host.Host
	net network.Network
}

func (h stalledHost) Network() network.Network { return h.net }
func (h stalledHost) Connect(ctx context.Context, _ peer.AddrInfo) error {
	<-ctx.Done()
	return ctx.Err()
}

type timedRelayNetwork struct {
	orderedTunnelNetwork
	t transport.Transport
}

func (n timedRelayNetwork) TransportForDialing(ma.Multiaddr) transport.Transport { return n.t }

type timedRelayTransport struct {
	transport.Transport
	calls     []string
	deadlines []time.Time
}

func (r *timedRelayTransport) Dial(ctx context.Context, addr ma.Multiaddr, _ peer.ID) (transport.CapableConn, error) {
	r.calls = append(r.calls, addressKey(addr))
	d, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, d)
	if len(r.calls) < 3 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("last candidate reached")
}

func TestShortDeadlineStillAttemptsRelayAddressesAndNextPeer(t *testing.T) {
	a, b, r1, r2 := relayTestHost(t), relayTestHost(t), relayTestHost(t), relayTestHost(t)
	tr := &timedRelayTransport{}
	bad := &blackholeTunnelConn{id: "stalled"}
	net := timedRelayNetwork{orderedTunnelNetwork{Network: a.Network(), list: []network.Conn{bad}}, tr}
	source := &listRelaySource{peers: []peer.AddrInfo{
		{ID: r1.ID(), Addrs: []ma.Multiaddr{ma.StringCast("/ip4/127.0.0.1/tcp/3001"), ma.StringCast("/ip4/127.0.0.1/tcp/3002")}},
		{ID: r2.ID(), Addrs: r2.Addrs()},
	}}
	for len(source.peers) < 10 {
		source.peers = append(source.peers, peer.AddrInfo{})
	}
	s := New(stalledHost{a, net}, &fakeNetmap{routes: []netmapclient.Route{{VirtualIP: "10.7.0.2", PeerID: b.ID().String()}}}, source)
	defer s.Close()
	start := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(1800*time.Millisecond))
	defer cancel()
	if _, _, err := s.OpenStreamToVirtualIP(ctx, "10.7.0.2"); err == nil {
		t.Fatal("unexpected success")
	}
	if ctx.Err() != nil || len(tr.calls) != 3 || tr.calls[0] != tr.calls[1] || tr.calls[1] == tr.calls[2] {
		t.Fatalf("fallback starved: %v %v", tr.calls, ctx.Err())
	}
	if tr.deadlines[1].Sub(start) < 1400*time.Millisecond || !tr.deadlines[0].Before(tr.deadlines[1]) || !tr.deadlines[1].Before(tr.deadlines[2]) {
		t.Fatalf("bad budget distribution: %v", tr.deadlines)
	}
}

func TestPathCapacityReclaimsOnlyInactiveExpiredRecord(t *testing.T) {
	s := New(nil, nil, nil)
	id := peer.ID("moving")
	for i := 0; i < maxPeerPaths; i++ {
		s.recordFailure(id, fmt.Sprint(i), errors.New("timeout"))
	}
	st := s.retry.peers[id]
	if !s.pathBlocked(id, "new") {
		t.Fatal("bypassed live cooldown")
	}
	st.activeConn = "active"
	st.paths["0"].ConnID = "active"
	st.paths["0"].RetryAfter = time.Time{}
	if !s.pathBlocked(id, "new") {
		t.Fatal("active record reclaimable")
	}
	st.paths["1"].RetryAfter = time.Time{}
	if s.pathBlocked(id, "new") || len(st.paths) != maxPeerPaths {
		t.Fatal("stale path not reusable or prematurely removed")
	}
	s.recordFailure(id, "new", errors.New("timeout"))
	if len(st.paths) != maxPeerPaths || st.paths["1"] != nil || st.paths["new"] == nil || st.paths["0"] == nil {
		t.Fatal("incorrect eviction")
	}
}
