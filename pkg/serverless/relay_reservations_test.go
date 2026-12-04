package serverless

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestReservationCandidatesRotateWithoutStarvation(t *testing.T) {
	peers := make([]peer.AddrInfo, 10)
	for i := range peers {
		peers[i].ID = peer.ID(string(rune('a' + i)))
	}
	cursor := 0
	seen := make(map[peer.ID]bool)
	for n := 0; n < 5; n++ {
		order := rotateReservationCandidates(peers, &cursor)
		// 模拟每轮控制握手容量只能接纳前8，轮转必须覆盖所有候选。
		for _, p := range order[:8] {
			seen[p.ID] = true
		}
	}
	if len(seen) != 10 {
		t.Fatalf("candidate starvation: %d", len(seen))
	}
	for i, p := range peers {
		if p.ID != peer.ID(string(rune('a'+i))) {
			t.Fatal("rotation mutated caller order")
		}
	}
	if rotateReservationCandidates(nil, &cursor) != nil {
		t.Fatal("empty rotation")
	}
}

// TestReserveManagedReReservesAfterRelayConnDrop 验证中继底层连接断开后（如中继重启），
// 客户端不会盲信缓存的 20 分钟预约 TTL，而是下轮立刻重新预约。
func TestReserveManagedReReservesAfterRelayConnDrop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relayHost := testHost(t, true)
	clientHost := testHost(t, false)
	d := &Discovery{host: clientHost}
	cands := []peer.AddrInfo{{ID: relayHost.ID(), Addrs: relayHost.Addrs()}}

	if err := d.reserveManaged(ctx, cands); err != nil {
		t.Fatalf("首次预约失败: %v", err)
	}
	firstConnID := d.relayReservations.records[relayHost.ID()].connID
	if firstConnID == "" {
		t.Fatal("预约成功后应记录底层直连 connID")
	}

	// 断开与中继的连接，模拟中继重启导致内存预约丢失。
	if err := clientHost.Network().ClosePeer(relayHost.ID()); err != nil {
		t.Fatalf("断开中继连接失败: %v", err)
	}
	if d.reservationConnAlive(relayHost.ID(), firstConnID) {
		t.Fatal("连接断开后 reservationConnAlive 应返回 false")
	}

	if err := d.reserveManaged(ctx, cands); err != nil {
		t.Fatalf("中继断连后重新预约失败: %v", err)
	}
	secondConnID := d.relayReservations.records[relayHost.ID()].connID
	if secondConnID == "" || secondConnID == firstConnID {
		t.Fatalf("重新预约后应刷新为新连接 ID: old=%s new=%s", firstConnID, secondConnID)
	}
}
