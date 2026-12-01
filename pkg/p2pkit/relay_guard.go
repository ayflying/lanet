package p2pkit

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	relayproto "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/proto"
)

var (
	errRelayDisabled      = errors.New("p2pkit: relay forwarding disabled by config")
	errRelayHourlyQuota   = errors.New("p2pkit: hourly relay traffic budget exceeded")
	errRelayCircuitQuota  = errors.New("p2pkit: relay circuit byte budget exceeded")
	errRelayCircuitExpiry = errors.New("p2pkit: relay circuit duration budget exceeded")
)

// guardedRelayHost 包装 host.Host 传给 relayv2.New：
// 仅拦截中继桥接必经的 ProtoIDv2Stop 出向流，为双向转发挂载真实带宽限速、
// 小时总流量硬闸以及「本群 vs 全域打洞」独立单流配额，不改动 go-libp2p 源码。
type guardedRelayHost struct {
	host.Host
	guard *RelayGuard
}

func newGuardedRelayHost(h host.Host, guard *RelayGuard) host.Host {
	if guard == nil {
		return h
	}
	return &guardedRelayHost{Host: h, guard: guard}
}

func (h *guardedRelayHost) NewStream(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
	s, err := h.Host.NewStream(ctx, p, pids...)
	if err != nil {
		return nil, err
	}
	for _, pid := range pids {
		if pid == relayproto.ProtoIDv2Stop {
			now := h.guard.now()
			tier := h.guard.consumeConnectTier(p, now)
			return newGuardedRelayStream(s, h.guard, tier, now), nil
		}
	}
	return s, nil
}

// guardedRelayStream 在单条中继桥接流的 Read/Write 上强制执行防吸血预算。
type guardedRelayStream struct {
	network.Stream
	guard      *RelayGuard
	tier       RelayTier
	maxBytes   int64
	deadlineAt time.Time

	mu          sync.Mutex
	readBytes   int64
	writeBytes  int64
	terminated  bool
	enforceBoth bool // 全域协助按双向总字节计费；本群按单向各自计费（与 circuitv2 语义一致）
}

func newGuardedRelayStream(s network.Stream, guard *RelayGuard, tier RelayTier, now time.Time) *guardedRelayStream {
	maxBytes, maxDur := guard.streamBudget(tier)
	gs := &guardedRelayStream{
		Stream:      s,
		guard:       guard,
		tier:        tier,
		maxBytes:    maxBytes,
		deadlineAt:  now.Add(maxDur),
		enforceBoth: tier == RelayTierGlobalAssist,
	}
	// 全域协助流提前压低底层超时，避免长占中继槽位。
	if tier == RelayTierGlobalAssist {
		_ = s.SetDeadline(gs.deadlineAt)
	}
	return gs
}

func (s *guardedRelayStream) SetDeadline(t time.Time) error {
	if t.IsZero() || t.After(s.deadlineAt) {
		t = s.deadlineAt
	}
	return s.Stream.SetDeadline(t)
}

func (s *guardedRelayStream) SetReadDeadline(t time.Time) error {
	if t.IsZero() || t.After(s.deadlineAt) {
		t = s.deadlineAt
	}
	return s.Stream.SetReadDeadline(t)
}

func (s *guardedRelayStream) SetWriteDeadline(t time.Time) error {
	if t.IsZero() || t.After(s.deadlineAt) {
		t = s.deadlineAt
	}
	return s.Stream.SetWriteDeadline(t)
}

func (s *guardedRelayStream) Read(p []byte) (int, error) {
	if err := s.checkAlive(); err != nil {
		return 0, err
	}
	n, err := s.Stream.Read(p)
	if n > 0 {
		if qerr := s.charge(n, true); qerr != nil {
			return 0, qerr
		}
	}
	return n, err
}

func (s *guardedRelayStream) Write(p []byte) (int, error) {
	if err := s.checkAlive(); err != nil {
		return 0, err
	}
	// 先按全机带宽限流再写入，平滑输出速率避免瞬时把小水管 VPS 打满。
	if err := s.waitRate(len(p)); err != nil {
		s.abort()
		return 0, err
	}
	n, err := s.Stream.Write(p)
	if n > 0 {
		if qerr := s.chargeBytes(n, false); qerr != nil {
			return n, qerr
		}
	}
	return n, err
}

func (s *guardedRelayStream) checkAlive() error {
	now := s.guard.now()
	s.mu.Lock()
	term := s.terminated
	s.mu.Unlock()
	if term {
		return errRelayCircuitQuota
	}
	if !now.Before(s.deadlineAt) {
		s.abort()
		return errRelayCircuitExpiry
	}
	return nil
}

func (s *guardedRelayStream) waitRate(n int) error {
	rem := s.deadlineAt.Sub(s.guard.now())
	if rem <= 0 {
		return errRelayCircuitExpiry
	}
	ctx, cancel := context.WithTimeout(context.Background(), rem)
	defer cancel()
	return s.guard.waitBandwidth(ctx, n)
}

func (s *guardedRelayStream) charge(n int, isRead bool) error {
	if err := s.waitRate(n); err != nil {
		s.abort()
		return err
	}
	return s.chargeBytes(n, isRead)
}

func (s *guardedRelayStream) chargeBytes(n int, isRead bool) error {
	now := s.guard.now()
	if !now.Before(s.deadlineAt) {
		s.abort()
		return errRelayCircuitExpiry
	}
	s.mu.Lock()
	if isRead {
		s.readBytes += int64(n)
	} else {
		s.writeBytes += int64(n)
	}
	exceededCircuit := false
	if s.enforceBoth {
		exceededCircuit = s.readBytes+s.writeBytes > s.maxBytes
	} else if isRead {
		exceededCircuit = s.readBytes > s.maxBytes
	} else {
		exceededCircuit = s.writeBytes > s.maxBytes
	}
	s.mu.Unlock()

	if exceededCircuit {
		s.abort()
		return errRelayCircuitQuota
	}
	if s.guard.recordBytes(n, now) {
		s.abort()
		return errRelayHourlyQuota
	}
	return nil
}

func (s *guardedRelayStream) abort() {
	s.mu.Lock()
	already := s.terminated
	s.terminated = true
	s.mu.Unlock()
	if !already {
		_ = s.Stream.Reset()
	}
}
