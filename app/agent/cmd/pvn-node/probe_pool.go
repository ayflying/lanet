package main

import (
	"context"
	"sync"
	"time"

	"github.com/ayflying/pvn/pkg/netmapclient"
)

type probeTarget struct{ name, virtualIP string }
type probeResult struct {
	ip string
	ok bool
}

// 调度状态只由主循环读写。慢拨号只占自己的槽位，不阻塞其他成员下一轮保温。
type probePool struct {
	run      func(probeTarget) bool
	interval time.Duration
	backoff  *probeBackoff
	active   map[string]bool
	healthy  map[string]bool
	queue    []probeTarget
	done     chan probeResult
	wg       sync.WaitGroup
}

func newProbePool(interval time.Duration, run func(probeTarget) bool) *probePool {
	return &probePool{run: run, interval: interval, backoff: newProbeBackoff(), active: make(map[string]bool), healthy: make(map[string]bool), done: make(chan probeResult, probeWorkers)}
}

func (p *probePool) tick(ctx context.Context, self string, members []netmapclient.Member) bool {
	p.backoff.retain(members)
	next := make(map[string]bool, len(members))
	targets := make(map[string]probeTarget, len(members))
	allOK := true
	for _, m := range members {
		if !shouldProbe(self, m) {
			continue
		}
		ip := m.VirtualIP
		next[ip] = p.healthy[ip]
		allOK = allOK && next[ip]
		targets[ip] = probeTarget{m.Name, ip}
	}
	p.healthy = next
	// 保留尚未获得槽位的成员在队首，防止成员表靠后的节点长期饥饿。
	now := time.Now()
	enqueue := func(ip string) {
		if t, ok := targets[ip]; ok && !p.active[ip] && p.backoff.due(ip, now) {
			p.queue = append(p.queue, t)
			delete(targets, ip)
		}
	}
	old := p.queue
	p.queue = nil
	for _, t := range old {
		enqueue(t.virtualIP)
	}
	for _, m := range members {
		enqueue(m.VirtualIP)
	}
	p.dispatch(ctx)
	return len(next) > 0 && allOK
}

func (p *probePool) dispatch(ctx context.Context) {
	for len(p.active) < probeWorkers && len(p.queue) > 0 && ctx.Err() == nil {
		t := p.queue[0]
		p.queue = p.queue[1:]
		p.active[t.virtualIP] = true
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			// 未消费结果仍占 active；通道容量等于并发上限，退出时不依赖主循环接收。
			p.done <- probeResult{t.virtualIP, p.run(t)}
		}()
	}
}

func (p *probePool) finish(ctx context.Context, r probeResult) {
	delete(p.active, r.ip)
	if _, present := p.healthy[r.ip]; present {
		p.healthy[r.ip] = r.ok
		p.backoff.record(r.ip, r.ok, p.interval)
	}
	p.dispatch(ctx)
}
