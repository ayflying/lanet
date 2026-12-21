package tunnel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	netmapclient "github.com/ayflying/pvn/pkg/netmapclient"
	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/ayflying/pvn/pkg/protocol"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
)

// 隧道策略：同一群组成员之间建立流式连接。
// 1. 对端通告了可达地址 → 先直连（P2P，带宽不受中继限制）。
// 2. 直连失败 → 从 RelaySource 取候选，逐个尝试目标持有预约的 Circuit Relay v2 路径。
// 3. 建立连接后打开 /pvn/tunnel/1.0.0 流收发数据。

// GroupNetMap 隧道服务所需的 NetMap 能力；由 netmap.Client 实现。
type GroupNetMap interface {
	Resolve(virtualIP string) (netmapclient.Route, bool)
}

// RelaySource 提供可用中继候选；由 peersource.Client（控制面候选接口）实现。
type RelaySource interface {
	Candidates(ctx context.Context, number int) ([]peer.AddrInfo, error)
}

type Service struct {
	mu          sync.Mutex
	self        host.Host
	netmapCli   GroupNetMap
	relays      RelaySource
	dialTimeout time.Duration
	relayUsed   map[string]pathRecord
	dials       map[peer.ID]*dialFlight
	activeDials int
	waiters     int
	retry       retryState
	owned       ownedRegistry
}

const (
	maxConcurrentDials = 8
	maxDialWaiters     = 32
	totalDialTimeout   = 20 * time.Second
	maxPathRecords     = 4096
	pathRecordTTL      = 30 * time.Minute
)

type pathRecord struct {
	relay bool
	at    time.Time
}

type dialFlight struct {
	done chan struct{}
	err  error
}

func New(self host.Host, netmapCli GroupNetMap, relays RelaySource) *Service {
	return &Service{
		self:        self,
		netmapCli:   netmapCli,
		relays:      relays,
		dialTimeout: 8 * time.Second,
		relayUsed:   make(map[string]pathRecord),
		dials:       make(map[peer.ID]*dialFlight),
	}
}

// PeerRoute 把虚拟地址（IPv4 或 IPv6）解析为对端身份：PeerID + 该 peer 的
// 全部虚拟地址别名。
//
// 这是隧道流「按对端归一」的基础：一个 peer 在 NetMap 里同时拥有 IPv4 与
// IPv6 两个虚拟地址，两者是同一条隧道流的两个门面。调用方（Router）据此
// 把两个地址映射到同一条流，避免同一 peer 被当成两个目的各建一条流、
// 再互相 Reset（表现为隧道秒级重建 + stream reset by remote error code 0）。
func (s *Service) PeerRoute(virtualIP string) (peer.ID, []string, bool) {
	route, ok := s.netmapCli.Resolve(virtualIP)
	if !ok {
		return "", nil, false
	}
	target, err := peer.Decode(route.PeerID)
	if err != nil || target == "" {
		return "", nil, false
	}
	aliases := make([]string, 0, 2)
	for _, addr := range []string{route.VirtualIP, route.VirtualIPv6} {
		if addr != "" {
			aliases = append(aliases, addr)
		}
	}
	return target, aliases, true
}

// LocalPeerID 返回本机 PeerID。Router 用它作为出向流的发起方标识，与对端
// 做对称仲裁时双方算出的赢家必然一致（见 tundevice.Router.installFlow）。
func (s *Service) LocalPeerID() peer.ID {
	if s.self == nil {
		return ""
	}
	return s.self.ID()
}

// OpenStreamToVirtualIP 按虚拟 IP 连接对端并打开隧道流。
// 返回流与是否经中继（用于状态展示与带宽诊断）。
func (s *Service) OpenStreamToVirtualIP(ctx context.Context, virtualIP string) (network.Stream, bool, error) {
	return s.OpenStreamToVirtualIPProtocol(ctx, virtualIP, protocol.Tunnel)
}

