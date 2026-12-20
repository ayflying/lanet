package lanet

import (
	"context"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"testing"
	"time"
)

func TestDirectRecoveryAdmissionAndShutdown(t *testing.T) {
	var d directRecovery
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan peer.ID, 4)
	connect := func(ctx context.Context, info peer.AddrInfo) error {
		if force, _ := network.GetForceDirectDial(ctx); !force {
			t.Error("恢复不能复用中转")
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("缺少拨号上限")
		}
		started <- info.ID
		<-ctx.Done()
		return ctx.Err()
	}
	for _, id := range []peer.ID{"a", "a", "b", "c"} {
		d.try(ctx, id, connect)
	}
	seen := map[peer.ID]bool{}
	for range 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-time.After(time.Second):
			t.Fatal("拨号未启动")
		}
	}
	if !seen["a"] || !seen["b"] {
		t.Fatal(seen)
	}
	cancel()
	d.stop()
	d.try(context.Background(), "d", connect)
	if d.active != 0 || len(started) != 0 || len(d.next) != 2 {
		t.Fatal("关闭后仍有任务或准入超限")
	}
}

func TestDirectRecoveryRetryWindow(t *testing.T) {
	var d directRecovery
	calls := 0
	connect := func(context.Context, peer.AddrInfo) error { calls++; return context.DeadlineExceeded }
	attempt := func() { d.try(context.Background(), "a", connect); d.wg.Wait() }
	attempt()
	attempt()
	if calls != 1 {
		t.Fatal("重复直拨", calls)
	}
	d.next["a"] = time.Now().Add(-time.Second)
	attempt()
	if calls != 2 {
		t.Fatal("未重新直拨", calls)
	}
}
