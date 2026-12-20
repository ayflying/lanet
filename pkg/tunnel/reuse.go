package tunnel

import (
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
)

// shareTimeout 在每次尝试前重新均分剩余时间，避免前面的黑洞吃掉全部预算。
func shareTimeout(ctx context.Context, remaining int, limit time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && remaining > 1 {
		limit = min(limit, time.Until(deadline)/time.Duration(remaining))
	}
	return context.WithTimeout(ctx, limit)
}

// reusableConnections 只给可用连接分配预算。直连优先，其次为私有中继、宿主中继。
// 不修改宿主的连接切片，不关闭任何正在使用的旧连接。
func (s *Service) reusableConnections(target peer.ID, directOnly bool) []network.Conn {
	var direct, relay []network.Conn
	for _, c := range s.self.Network().ConnsToPeer(target) {
		if c.IsClosed() || c.RemoteMultiaddr() == nil || s.pathBlocked(target, pathKey(c)) {
			continue
		}
		if hasCircuit(c.RemoteMultiaddr()) {
			relay = append(relay, c)
		} else {
			direct = append(direct, c)
		}
	}
	if directOnly {
		return direct
	}
	for _, c := range s.privateConnections(target) {
		if !s.pathBlocked(target, pathKey(c)) {
			direct = append(direct, c)
		}
	}
	return append(direct, relay...)
}

// OpenExistingDirect 只在现有健康直连上协商新流，供业务隧道从中继回切。
// 不发起拨号、不尝试中继；后台回切遇到正在进行的业务拨号时让行。
func (s *Service) OpenExistingDirect(ctx context.Context, target peer.ID, protos []libprotocol.ID) (network.Stream, error) {
	s.owned.Lock()
	closed := s.owned.closed
	s.owned.Unlock()
	if closed {
		return nil, errors.New("tunnel service closed")
	}
	s.mu.Lock()
	if s.dials[target] != nil || s.activeDials >= maxConcurrentDials {
		s.mu.Unlock()
		return nil, ErrRetryLimited
	}
	s.activeDials++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.activeDials--; s.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, s.dialTimeout)
	defer cancel()
	return s.openExisting(ctx, target, true, protos...)
}
