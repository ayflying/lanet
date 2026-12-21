package tunnel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"testing"
	"time"

	netmapclient "github.com/ayflying/pvn/pkg/netmapclient"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
)

type fakeNetmap struct {
	routes []netmapclient.Route
}

func (f *fakeNetmap) Refresh(ctx context.Context) (netmapclient.Snapshot, error) {
	return netmapclient.Snapshot{}, nil
}
func (f *fakeNetmap) Current() netmapclient.Snapshot { return netmapclient.Snapshot{} }
func (f *fakeNetmap) Routes() []netmapclient.Route   { return f.routes }
func (f *fakeNetmap) Resolve(virtualIP string) (netmapclient.Route, bool) {
	var match netmapclient.Route
	found := false
	for _, route := range f.routes {
		if route.VirtualIP != virtualIP && route.VirtualIPv6 != virtualIP {
			continue
		}
		if found {
			return netmapclient.Route{}, false
		}
		match = route
		found = true
	}
	return match, found
}
func (f *fakeNetmap) Announce(ctx context.Context, addrs []string) error  { return nil }
func (f *fakeNetmap) RunLoop(ctx context.Context, interval time.Duration) {}

type fakeRelaySource struct{}

func (fakeRelaySource) Candidates(ctx context.Context, number int) ([]peer.AddrInfo, error) {
	return nil, nil
}

func newTestHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		t.Fatalf("create test host: %v", err)
	}
	return h
}

func TestPathRecordsCapacityAndExpiry(t *testing.T) {
	s := New(nil, nil, nil)
	for i := 0; i < 5000; i++ {
		s.markRelay(fmt.Sprint(i), false)
	}
	if len(s.relayUsed) != maxPathRecords {
		t.Fatalf("历史记录数量%d", len(s.relayUsed))
	}
	s.relayUsed["expired"] = pathRecord{at: time.Now().Add(-pathRecordTTL)}
	s.markRelay("fresh", true)
	if _, ok := s.relayUsed["expired"]; ok {
		t.Fatal("过期记录未清理")
	}
	if len(s.relayUsed) > maxPathRecords {
		t.Fatal("清理后仍超限")
	}
}

