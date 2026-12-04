// 本文件：中继候选治理 + 「常驻中继预约」。
//
// ============================ 为什么需要 ============================
//
// 无服务器（standalone）模式下，SDK 的 Client.Run 在 `c.disc != nil` 时直接
// return（见 sdk/go/lanet/client.go），**从不调用 EnsureRelayReservation**。
// 而发行形态 `lanet` 只有一个程序、跑的就是 standalone 分支——也就是说
// 现网所有节点里，没有一个会主动去预约 circuitv2 中继。叠加两条 go-libp2p
// 的硬约束，纯 NAT 群（谁都没有公网 IP）就彻底建不起连接：
//
//  1. circuitv2 中继服务端对没有预约的请求直接回 NO_RESERVATION，不转发；
//  2. DCUtR 打洞要求「打洞请求必须来自已经在中继链路上的对端」
//     （go-libp2p/p2p/protocol/holepunch/svc.go：a hole punch request should
//     only come from peers behind a relay）。
//
// 于是「没有公网设备 → 找不到好友也打不了洞」并非拓扑必然，而是这段代码
// 缺失导致的。这里补上常驻预约：入网后周期性向候选预约，向全部有界候选预约以增加双方共享中继的机会。
//
// ============================ 候选怎么挑 ============================
//
// 原实现是「遍历成员表取前 N 个」，有三个真机实证的问题：
//   - 成员表是 map，遍历顺序随机 → 每次给的候选都不一样，autorelay 反复
//     对着不同节点重试；
//   - 不过滤地址：历史身份遗留的 169.254.x.x（link-local）与 /p2p-circuit
//     地址也会被当候选，前者对别的机器永远不可达，后者等于「经中继去预约
//     另一个中继」，成环且几乎必然失败；
//   - 不过滤成员新鲜度：已经超期（等同幽灵）的成员仍会被挑中，白等一轮超时。
//
// 现在按「当前已连上的群成员 → 已验证种子 → 近期活跃成员」的顺序给候选，
// 且统一做地址筛选，行为稳定且不浪费拨号预算。
package serverless

import (
	"context"
	"sort"
	"time"

	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	// relayCandidatesMax 单次交给 autorelay 的候选上限。
	relayCandidatesMax = 10
	// relayReserveNumber 每轮预约全部有界候选，增加目标与发起方共享中继的机会。
	relayReserveNumber = relayCandidatesMax
	// relayReserveInitialDelay 入网后多久开始第一次预约：避开启动期的
	// DHT 自举与首轮广播，那段时间连候选都还没进成员表。
	relayReserveInitialDelay = 12 * time.Second
	// relayReserveInterval 每分钟补充新成员/新中继预约，不再等 15 分钟。
	relayReserveInterval = time.Minute
	// relayReserveBudget 单轮预约的总预算（内部每个候选最多 3s，按剩余时间平分）。
	relayReserveBudget = 30 * time.Second
	// relayReserveLogEvery 连续失败时每多少次打一条日志（降噪：
	// 纯 NAT 群里没有公网设备时，预约失败是常态，不该刷屏）。
	relayReserveLogEvery = 4
)

// relayUsableAddrs 从对端的已知地址里挑出「可用于中继预约」的那些。
//
// 剔除三类：
//   - /p2p-circuit 中继地址：经中继去预约另一个中继会让保底链路依赖别人的
//     保底链路，成环且必然失败；
//   - 链路本地（169.254/16、fe80::/10）：只在同一物理链路上有意义，
//     对另一台机器永远不可达；
//   - 回环 / 未指定：本来就是监听或本机地址，不是可拨地址。
//
// 其余地址按可达性排序（公网 IPv6 → 出网网卡私网 → 公网 IPv4 → …），
// 让 autorelay 先试最可能通的。
func relayUsableAddrs(addrs []ma.Multiaddr) []ma.Multiaddr {
	out := make([]ma.Multiaddr, 0, len(addrs))
	for _, a := range p2pkit.SortByReachability(addrs) {
		if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil {
			continue
		}
		ip, ok := p2pkit.AddrIP(a)
		if !ok {
			continue
		}
		if ip.IsLinkLocalUnicast() || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		out = append(out, a)
	}
	return out
}

// relayCandidate 内部排序用的候选表示。
type relayCandidate struct {
	id        peer.ID
	peerID    string
	lastSeen  time.Time
	addrs     []ma.Multiaddr
	connected bool
	hop       bool // 已知支持中继服务；未知能力仍可作为兜底探测
	dualStack bool // 同时具备可用 IPv4 与 IPv6 地址（可桥接纯 IPv6 ↔ 纯 IPv4）
	tier      int  // 0 = 种子，1 = 成员
}

