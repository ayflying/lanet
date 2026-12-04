package p2pkit

import (
	"net/netip"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	relayAdmissionMaxPeers = 1024
	relayAdmissionMaxIPs   = 1024
	// 全域协助小池独立状态上限，绝不挤占本群主池额度。
	relayAssistMaxPeers = 256
	relayAssistMaxIPs   = 128
	// Circuit Relay v2 的 ACLFilter 不提供电路关闭回调：
	// 因此租约必须按「最长持续时间 + 握手余量」保守保留，提前断连或失败均不退还槽位与流量额度，
	// 防止攻击者通过「建链 → 断连 → 重连」无限刷新并发与小时配额。
	relayCircuitLease       = relayCircuitDuration + 3*time.Minute
	relayAssistCircuitLease = relayGlobalAssistCircuitDuration + 15*time.Second

	// 本群主池（RelayTierGroup，已通过同密钥双向挑战验组）连接与租约有界配额：
	// 纯 IPv6 节点无法与纯 IPv4 成员打洞，必须把所有跨协议栈成员的长期连接及每 10 分钟
	// 周期电路轮换都经由唯一双栈中继桥接；同时 go-libp2p 的 AllowConnect 在检查目标
	// 是否持有预约（NO_RESERVATION）之前就会调用且不退还租约，若单 Peer 仅 16 租约 /
	// 64 次/小时，10 人群里正常轮换加离线好友重试十几分钟就会把配额打满并自锁为
	// PERMISSION_DENIED(202)。此处放宽本群内部连接频次与租约上限，真实带宽/小时总流量/
	// 单电路字节仍由 RelayGuard 硬约束；跨群全域协助小池继续保持最严限额不变。
	groupRelayMaxGlobalLeases      = 256
	groupRelayMaxPeerLeases        = 64
	groupRelayMaxIPLeases          = 128
	groupRelayMaxGlobalConnectHour = 512
	groupRelayMaxGlobalConnectMin  = 128
	groupRelayMaxPeerConnectHour   = 256
	groupRelayMaxPeerConnectMin    = 64
	groupRelayMaxIPConnectHour     = 512
	groupRelayMaxIPConnectMin      = 128
)

type relayAdmissionState struct {
	reserve []time.Time
	connect []time.Time
	leases  []time.Time
}

// relayAdmission 中继双池准入控制器：
//   - 本群主池（global/peers/ips）：服务同网络密钥且通过挑战验组的节点；
//   - 全域协助小池（assistGlobal/assistPeers/assistIPs）：仅在开启全域共享时服务异群/异渠道打洞跳板；
//   - 未认证请求由独立短时闸门（requests/checking）限频，绝不污染授权池内存与配额。
type relayAdmission struct {
	mu     sync.Mutex
	acl    relayv2.ACLFilter
	guard  *RelayGuard
	now    func() time.Time
	global relayAdmissionState
	peers  map[peer.ID]*relayAdmissionState
	ips    map[netip.Prefix]*relayAdmissionState
	// 全域协助打洞小池（与本群主池物理隔离）。
	assistGlobal relayAdmissionState
	assistPeers  map[peer.ID]*relayAdmissionState
	assistIPs    map[netip.Prefix]*relayAdmissionState
	// 未认证/鉴权回调短期防洪水闸门（1024 次/秒、16 并发），洪水停止 1 秒后即自愈。
	requests []time.Time
	checking int
}

func newRelayAdmission(acl relayv2.ACLFilter) *relayAdmission {
	return newRelayAdmissionWithGuard(acl, nil)
}

func newRelayAdmissionWithGuard(acl relayv2.ACLFilter, guard *RelayGuard) *relayAdmission {
	return &relayAdmission{
		acl:         acl,
		guard:       guard,
		now:         time.Now,
		peers:       make(map[peer.ID]*relayAdmissionState),
		ips:         make(map[netip.Prefix]*relayAdmissionState),
		assistPeers: make(map[peer.ID]*relayAdmissionState),
		assistIPs:   make(map[netip.Prefix]*relayAdmissionState),
	}
}