type gatedRelaySource struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *gatedRelaySource) Candidates(ctx context.Context, _ int) ([]peer.AddrInfo, error) {
	r.once.Do(func() { close(r.entered) })
	select {
	case <-r.release:
		return nil, errors.New("relay unavailable")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestConcurrentDifferentProtocolsDoNotShareStreamError(t *testing.T) {
	a, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const supported libprotocol.ID = "/lanet/test/supported/1"
	const unsupported libprotocol.ID = "/lanet/test/unsupported/1"
	b.SetStreamHandler(supported, func(st network.Stream) { _ = st.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	relay := &gatedRelaySource{entered: make(chan struct{}), release: make(chan struct{})}
	s := New(a, &fakeNetmap{routes: []netmapclient.Route{{VirtualIP: "10.7.0.2", PeerID: b.ID().String()}}}, relay)
	first := make(chan error, 1)
	go func() {
		st, _, err := s.OpenStreamToVirtualIPProtocol(ctx, "10.7.0.2", unsupported)
		if st != nil {
			_ = st.Close()
		}
		first <- err
	}()
	second := make(chan error, 1)
	go func() {
		st, _, err := s.OpenStreamToVirtualIPProtocol(ctx, "10.7.0.2", supported)
		if st != nil {
			_ = st.Close()
		}
		second <- err
	}()
	close(relay.release)
	if err := <-first; err == nil {
		t.Fatal("不支持的协议意外成功")
	}
	if err := <-second; err != nil {
		t.Fatalf("支持的协议被先发错误污染: %v", err)
	}
}

func TestFreshDirectProtocolRejectionSkipsRelayAndBackoff(t *testing.T) {
	a, b := relayTestHost(t), relayTestHost(t)
	a.Peerstore().AddAddrs(b.ID(), b.Addrs(), peerstore.TempAddrTTL)
	relays := &listRelaySource{}
	s := New(a, &fakeNetmap{routes: []netmapclient.Route{{VirtualIP: "10.7.0.2", PeerID: b.ID().String()}}}, relays)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := s.OpenStreamToVirtualIPProtocol(ctx, "10.7.0.2", "/lanet/test/unsupported/1")
	if !protocolRejected(err) || relays.requested != 0 || s.retry.peers[b.ID()].failures != 0 {
		t.Fatalf("protocol rejection treated as dial failure: %v, relay request=%d, state=%+v", err, relays.requested, s.retry.peers[b.ID()])
	}
}

func TestRelayLookupCancellationPreservesContextError(t *testing.T) {
	a, b := relayTestHost(t), relayTestHost(t)
	relays := &gatedRelaySource{entered: make(chan struct{})}
	s := New(a, &fakeNetmap{routes: []netmapclient.Route{{VirtualIP: "10.7.0.2", PeerID: b.ID().String()}}}, relays)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := s.OpenStreamToVirtualIP(ctx, "10.7.0.2")
		done <- err
	}()
	select {
	case <-relays.entered:
		cancel()
	case <-ctx.Done():
		t.Fatal("relay lookup not started")
	}
	if err := <-done; !errors.Is(err, context.Canceled) || s.retry.peers[b.ID()].failures != 0 {
		t.Fatalf("unexpected cancellation result: %v, state=%+v", err, s.retry.peers[b.ID()])
	}
}

func TestDialAdmissionRejectsThousandTargets(t *testing.T) {
	h := newTestHost(t)
	defer h.Close()
	s := New(h, &fakeNetmap{routes: []netmapclient.Route{{VirtualIP: "10.7.0.2", PeerID: h.ID().String()}}}, fakeRelaySource{})
	s.activeDials = maxConcurrentDials
	for i := 0; i < 1000; i++ {
		if _, _, err := s.OpenStreamToVirtualIP(context.Background(), "10.7.0.2"); err == nil || !strings.Contains(err.Error(), "limit") {
			t.Fatalf("未拒绝超限拨号: %v", err)
		}
	}
	if len(s.dials) != 0 || s.waiters != 0 {
		t.Fatal("拒绝后残留排队任务")
	}
}

func TestOpenStreamResolvesIPv6Destination(t *testing.T) {
	self, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer self.Close()
	remote, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	const targetIPv6 = "fd7a:115c:a1e0::2"
	remote.SetStreamHandler(libprotocol.ID("/lanet/ipv6-route-test/1"), func(st network.Stream) { _ = st.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := self.Connect(ctx, peer.AddrInfo{ID: remote.ID(), Addrs: remote.Addrs()}); err != nil {
		t.Fatal(err)
	}
	s := New(self, &fakeNetmap{routes: []netmapclient.Route{{VirtualIPv6: targetIPv6, PeerID: remote.ID().String()}}}, fakeRelaySource{})
	st, _, err := s.OpenStreamToVirtualIPProtocol(ctx, targetIPv6, libprotocol.ID("/lanet/ipv6-route-test/1"))
	if err != nil {
		t.Fatalf("open stream to IPv6 target: %v", err)
	}
	_ = st.Close()
}

func TestOpenStreamRejectsUnknownVirtualIP(t *testing.T) {
	self := newTestHost(t)
	defer self.Close()
	service := New(self, &fakeNetmap{}, fakeRelaySource{})
	if _, _, err := service.OpenStreamToVirtualIP(context.Background(), "10.7.0.99"); err == nil {
		t.Fatal("expected unknown virtual IP to be rejected")
	}
}

func TestLastPathUsedDefaultsToUnknown(t *testing.T) {
	service := New(newTestHost(t), &fakeNetmap{}, fakeRelaySource{})
	if got := service.LastPathUsed("peer-x"); got != "unknown" {
		t.Fatalf("last path = %s, want unknown", got)
	}
}

func TestHasCircuitDetectsRelayAddress(t *testing.T) {
	direct, err := ma.NewMultiaddr("/ip4/203.0.113.5/udp/4001/quic-v1")
	if err != nil {
		t.Fatalf("parse direct address: %v", err)
	}
	if hasCircuit(direct) {
		t.Fatal("direct address should not contain circuit")
	}

	relayPeerID := newTestHost(t).ID().String()
	targetPeerID := newTestHost(t).ID().String()
	viaRelay, err := ma.NewMultiaddr("/ip4/203.0.113.5/tcp/443/p2p/" + relayPeerID + "/p2p-circuit/p2p/" + targetPeerID)
	if err != nil {
		t.Fatalf("parse circuit address: %v", err)
	}
	if !hasCircuit(viaRelay) {
		t.Fatal("circuit address should be detected")
	}
}

// TestCompactErrorFlattensDialError 回归：libp2p DialError 把每个失败地址展开为
// "  * [addr] cause" 一行，peerstore 十几个地址全部失败时单条日志十几行，probe
// 对不可达成员每轮重试会持续刷屏（本机实测 7.9 万行日志里拨号明细占绝大多数）。
// compactError 必须把它压成单行摘要，保留首行、地址总数与原因计数。
func TestCompactErrorFlattensDialError(t *testing.T) {
	multi := "failed to dial 12D3KooWTEST: all dials failed" +
		"\n  * [/ip4/220.203.161.59/udp/13113/quic-v1] dial refused because of black hole" +
		"\n  * [/ip6/240e:36f::38/tcp/56997] dial refused because of black hole" +
		"\n  * [/ip4/192.168.50.217/udp/61862] no transport for protocol" +
		"\n  * [/ip4/192.168.50.217/udp/62966] no transport for protocol"
	got := compactError(errors.New(multi))
	if strings.ContainsAny(got, "\n") {
		t.Fatalf("压缩结果必须为单行: %q", got)
	}
	if !strings.Contains(got, "4 个地址全部失败") {
		t.Fatalf("应包含地址总数 4: %q", got)
	}
	if !strings.Contains(got, "dial refused because of black hole×2") || !strings.Contains(got, "no transport for protocol×2") {
		t.Fatalf("应包含按次数聚合的原因: %q", got)
	}
	if !strings.HasPrefix(got, "failed to dial 12D3KooWTEST: all dials failed") {
		t.Fatalf("应保留首行: %q", got)
	}
}

// TestCompactErrorPlainAndLong 无多行明细的错误原样保留；超长截断。
func TestCompactErrorPlainAndLong(t *testing.T) {
	if got := compactError(nil); got != "<nil>" {
		t.Fatalf("nil 应为 <nil>: %q", got)
	}
	if got := compactError(errors.New("simple failure")); got != "simple failure" {
		t.Fatalf("单行错误应原样: %q", got)
	}
	if got := compactError(errors.New("a\nb")); strings.Contains(got, "\n") {
		t.Fatalf("非地址明细的多行应去行: %q", got)
	}
	long := strings.Repeat("x", 600)
	got := compactError(errors.New(long))
	if len(got) > 512+3 {
		t.Fatalf("超长应截断到 512: %d", len(got))
	}
}
