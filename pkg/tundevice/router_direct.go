package tundevice

import (
	"context"
	"log"
	"time"

	ma "github.com/multiformats/go-multiaddr"
)

// OnDirectProbe 只接收已通过回显校验的直连信号。只有旧流发起端有权
// 主动回切：对端按原本的同发起方重拨规则接纳新流，兼容旧版。不能按
// 路径强拒对端重拨的中转流，对端可能已经失去它那一侧的直连。
func (r *Router) OnDirectProbe(ctx context.Context, virtualIP string) {
	if r.tunnel == nil || ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := r.flowByAddr[virtualIP]
	old := r.flows[id]
	if r.closed || id == "" || old == nil || old.retired.Load() || old.initiator != r.selfID ||
		r.dialing[id] != nil || !old.readyForDirect(time.Now()) {
		return
	}
	// 与普通出向拨号共用单飞槽。新流协商期间 flowTo 仍优先返回原流；
	// 即使对端先关闭旧流，出向包也只需等本次协商，不会另开竞争流。
	call := &dialCall{done: make(chan struct{})}
	r.dialing[id] = call
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		defer func() {
			r.mu.Lock()
			delete(r.dialing, id)
			close(call.done)
			r.mu.Unlock()
		}()
		r.promoteDirect(ctx, old, virtualIP)
	}()
}

// 两次独立回显至少间隔一秒，避免双栈同轮回调触发；短时抖动或
// 协议协商失败后不连续试拨。调用方持有 Router.mu。
func (f *peerFlow) readyForDirect(now time.Time) bool {
	if now.Before(f.retryDirectAt) || f.stream == nil || f.stream.Conn() == nil {
		return false
	}
	if _, err := f.stream.Conn().RemoteMultiaddr().ValueForProtocol(ma.P_CIRCUIT); err != nil {
		return false
	}
	if f.directSeen.IsZero() || now.Sub(f.directSeen) > time.Minute {
		f.directSeen = now
		return false
	}
	if now.Sub(f.directSeen) < time.Second {
		return false
	}
	f.directSeen = time.Time{}
	f.retryDirectAt = now.Add(30 * time.Second)
	return true
}

func (r *Router) promoteDirect(parent context.Context, old *peerFlow, ip string) {
	id, aliases, ok := r.tunnel.PeerRoute(ip)
	if !ok || id != old.peer || old.retired.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	// 只用已有直连，禁止普通开流失败后回退到新的中转、误拆原流。
	stream, err := r.tunnel.OpenExistingDirect(ctx, id, r.InboundProtocols())
	if err != nil {
		if parent.Err() == nil && !old.retired.Load() {
			log.Printf("[router] 业务隧道回切直连失败 peer=%s relay_conn=%s: %v", id.ShortString(), old.stream.Conn().ID(), err)
		}
		return
	}
	candidate := newPeerFlow(stream, id, r.selfID, aliases)
	if kept, installed := r.installFlowReplacing(candidate, old); installed && kept == candidate {
		r.ensurePump(candidate)
		log.Printf("[router] 业务隧道从中转回切直连 peer=%s conn=%s", id.ShortString(), stream.Conn().ID())
	}
}