func keepRelayTimes(ts []time.Time, since time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(since) {
		i++
	}
	return ts[i:]
}

func (s *relayAdmissionState) pruneWithLease(now time.Time, lease time.Duration) {
	s.reserve = keepRelayTimes(s.reserve, now.Add(-time.Minute))
	s.connect = keepRelayTimes(s.connect, now.Add(-time.Hour))
	s.leases = keepRelayTimes(s.leases, now.Add(-lease))
}
func (s *relayAdmissionState) prune(now time.Time) {
	s.pruneWithLease(now, relayCircuitLease)
}
func (s *relayAdmissionState) empty() bool {
	return len(s.reserve)+len(s.connect)+len(s.leases) == 0
}
func relayRecent(ts []time.Time, since time.Time) int {
	return len(keepRelayTimes(ts, since))
}

// relayIPKey 将来源地址归一化为限流桶键：IPv4 按 /32、IPv6 按 /64 归并，
// 防止同一台 IPv6 主机通过轮换接口后缀绕过单 IP 限额；非 IP 地址共享同一兜底桶。
func relayIPKey(addr ma.Multiaddr) netip.Prefix {
	ip, ok := AddrIP(addr)
	if !ok {
		return netip.Prefix{}
	}
	ip = ip.Unmap()
	bits := 64
	if ip.Is4() {
		bits = 32
	}
	return netip.PrefixFrom(ip, bits).Masked()
}

func (a *relayAdmission) prune(now time.Time) {
	a.global.prune(now)
	for id, s := range a.peers {
		s.prune(now)
		if s.empty() {
			delete(a.peers, id)
		}
	}
	for ip, s := range a.ips {
		s.prune(now)
		if s.empty() {
			delete(a.ips, ip)
		}
	}
	a.assistGlobal.pruneWithLease(now, relayAssistCircuitLease)
	for id, s := range a.assistPeers {
		s.pruneWithLease(now, relayAssistCircuitLease)
		if s.empty() {
			delete(a.assistPeers, id)
		}
	}
	for ip, s := range a.assistIPs {
		s.pruneWithLease(now, relayAssistCircuitLease)
		if s.empty() {
			delete(a.assistIPs, ip)
		}
	}
}

// lookupPoolStates 在容量校验通过后按需分配配额记录（本群主池与全域小池共用实现）。
// 边界：绝不淘汰仍在有效期内的活跃记录，否则攻击者轮换 PeerID/IP 既会撑爆内存又能刷掉配额。
func lookupPoolStates(
	peers map[peer.ID]*relayAdmissionState,
	ips map[netip.Prefix]*relayAdmissionState,
	maxPeers, maxIPs int,
	src, dest peer.ID,
	ip netip.Prefix,
) (*relayAdmissionState, *relayAdmissionState, *relayAdmissionState, bool) {
	needed := 0
	if peers[src] == nil {
		needed++
	}
	if dest != "" && dest != src && peers[dest] == nil {
		needed++
	}
	if len(peers)+needed > maxPeers || (ips[ip] == nil && len(ips) >= maxIPs) {
		return nil, nil, nil, false
	}
	if peers[src] == nil {
		peers[src] = &relayAdmissionState{}
	}
	if dest != "" && peers[dest] == nil {
		peers[dest] = &relayAdmissionState{}
	}
	if ips[ip] == nil {
		ips[ip] = &relayAdmissionState{}
	}
	return peers[src], peers[dest], ips[ip], true
}

func (a *relayAdmission) assistStates(src, dest peer.ID, ip netip.Prefix) (*relayAdmissionState, *relayAdmissionState, *relayAdmissionState, bool) {
	return lookupPoolStates(a.assistPeers, a.assistIPs, relayAssistMaxPeers, relayAssistMaxIPs, src, dest, ip)
}

