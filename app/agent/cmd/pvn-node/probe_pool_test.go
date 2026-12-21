package main

import (
	"context"
	"testing"
	"time"

	"github.com/ayflying/pvn/pkg/netmapclient"
)

func TestProbePoolSlowMemberDoesNotBlockNextTick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := newProbePool(time.Second, func(target probeTarget) bool {
		if target.virtualIP == "slow" {
			<-ctx.Done()
		}
		return true
	})
	defer func() { cancel(); p.wg.Wait() }()
	members := []netmapclient.Member{{VirtualIP: "slow", Version: "1"}, {VirtualIP: "fast", Version: "1"}, {VirtualIP: "fast", Version: "1"}}
	for i := 0; i < 3; i++ {
		if p.tick(ctx, "", members) || len(p.active) != 2 || len(p.queue) != 0 {
			t.Fatal("重复调度或提前结束冷启动")
		}
		select {
		case r := <-p.done:
			if r.ip != "fast" {
				t.Fatal(r)
			}
			p.finish(ctx, r)
		case <-time.After(time.Second):
			t.Fatal("慢节点阻塞保温")
		}
	}
}

func TestProbePoolFairAndBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newProbePool(time.Second, func(probeTarget) bool { return true })
	var members []netmapclient.Member
	for _, ip := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		members = append(members, netmapclient.Member{VirtualIP: ip, Version: "1"})
	}
	p.tick(ctx, "", members)
	p.wg.Wait()
	if len(p.active) != probeWorkers || len(p.queue) != 2 {
		t.Fatal("并发上限失效")
	}
	p.finish(ctx, <-p.done)
	p.tick(ctx, "", members)
	if !p.active["g"] || len(p.queue) != 2 || p.queue[0].virtualIP != "h" {
		t.Fatal("未调度的成员丢失队首位置")
	}
	cancel()
	p.finish(ctx, <-p.done)
	p.wg.Wait()
	if p.active["h"] {
		t.Fatal("取消后仍启动新任务")
	}
}