// OpenStreamToVirtualIPProtocol 同上，但指定应用层协议 ID
// （如 portfwd 端口转发），三段降级策略与隧道流一致。
func (s *Service) OpenStreamToVirtualIPProtocol(ctx context.Context, virtualIP string, proto libprotocol.ID) (network.Stream, bool, error) {
	return s.OpenStreamToVirtualIPProtocols(ctx, virtualIP, []libprotocol.ID{proto})
}

// OpenStreamToVirtualIPProtocols 同 OpenStreamToVirtualIPProtocol，但一次
// 传入多个候选协议 ID（按优先级）。multistream 会用对端实际支持的第一个：
// 用于「同群新老版本混跑」过渡期（如探测协议既发派生 ID 又发历史固定 ID），
// 省去协商失败后再拨一次的往返。
func (s *Service) OpenStreamToVirtualIPProtocols(ctx context.Context, virtualIP string, protos []libprotocol.ID) (_ network.Stream, _ bool, resultErr error) {
	s.owned.Lock()
	closed := s.owned.closed
	s.owned.Unlock()
	if closed {
		return nil, false, fmt.Errorf("tunnel service closed")
	}
	ctx, cancel := context.WithTimeout(ctx, totalDialTimeout)
	defer cancel()
	route, ok := s.netmapCli.Resolve(virtualIP)
	if !ok {
		return nil, false, fmt.Errorf("virtual IP %s not in group netmap", virtualIP)
	}
	target, err := peer.Decode(route.PeerID)
	if err != nil {
		return nil, false, fmt.Errorf("decode peer id %q: %w", route.PeerID, err)
	}

	// 同目标复用建连结果，不共享应用流；等待人数同样有界。
	s.mu.Lock()
	if flight := s.dials[target]; flight != nil {
		if s.waiters >= maxDialWaiters {
			s.mu.Unlock()
			return nil, false, fmt.Errorf("tunnel dial wait limit reached")
		}
		s.waiters++
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.waiters--; s.mu.Unlock() }()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-flight.done:
		}
		// 首个调用的协议协商失败不代表此调用的协议也不受支持；
		// 只有本次上下文取消才停止，随后独立尝试所需协议。
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		// Flights share connection establishment, never application streams or
		// protocol errors. Retry only existing exact healthy paths here.
		s.mu.Lock()
		if s.activeDials >= maxConcurrentDials {
			s.mu.Unlock()
			return nil, false, ErrRetryLimited
		}
		s.activeDials++
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.activeDials--; s.mu.Unlock() }()
		stream, err := s.openStream(ctx, target, protos...)
		if err != nil {
			return nil, false, err
		}
		return stream, hasCircuit(stream.Conn().RemoteMultiaddr()), nil
	}
	if s.activeDials >= maxConcurrentDials {
		s.mu.Unlock()
		return nil, false, fmt.Errorf("tunnel concurrent dial limit reached")
	}
	flight := &dialFlight{done: make(chan struct{})}
	s.dials[target] = flight
	s.activeDials++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		flight.err = resultErr
		delete(s.dials, target)
		s.activeDials--
		close(flight.done)
		s.mu.Unlock()
	}()

	// 服从调用方更短的截止时间。复用、直拨和中继依次分摊剩余时间，
	// 前一阶段快速返回时，未用完的预算留给后续阶段。
	stages := 2
	if s.relays != nil {
		stages++
	}
	dialCtx, cancel := shareTimeout(ctx, stages, s.dialTimeout)
	// Existing healthy conns bypass dial cooldown/rate. All stream attempts are
	// still subject to the bounded flight/concurrency admission above.
	stream, reuseErr := s.openStream(dialCtx, target, protos...)
	cancel()
	if reuseErr == nil {
		viaRelay := hasCircuit(stream.Conn().RemoteMultiaddr())
		s.markRelay(route.PeerID, viaRelay)
		return stream, viaRelay, nil
	}
	if protocolRejected(reuseErr) {
		return nil, false, reuseErr
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := s.admitAttempt(target); err != nil {
		return nil, false, err
	}
	success := false
	defer func() {
		if success || ctx.Err() == nil {
			s.finishAttempt(target, success)
		}
	}()
	// ForceDirectDial is the documented escape from a stale relay conn; it does
	// NOT close it. Relay fallback below uses exact authenticated transport Dial.
	recoveryCtx, recoveryCancel := shareTimeout(ctx, stages-1, s.dialTimeout)
	defer recoveryCancel()
	directErr := s.self.Connect(network.WithForceDirectDial(recoveryCtx, "tunnel direct recovery"), peer.AddrInfo{ID: target})
	if directErr == nil {
		stream, directErr = s.openExisting(recoveryCtx, target, true, protos...)
		if directErr == nil {
			success = true
			via := hasCircuit(stream.Conn().RemoteMultiaddr())
			s.markRelay(route.PeerID, via)
			return stream, via, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	// 对端明确拒绝应用协议，说明建连成功；换中继无益，也不能惩罚其他协议。
	if protocolRejected(directErr) {
		success = true
		return nil, false, directErr
	}
	stream, relayErr := s.openViaRelay(ctx, target, protos...)
	if relayErr != nil {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if protocolRejected(relayErr) {
			success = true
			return nil, false, relayErr
		}
		return nil, false, fmt.Errorf("direct and relay dial both failed: direct=%s relay=%s", describeDirect(route, directErr), compactError(relayErr))
	}
	success = true
	via := hasCircuit(stream.Conn().RemoteMultiaddr())
	s.markRelay(route.PeerID, via)
	return stream, via, nil
}

func (s *Service) openStream(ctx context.Context, target peer.ID, protos ...libprotocol.ID) (network.Stream, error) {
	return s.openExisting(ctx, target, false, protos...)
}

func (s *Service) openExisting(ctx context.Context, target peer.ID, directOnly bool, protos ...libprotocol.ID) (network.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conns := s.reusableConnections(target, directOnly)
	var lastErr error
	for i, c := range conns {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.IsClosed() || s.pathBlocked(target, pathKey(c)) {
			continue
		}
		pathCtx, cancel := shareTimeout(ctx, len(conns)-i, 3*time.Second)
		st, err := negotiateOnConn(pathCtx, c, protos...)
		cancel()
		// Parent expiration is not evidence against this or any later conn.
		if ctx.Err() != nil {
			if st != nil {
				_ = st.Reset()
			}
			return nil, ctx.Err()
		}
		if err == nil {
			s.selectObservationConn(target, st.Conn().ID())
			return st, nil
		}
		lastErr = err
		// Unsupported application protocols do not prove path failure.
		if !protocolRejected(err) && !errors.Is(err, context.Canceled) {
			s.recordFailure(target, pathKey(c), err)
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no healthy tunnel connection to %s", target)
	}
	return nil, lastErr
}

func (s *Service) openViaRelay(ctx context.Context, target peer.ID, protos ...libprotocol.ID) (network.Stream, error) {
	if s.relays == nil {
		return nil, fmt.Errorf("no relay source available")
	}
	const maxRelayCandidates = 10
	candidates, err := s.relays.Candidates(ctx, maxRelayCandidates)
	if err != nil {
		return nil, fmt.Errorf("fetch relay candidates: %w", err)
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no relay candidates available")
	}
	if len(candidates) > maxRelayCandidates {
		candidates = candidates[:maxRelayCandidates]
	}
	// Inspect at most ten records, but charge only concrete usable candidates
	// against the three-attempt budget. Persist the next position per PeerID so
	// long-lived failures at the front cannot starve later relay reservations.
	s.mu.Lock()
	state := s.stateLocked(target, time.Now())
	if state == nil {
		s.mu.Unlock()
		return nil, ErrRetryLimited
	}
	start := state.relayCursor % len(candidates)
	s.mu.Unlock()
	// 先筛出本轮实际能尝试的中继，不能用全部候选（包括无效地址和冷却项）分摊预算。
	type relayAttempt struct {
		key   string
		addrs []ma.Multiaddr
		next  int
	}
	var attempts []relayAttempt
	seen := make(map[peer.ID]bool)
	for i := 0; i < len(candidates) && len(attempts) < 3; i++ {
		index := (start + i) % len(candidates)
		candidate := candidates[index]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if candidate.ID == target || candidate.ID == s.self.ID() || seen[candidate.ID] || len(candidate.Addrs) == 0 {
			continue
		}
		// The TARGET must hold a reservation on this relay. Reserving only the
		// initiator does not help and can reject relays that already serve the target.
		// Attempt the actual circuit, and switch candidates on NO_RESERVATION etc.
		// 路径地址统一由 p2pkit.CircuitAddrs 构造：控制面的中继兜底拨号复用
		// 同一份筛选与拼接逻辑，避免数据面/控制面各自演化出「一条能通、另一
		// 条永远通不了」的半死状态。
		circuitAddrs := p2pkit.CircuitAddrs(candidate, target, 2)
		if len(circuitAddrs) == 0 {
			continue
		}
		key := addressKey(circuitAddrs[0])
		if s.pathBlocked(target, key) {
			continue
		}
		seen[candidate.ID] = true
		attempts = append(attempts, relayAttempt{key, circuitAddrs, (index + 1) % len(candidates)})
	}
	var lastErr error
	for i, attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		state.relayCursor = attempt.next
		s.mu.Unlock()
		connectCtx, cancel := shareTimeout(ctx, len(attempts)-i, 3*time.Second)
		var stream network.Stream
		for j, addr := range attempt.addrs {
			if connectCtx.Err() != nil {
				lastErr = connectCtx.Err()
				break
			}
			// Each actual relay dial consumes global attempt budget as well as
			// the outer per-peer recovery admission. Limits survive fast errors.
			if err := s.admitAttempt(target); err != nil {
				lastErr = err
				break
			}
			addrCtx, stop := shareTimeout(connectCtx, len(attempt.addrs)-j, 3*time.Second)
			conn, dialErr := s.dialRelayAddress(addrCtx, target, addr)
			if dialErr != nil {
				stop()
				lastErr = dialErr
				continue
			}
			stream, lastErr = negotiateOnConn(addrCtx, conn, protos...)
			stop()
			if protocolRejected(lastErr) {
				// 协商已重置被拒的流，保留已验证的中继连接供其他协议复用。
				cancel()
				return nil, lastErr
			}
			if lastErr == nil && pathKey(stream.Conn()) == attempt.key {
				break
			}
			if stream != nil {
				_ = stream.Reset()
				stream = nil
			}
			// Safe to close ONLY this newly allocated tunnel-owned conn.
			_ = conn.Close()
		}
		cancel()
		if stream == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("relay path validation failed")
			}
			if !protocolRejected(lastErr) && !errors.Is(lastErr, ErrRetryLimited) && !errors.Is(lastErr, context.Canceled) {
				s.recordFailure(target, attempt.key, lastErr)
			}
			continue
		}
		s.selectObservationConn(target, stream.Conn().ID())
		return stream, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no usable relay candidate (excluded target %s)", target)
	}
	return nil, lastErr
}