func (a *relayAdmission) states(src, dest peer.ID, ip netip.Prefix) (*relayAdmissionState, *relayAdmissionState, *relayAdmissionState, bool) {
	return lookupPoolStates(a.peers, a.ips, relayAdmissionMaxPeers, relayAdmissionMaxIPs, src, dest, ip)
}

func (a *relayAdmission) classifyMembership(check func() RelayTier) RelayTier {
	if a.acl == nil {
		return RelayTierGroup
	}
	a.mu.Lock()
	now := a.now()
	a.requests = keepRelayTimes(a.requests, now.Add(-time.Second))
	if len(a.requests) >= 1024 || a.checking >= 64 {
		a.mu.Unlock()
		return RelayTierDeny
	}
	a.requests = append(a.requests, now)
	a.checking++
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.checking--; a.mu.Unlock() }()
	return check()
}

func (a *relayAdmission) reserveTier(p peer.ID, addr ma.Multiaddr) RelayTier {
	if a.acl == nil {
		return RelayTierGroup
	}
	if ta, ok := a.acl.(RelayTierACL); ok {
		return ta.RelayReserveTier(p, addr)
	}
	if a.acl.AllowReserve(p, addr) {
		return RelayTierGroup
	}
	return RelayTierDeny
}

func (a *relayAdmission) connectTier(src peer.ID, addr ma.Multiaddr, dest peer.ID) RelayTier {
	if a.acl == nil {
		return RelayTierGroup
	}
	if ta, ok := a.acl.(RelayTierACL); ok {
		return ta.RelayConnectTier(src, addr, dest)
	}
	if a.acl.AllowConnect(src, addr, dest) {
		return RelayTierGroup
	}
	return RelayTierDeny
}

func (a *relayAdmission) AllowReserve(p peer.ID, addr ma.Multiaddr) bool {
	if p == "" {
		return false
	}
	if a.guard != nil && !a.guard.CanAcceptRelay(a.now()) {
		return false
	}
	tier := a.classifyMembership(func() RelayTier { return a.reserveTier(p, addr) })
	if tier == RelayTierDeny {
		return false
	}
	a.mu.Lock()
	now := a.now()
	a.prune(now)
	var ok bool
	if tier == RelayTierGlobalAssist {
		s, _, ip, ready := a.assistStates(p, "", relayIPKey(addr))
		if ready {
			ok = len(a.assistGlobal.reserve) < 16 && len(s.reserve) < 2 && len(ip.reserve) < 4
		}
		if ok {
			a.assistGlobal.reserve = append(a.assistGlobal.reserve, now)
			s.reserve = append(s.reserve, now)
			ip.reserve = append(ip.reserve, now)
		}
	} else {
		s, _, ip, ready := a.states(p, "", relayIPKey(addr))
		if ready {
			ok = len(a.global.reserve) < 128 && len(s.reserve) < 6 && len(ip.reserve) < 24
		}
		if ok {
			a.global.reserve = append(a.global.reserve, now)
			s.reserve = append(s.reserve, now)
			ip.reserve = append(ip.reserve, now)
		}
	}
	a.mu.Unlock()
	// Membership was checked for this renewal, never cached by admission.
	return ok
}

