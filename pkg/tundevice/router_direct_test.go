package tundevice

import (
	"context"
	"testing"
	"time"

	"github.com/ayflying/pvn/pkg/protocol"
	"github.com/ayflying/pvn/pkg/tunnel"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

type migrationRelayConn struct{ *pathTestConn }

func (*migrationRelayConn) RemoteMultiaddr() ma.Multiaddr {
	return ma.StringCast("/ip4/127.0.0.1/tcp/1234/p2p-circuit")
}

func migrationRelay(id, initiator peer.ID) *peerFlow {
	s := pathStream("relay")
	s.conn = &migrationRelayConn{s.conn.(*pathTestConn)}
	return newPeerFlow(s, id, initiator, []string{testPeerV4, testPeerV6})
}

func TestDirectProbeDebounce(t *testing.T) {
	f := migrationRelay("remote", "self")
	now := time.Now()
	if f.readyForDirect(now) || f.readyForDirect(now.Add(time.Millisecond)) ||
		f.readyForDirect(now.Add(2*time.Minute)) || !f.readyForDirect(now.Add(2*time.Minute+time.Second)) ||
		f.readyForDirect(now.Add(130*time.Second)) || f.readyForDirect(now.Add(135*time.Second)) {
		t.Fatal("单次、过期、同轮或冷却期探测触发了错误的回切决策")
	}
}

func TestDirectProbePromotesOnlyInitiatorsRelay(t *testing.T) {
	a, b := newPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	routes := &dualStackNetmap{v4: testPeerV4, v6: testPeerV6, id: b.ID()}
	r := New(nil, tunnel.New(a, routes, stubRelay{}))
	defer r.Close()
	old := migrationRelay(b.ID(), a.ID())
	r.installFlow(old)
	r.OnDirectProbe(ctx, testPeerV4)
	if old.directSeen.IsZero() || old.retired.Load() {
		t.Fatal("首次成功只应记录信号")
	}
	old.directSeen = time.Now().Add(-5 * time.Second)
	r.OnDirectProbe(ctx, testPeerV6)
	r.workers.Wait()
	if old.retired.Load() || old.retryDirectAt.IsZero() || r.flows[b.ID()] != old {
		t.Fatal("没有可用直连时必须保留中转")
	}
	remote := New(nil, nil)
	remote.selfID = b.ID()
	defer remote.Close()
	inbound := migrationRelay(a.ID(), a.ID())
	remote.installFlow(inbound)
	accepted := make(chan struct{}, 1)
	b.SetStreamHandler(protocol.Tunnel, func(s network.Stream) {
		remote.ServeInboundStream(testPeerV4, s)
		accepted <- struct{}{}
	})
	if err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
	old.retryDirectAt = time.Time{}
	old.directSeen = time.Now().Add(-5 * time.Second)
	r.OnDirectProbe(ctx, testPeerV4)
	r.workers.Wait()
	select {
	case <-accepted:
	case <-ctx.Done():
		t.Fatal("未收到直连业务流")
	}
	for _, router := range []*Router{r, remote} {
		router.mu.Lock()
		f := router.flows[router.flowByAddr[testPeerV4]]
		ok := len(router.flows) == 1 && f != nil && f.pumped.Load() && f.initiator == a.ID() && router.flowByAddr[testPeerV6] == f.peer
		router.mu.Unlock()
		if !ok {
			t.Fatal("换流后两端应保留同一条业务流、读循环和双栈别名")
		}
	}
	if !old.retired.Load() || !inbound.retired.Load() {
		t.Fatal("中转旧流未退役")
	}
}

func TestDirectProbeLateResultDoesNotReplaceRemoteRedial(t *testing.T) {
	r := New(nil, nil)
	r.selfID = "self"
	defer r.Close()
	old := migrationRelay("remote", r.selfID)
	r.installFlow(old)
	fresh := migrationRelay("remote", "remote")
	r.installFlow(fresh)
	late := newPeerFlow(pathStream("late"), "remote", r.selfID, nil)
	if _, ok := r.installFlowReplacing(late, old); ok || r.flows["remote"] != fresh || fresh.retired.Load() {
		t.Fatal("迟到的回切不能覆盖对端重拨的新一代流")
	}
}