func (s *Service) markRelay(peerID string, viaRelay bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var oldest string
	var oldestAt time.Time
	for id, record := range s.relayUsed {
		if now.Sub(record.at) >= pathRecordTTL {
			delete(s.relayUsed, id)
			continue
		}
		if oldest == "" || record.at.Before(oldestAt) {
			oldest, oldestAt = id, record.at
		}
	}
	if _, exists := s.relayUsed[peerID]; !exists && len(s.relayUsed) >= maxPathRecords {
		delete(s.relayUsed, oldest)
	}
	s.relayUsed[peerID] = pathRecord{relay: viaRelay, at: now}
}

// LastPathUsed 返回对端最近一次链路类型：direct / relay / unknown。
// LastPathUsed 返回到对端最近一次链路类型：direct / relay / offline / unknown。
// 有本端拨号记录时返回记录值；否则按当前实际连接状态实时判定
// （未连接 = offline，经 /p2p-circuit = relay，否则 direct）。
func (s *Service) LastPathUsed(peerID string) string {
	s.mu.Lock()
	if used, ok := s.relayUsed[peerID]; ok && time.Since(used.at) < pathRecordTTL {
		s.mu.Unlock()
		if used.relay {
			return "relay"
		}
		return "direct"
	}
	s.mu.Unlock()
	s.mu.Lock()
	if record, ok := s.relayUsed[peerID]; ok && time.Since(record.at) >= pathRecordTTL {
		delete(s.relayUsed, peerID)
	}
	s.mu.Unlock()
	return s.connPath(peerID)
}