func (a *relayAdmission) AllowConnect(src peer.ID, addr ma.Multiaddr, dest peer.ID) bool {
	started := a.now()
	if src == "" || dest == "" || src == dest {
		return false
	}
	if a.guard != nil && !a.guard.CanAcceptRelay(started) {
		return false
	}
	tier := a.classifyMembership(func() RelayTier { return a.connectTier(src, addr, dest) })
	if tier == RelayTierDeny {
		return false
	}
	// Expire slow decisions; only verified requests consume circuit quotas.
	if a.now().Sub(started) >= time.Minute || !a.admitConnect(src, addr, dest, tier) {
		return false
	}
	// Start the circuit lease AFTER the external ACL returns: even a slow
	// caller must not shorten the lifetime of the concurrency accounting.
	a.mu.Lock()
	now := a.now()
	a.prune(now)
	if tier == RelayTierGlobalAssist {
		s, d, ip, ok := a.assistStates(src, dest, relayIPKey(addr))
		if !ok || len(a.assistGlobal.leases) >= 4 || len(s.leases) >= 1 || len(d.leases) >= 1 || len(ip.leases) >= 2 {
			a.mu.Unlock()
			return false
		}
		for _, state := range []*relayAdmissionState{&a.assistGlobal, s, d, ip} {
			state.leases = append(state.leases, now)
		}
	} else {
		s, d, ip, ok := a.states(src, dest, relayIPKey(addr))
		if !ok || len(a.global.leases) >= groupRelayMaxGlobalLeases ||
			len(s.leases) >= groupRelayMaxPeerLeases || len(d.leases) >= groupRelayMaxPeerLeases ||
			len(ip.leases) >= groupRelayMaxIPLeases {
			a.mu.Unlock()
			return false
		}
		for _, state := range []*relayAdmissionState{&a.global, s, d, ip} {
			state.leases = append(state.leases, now)
		}
	}
	a.mu.Unlock()
	if a.guard != nil {
		a.guard.noteConnectTier(dest, tier, now)
	}
	return true
}

func (a *relayAdmission) admitConnect(src peer.ID, addr ma.Multiaddr, dest peer.ID, tier RelayTier) bool {
	if src == "" || dest == "" || src == dest {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.prune(now)
	if tier == RelayTierGlobalAssist {
		s, d, ip, ok := a.assistStates(src, dest, relayIPKey(addr))
		if !ok {
			return false
		}
		// 全域协助小池：每分钟全机 ≤4、每小时全机 ≤16；单 Peer ≤1/分 & ≤2/时；单 IP ≤2/分 & ≤4/时。
		if len(a.assistGlobal.connect) >= 16 || relayRecent(a.assistGlobal.connect, now.Add(-time.Minute)) >= 4 ||
			len(s.connect) >= 2 || len(d.connect) >= 2 ||
			relayRecent(s.connect, now.Add(-time.Minute)) >= 1 || relayRecent(d.connect, now.Add(-time.Minute)) >= 1 ||
			len(ip.connect) >= 4 || relayRecent(ip.connect, now.Add(-time.Minute)) >= 2 {
			return false
		}
		for _, state := range []*relayAdmissionState{&a.assistGlobal, s, d, ip} {
			state.connect = append(state.connect, now)
		}
		return true
	}
	s, d, ip, ok := a.states(src, dest, relayIPKey(addr))
	if !ok {
		return false
	}
	// Sliding windows, not resettable fixed buckets. Every attempt precharges
	// the circuit allowance, with no early refund. Real byte rate and hourly
	// volume are additionally enforced by RelayGuard on the bridged stream.
	if len(a.global.connect) >= groupRelayMaxGlobalConnectHour || relayRecent(a.global.connect, now.Add(-time.Minute)) >= groupRelayMaxGlobalConnectMin ||
		len(s.connect) >= groupRelayMaxPeerConnectHour || len(d.connect) >= groupRelayMaxPeerConnectHour ||
		relayRecent(s.connect, now.Add(-time.Minute)) >= groupRelayMaxPeerConnectMin || relayRecent(d.connect, now.Add(-time.Minute)) >= groupRelayMaxPeerConnectMin ||
		len(ip.connect) >= groupRelayMaxIPConnectHour || relayRecent(ip.connect, now.Add(-time.Minute)) >= groupRelayMaxIPConnectMin {
		return false
	}
	for _, state := range []*relayAdmissionState{&a.global, s, d, ip} {
		state.connect = append(state.connect, now)
	}
	return true
}