// hasDualStackAddrs 报告候选地址集合是否同时包含可用 IPv4 与 IPv6 地址。
// 兼具双栈的中继既能服务同栈又能做 v6↔v4 桥接，在同级候选中应排在单栈节点之前，
// 避免纯 IPv4 节点按 PeerID 字典序把双栈公网中继挤到截断位之后。
func hasDualStackAddrs(addrs []ma.Multiaddr) bool {
	var hasV4, hasV6 bool
	for _, a := range addrs {
		ip, ok := p2pkit.AddrIP(a)
		if !ok || ip.IsLinkLocalUnicast() || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		if ip.Is4() {
			hasV4 = true
		} else if ip.Is6() {
			hasV6 = true
		}
		if hasV4 && hasV6 {
			return true
		}
	}
	return false
}

// relayDirectAddrs 返回当前到 id 的真实非受限直连远端地址（去重，保序）。
//
// 为什么要把当前已直连地址置顶到中继候选地址之前：
// 历史 peerstore 里常残留中继节点旧的容器私网 IP（如 192.168.64.1），按静态
// 可达性排序（RankPrivateIPv4 < RankPublicIPv4）它会排在公网 IP（43.136.124.167）
// 前面；叠加上层每个中继只取 maxAddrs=2 条路径的截断，纯 IPv4 节点会拿到
// 「1 条不可达 IPv6 + 1 条废弃私网 IPv4」，完美错过此刻正在直连的真实公网地址。
// 优先使用已连通的远端地址，确保中继电路复用真实可达的承载链路。
func relayDirectAddrs(netw network.Network, id peer.ID) []ma.Multiaddr {
	if netw == nil {
		return nil
	}
	var out []ma.Multiaddr
	seen := make(map[string]bool)
	for _, c := range netw.ConnsToPeer(id) {
		if c.Stat().Limited {
			continue
		}
		a := c.RemoteMultiaddr()
		if a == nil {
			continue
		}
		if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil {
			continue
		}
		if ip, ok := p2pkit.AddrIP(a); ok && (ip.IsLinkLocalUnicast() || ip.IsLoopback() || ip.IsUnspecified()) {
			continue
		}
		key := a.String()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}

// relayDirectConnection 只认可真实非受限直连，不能用 Connectedness 推断。
// 保留对回环地址的直连识别，兼容同机与单测场景。
func relayDirectConnection(netw network.Network, id peer.ID) bool {
	if netw == nil {
		return false
	}
	for _, c := range netw.ConnsToPeer(id) {
		if !c.Stat().Limited {
			if a := c.RemoteMultiaddr(); a != nil {
				if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err != nil {
					return true
				}
			}
		}
	}
	return false
}

// relayCandidateAddrs 汇总中继候选的可用承载地址：当前已直连的真实远端地址置顶，
// 其余候选按可达性排序接在后面。
func relayCandidateAddrs(netw network.Network, id peer.ID, known []ma.Multiaddr) ([]ma.Multiaddr, bool) {
	direct := relayDirectAddrs(netw, id)
	addrs := p2pkit.MergeAddrsFirst(direct, relayUsableAddrs(known))
	return addrs, len(direct) > 0 || relayDirectConnection(netw, id)
}

// collectRelayCandidates 收集并排序中继候选（调用方需已持 d.mu 读锁或无并发写）。
func (d *Discovery) collectRelayCandidates(ctx context.Context, number int) []peer.AddrInfo {
	self := d.host.ID()
	hop := func(id peer.ID) bool {
		ps, _ := d.host.Peerstore().SupportsProtocols(id, libprotocol.ID("/libp2p/circuit/relay/0.2.0/hop"))
		return len(ps) > 0
	}
	store := d.host.Peerstore()
	// 幽灵成员过滤：与 reapExpired 同一时限。超期未通讯的成员即使还在表里
	// （回收周期没到），也不该拿去预约。
	cutoff := time.Now().Add(-d.memberTTL)

	candidates := make([]relayCandidate, 0, len(d.members)+2)

	// 第一层：已验证种子。它们是「本机实测拨通过的入口」，最可能真的可用，
	// 且不要求同群、不要求加过好友（见 Config.SeedCandidates）。
	for _, ai := range d.seedCandidates(ctx, number) {
		if ai.ID == self || len(ai.Addrs) == 0 {
			continue
		}
		addrs, connected := relayCandidateAddrs(d.host.Network(), ai.ID, ai.Addrs)
		if len(addrs) == 0 {
			continue
		}
		candidates = append(candidates, relayCandidate{
			id: ai.ID, peerID: ai.ID.String(), addrs: addrs,
			connected: connected, hop: hop(ai.ID), tier: 0,
		})
	}

	// 第二层：已信任且近期握手成功的业务成员。
	for _, m := range d.members {
		if m.PeerID == self.String() || m.LastSeen.IsZero() || m.LastSeen.Before(cutoff) || !d.trustedNow(m.PeerID) {
			continue
		}
		id, err := peer.Decode(m.PeerID)
		if err != nil {
			continue
		}
		addrs, connected := relayCandidateAddrs(d.host.Network(), id, store.Addrs(id))
		if len(addrs) == 0 {
			continue
		}
		candidates = append(candidates, relayCandidate{
			id: id, peerID: m.PeerID, lastSeen: m.LastSeen, addrs: addrs,
			connected: connected, hop: hop(id), tier: 1,
		})
	}

	// 第三层：仅拥有新鲜同组挑战证明的协作节点，不进入业务 members。
	// 未验证的 hints 不在 ControlPeers 中；仍受 hop 能力、直连可达性及
	// 下层预约/连接/字节预算约束。同组身份不能解锁好友业务权限。
	for _, ai := range d.ControlPeers() {
		if ai.ID == self || !hop(ai.ID) {
			continue
		}
		addrs, connected := relayCandidateAddrs(d.host.Network(), ai.ID, ai.Addrs)
		if len(addrs) == 0 {
			continue
		}
		candidates = append(candidates, relayCandidate{
			id: ai.ID, peerID: ai.ID.String(), addrs: addrs,
			connected: connected, hop: true, tier: 2,
		})
	}

	// 稳定排序 + 去重 + 截断（抽成纯函数，便于单测）。
	return orderRelayCandidates(candidates, number)
}

// orderRelayCandidates 对候选做稳定排序、去重、截断，产出 peer.AddrInfo。
//
// 排序键（依次）：已知 HOP 能力 → 真实直连群成员 → 真实直连种子
// → 双栈承载能力（同时有 IPv4+IPv6，可桥接单栈成员）→ 其他已验证种子 → 其他成员 → 节点 ID。
// 新鲜度只作准入门，不按每轮握手时间重排，避免同样可靠的候选因时间戳变化反复抖动。
//
// 抽成独立纯函数的原因：真实 collectRelayCandidates 需要 libp2p host 才能跑，
// 而排序/去重/截断才是最容易出错、也最值得回归保护的部分。
func orderRelayCandidates(candidates []relayCandidate, number int) []peer.AddrInfo {
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.hop != b.hop {
			return a.hop
		}
		aMember, bMember := a.connected && a.tier == 1, b.connected && b.tier == 1
		if aMember != bMember {
			return aMember
		}
		if a.connected != b.connected {
			return a.connected
		}
		aDual, bDual := a.dualStack || hasDualStackAddrs(a.addrs), b.dualStack || hasDualStackAddrs(b.addrs)
		if aDual != bDual {
			return aDual
		}
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		return a.peerID < b.peerID
	})

	out := make([]peer.AddrInfo, 0, number)
	seen := make(map[peer.ID]bool, len(candidates))
	for _, c := range candidates {
		if len(out) >= number {
			break
		}
		if seen[c.id] {
			continue
		}
		seen[c.id] = true
		out = append(out, peer.AddrInfo{ID: c.id, Addrs: c.addrs})
	}
	return out
}