// connPath 按当前连接实时判定链路类型（不依赖历史拨号记录，
// 被动入向连接、从未主动拨号过的成员也能正确显示）。
func (s *Service) connPath(peerID string) string {
	id, err := peer.Decode(peerID)
	if err != nil {
		return "unknown"
	}
	conns := s.self.Network().ConnsToPeer(id)
	if len(conns) == 0 {
		return "offline"
	}
	for _, c := range conns {
		if hasCircuit(c.RemoteMultiaddr()) {
			return "relay"
		}
	}
	return "direct"
}

func hasCircuit(address ma.Multiaddr) bool {
	if address == nil {
		return false
	}
	_, err := address.ValueForProtocol(ma.P_CIRCUIT)
	return err == nil
}

func describeDirect(route netmapclient.Route, err error) string {
	if err != nil {
		return fmt.Sprintf("peer=%s addrs=%d err=%s", route.PeerID, len(route.Addrs), compactError(err))
	}
	return fmt.Sprintf("peer=%s addrs=%d (no address or already connected)", route.PeerID, len(route.Addrs))
}

// compactError 把错误压成单行短摘要。libp2p 的 DialError 会把一次拨号的
// 每个失败地址展开为独立一行（"  * [addr] cause"），peerstore 里十几个地址
// 全部失败时单条日志就膨胀十几行，probe 每轮对不可达成员重试会持续刷屏。
// 这里压成一行：首行 + 失败地址数与「原因×次数」聚合摘要。
func compactError(err error) string {
	if err == nil {
		return "<nil>"
	}
	message := err.Error()
	if idx := strings.IndexByte(message, '\n'); idx >= 0 {
		head := strings.TrimSpace(message[:idx])
		detail := message[idx+1:]
		if n := strings.Count(detail, "* ["); n > 0 {
			message = fmt.Sprintf("%s（%d 个地址全部失败: %s）", head, n, summarizeDialCauses(detail))
		} else {
			message = head
		}
	}
	const maxLength = 512
	if len(message) > maxLength {
		message = message[:maxLength] + "..."
	}
	return message
}

// summarizeDialCauses 把逐地址失败明细聚合为「原因×次数」摘要，按次数降序。
func summarizeDialCauses(detail string) string {
	type causeCount struct {
		cause string
		n     int
	}
	counts := map[string]int{}
	for _, line := range strings.Split(detail, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "* [") {
			continue
		}
		if i := strings.Index(line, "] "); i >= 0 {
			if cause := strings.TrimSpace(line[i+2:]); cause != "" {
				counts[cause]++
			}
		}
	}
	list := make([]causeCount, 0, len(counts))
	for cause, n := range counts {
		list = append(list, causeCount{cause, n})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].n > list[j].n })
	parts := make([]string, 0, len(list))
	for _, it := range list {
		parts = append(parts, fmt.Sprintf("%s×%d", it.cause, it.n))
	}
	return strings.Join(parts, ", ")
}
