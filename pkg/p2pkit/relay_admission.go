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
	relayAdmissionMaxIPs   = 256
	// 全域协助小池独立状态上限，绝不挤占本群主池额度。
	relayAssistMaxPeers = 256
	relayAssistMaxIPs   = 128
	// ACLFilter has no circuit-close callback. Conservatively retain a slot
	// through ConnectTimeout + HandshakeTimeout + circuit lifetime + margin.
	// Failed/early-closed circuits do NOT refund slots or traffic quota.
	relayCircuitLease       = relayCircuitDuration + 3*time.Minute
	relayAssistCircuitLease = relayGlobalAssistCircuitDuration + 15*time.Second
)

type relayAdmissionState struct {
	reserve []time.Time
	connect []time.Time
	leases  []time.Time
}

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
	// Unauthenticated work has a separate short-lived, fixed-size gate. It
	// cannot allocate identity records or consume authorized traffic quotas.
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

// Exact IPv4, /64 IPv6: rotating interface IDs cannot reset a host's quotas.
// Non-IP transports share one bucket instead of escaping IP accounting.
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

func (a *relayAdmission) assistStates(src, dest peer.ID, ip netip.Prefix) (*relayAdmissionState, *relayAdmissionState, *relayAdmissionState, bool) {
	needed := 0
	if a.assistPeers[src] == nil {
		needed++
	}
	if dest != "" && dest != src && a.assistPeers[dest] == nil {
		needed++
	}
	if len(a.assistPeers)+needed > relayAssistMaxPeers || (a.assistIPs[ip] == nil && len(a.assistIPs) >= relayAssistMaxIPs) {
		return nil, nil, nil, false
	}
	if a.assistPeers[src] == nil {
		a.assistPeers[src] = &relayAdmissionState{}
	}
	if dest != "" && a.assistPeers[dest] == nil {
		a.assistPeers[dest] = &relayAdmissionState{}
	}
	if a.assistIPs[ip] == nil {
		a.assistIPs[ip] = &relayAdmissionState{}
	}
	return a.assistPeers[src], a.assistPeers[dest], a.assistIPs[ip], true
}

// Allocate only after capacity checks. Never evict live quota records: otherwise
// PeerID/IP rotation could both grow memory and reset the traffic budget.
func (a *relayAdmission) states(src, dest peer.ID, ip netip.Prefix) (*relayAdmissionState, *relayAdmissionState, *relayAdmissionState, bool) {
	needed := 0
	if a.peers[src] == nil {
		needed++
	}
	if dest != "" && dest != src && a.peers[dest] == nil {
		needed++
	}
	if len(a.peers)+needed > relayAdmissionMaxPeers || (a.ips[ip] == nil && len(a.ips) >= relayAdmissionMaxIPs) {
		return nil, nil, nil, false
	}
	if a.peers[src] == nil {
		a.peers[src] = &relayAdmissionState{}
	}
	if dest != "" && a.peers[dest] == nil {
		a.peers[dest] = &relayAdmissionState{}
	}
	if a.ips[ip] == nil {
		a.ips[ip] = &relayAdmissionState{}
	}
	return a.peers[src], a.peers[dest], a.ips[ip], true
}

func (a *relayAdmission) classifyMembership(check func() RelayTier) RelayTier {
	a.mu.Lock()
	now := a.now()
	a.requests = keepRelayTimes(a.requests, now.Add(-time.Second))
	if len(a.requests) >= 1024 || a.checking >= 16 {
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
		if !ok || len(a.global.leases) >= 64 || len(s.leases) >= 4 || len(d.leases) >= 4 || len(ip.leases) >= 8 {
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
	if len(a.global.connect) >= 128 || relayRecent(a.global.connect, now.Add(-time.Minute)) >= 32 ||
		len(s.connect) >= 12 || len(d.connect) >= 12 ||
		relayRecent(s.connect, now.Add(-time.Minute)) >= 4 || relayRecent(d.connect, now.Add(-time.Minute)) >= 4 ||
		len(ip.connect) >= 32 || relayRecent(ip.connect, now.Add(-time.Minute)) >= 8 {
		return false
	}
	for _, state := range []*relayAdmissionState{&a.global, s, d, ip} {
		state.connect = append(state.connect, now)
	}
	return true
}