// startRelayReservation 启动常驻中继预约循环（异步、随 ctx 结束、只启一次）。
//
// 无服务器模式下这是唯一会让节点在中继上留下预约的地方（见文件头注释）。
// 每分钟尝试全部有界候选；日志仍降噪。局部预约成功不代表双向可通。
func (d *Discovery) startRelayReservation(ctx context.Context) {
	d.relayOnce.Do(func() {
		go func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(relayReserveInitialDelay):
			}

			fails := 0
			announced := false
			for {
				runCtx, cancel := context.WithTimeout(ctx, relayReserveBudget)
				err := d.reserveRelayCandidates(runCtx)
				cancel()
				switch {
				case err == nil:
					// 只在「首次成功」或「从中断中恢复」时打日志，避免每轮刷屏。
					if !announced || fails > 0 {
						d.logf("中继预约成功（本机可被经对应中继访问；互通仍需目标的共享预约）")
					}
					announced = true
					fails = 0
				default:
					fails++
					// 首轮必打一次，便于判断「是从来没有候选，还是候选都不给预约」；
					// 之后每 relayReserveLogEvery 次一条，避免纯 NAT 群刷屏。
					if fails == 1 || fails%relayReserveLogEvery == 0 {
						d.logf("中继预约未成功（第 %d 次，稍后自动重试）: %v", fails, err)
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(relayReserveInterval):
				}
			}
		}()
	})
}

// reserveRelayCandidates reserves on every bounded candidate, not just the first
// success: two peers with different preference orders need a shared target-side
// reservation. A successful local reservation alone never proves reachability.
func (d *Discovery) reserveRelayCandidates(ctx context.Context) error {
	candidates, err := d.Candidates(ctx, relayReserveNumber)
	if err != nil {
		return err
	}
	return d.reserveManaged(ctx, candidates)
}
