package lanet

import (
	"context"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// 中转探测成功时仅预热直连，后续真实 echo 成功才通知业务层。
// 不清理 swarm 退避、不关闭现有电路，避免影响正常转发。
type directRecovery struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
	active int
	next   map[peer.ID]time.Time
}

func (d *directRecovery) try(ctx context.Context, id peer.ID, connect func(context.Context, peer.AddrInfo) error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if d.closed || ctx.Err() != nil || id == "" || d.active >= 2 || now.Before(d.next[id]) {
		return
	}
	if d.next == nil {
		d.next = make(map[peer.ID]time.Time)
	}
	for k, until := range d.next {
		if !now.Before(until) {
			delete(d.next, k)
		}
	}
	if len(d.next) >= 128 {
		return
	}
	d.next[id] = now.Add(30 * time.Second)
	d.active++
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() { d.mu.Lock(); d.active--; d.mu.Unlock() }()
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = connect(network.WithForceDirectDial(attempt, "relay probe recovery"), peer.AddrInfo{ID: id})
	}()
}

// 调用前先取消 rootCtx；与准入共用锁，防止 Wait 后再 Add。
func (d *directRecovery) stop() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.wg.Wait()
}
