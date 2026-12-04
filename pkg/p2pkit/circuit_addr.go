package p2pkit

import (
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	// maxCircuitUnderlayScan 单个候选最多扫描多少条承载地址。
	// 一台装了 WSL / VMware 的机器会通告几十条（多网卡 × 多端口 × 多传输），
	// 全试一遍会把拨号预算耗光，还得不到更多成功率。
	maxCircuitUnderlayScan = 12
	// maxCircuitUnderlayBytes 单条承载地址的长度上限：超过它的基本是畸形地址。
	maxCircuitUnderlayBytes = 2048
)

// CircuitAddrs 拼出「经 candidate 这个中继访问 target」的 circuit 路径地址。
//
// 这是中继兜底拨号的唯一地址构造入口，供数据面（pkg/tunnel）与控制面
// （pkg/serverless 成员握手）共用：两处如果各写一份，中继地址格式一变就会
// 出现「一条路能通、另一条路永远通不了」的半死状态。
//
// 只接受能承载 libp2p 的 underlay 地址，四类一律跳过：
//   - 已带 /p2p-circuit：经中继再预约中继会成环，永远拨不通；
//   - lanet overlay（10.7.0.0/16）：那是隧道内的虚拟地址，拨它会递归拨隧道；
//   - 空地址 / 超长地址：畸形输入，交给拨号侧只会白等；
//   - /p2p/<别人> 结尾且与候选不符：地址里的节点不是这个候选，拼出来必然错。
//
// 每条候选最多返回 maxAddrs 条（调用方一般传 2）：候选的中继之间可以切换，
// 但同一个中继上试太多地址没有收益，只会拖长单轮恢复时间。
//
// 双栈兼顾：若候选同时持有 IPv6 与 IPv4 承载地址，按地址族轮流交错选取
// （先保住首选族的头一条，再给另一地址族留名额），避免双栈中继把同族的
// TCP + QUIC 两条直接占满 maxAddrs=2 的名额，导致纯 IPv6 或纯 IPv4 节点
// 拼不出本机可达的中继桥接路径。
func CircuitAddrs(candidate peer.AddrInfo, target peer.ID, maxAddrs int) []ma.Multiaddr {
	if candidate.ID == "" || target == "" || candidate.ID == target || maxAddrs <= 0 {
		return nil
	}
	bases := make([]ma.Multiaddr, 0, maxCircuitUnderlayScan)
	seen := make(map[string]bool, maxCircuitUnderlayScan)
	for i, addr := range candidate.Addrs {
		if i >= maxCircuitUnderlayScan {
			break
		}
		if addr == nil || len(addr.Bytes()) > maxCircuitUnderlayBytes {
			continue
		}
		if isCircuitAddr(addr) || IsLanetOverlayAddr(addr) {
			continue
		}
		base := addr
		// 承载地址自带 /p2p/<候选> 时剥掉再拼，保证最终路径里的中继身份唯一。
		if _, err := base.ValueForProtocol(ma.P_P2P); err == nil {
			ai, err := peer.AddrInfoFromP2pAddr(base)
			if err != nil || ai.ID != candidate.ID || len(ai.Addrs) == 0 {
				continue
			}
			base = ai.Addrs[0]
		}
		key := base.String()
		if seen[key] {
			continue
		}
		seen[key] = true
		bases = append(bases, base)
	}
	ordered := interleaveByAddrFamily(bases)
	if len(ordered) > maxAddrs {
		ordered = ordered[:maxAddrs]
	}
	out := make([]ma.Multiaddr, 0, len(ordered))
	relaySeg := ma.StringCast("/p2p/" + candidate.ID.String())
	circuitSeg := ma.StringCast("/p2p-circuit/p2p/" + target.String())
	for _, base := range ordered {
		out = append(out, base.Encapsulate(relaySeg).Encapsulate(circuitSeg))
	}
	return out
}

// interleaveByAddrFamily 按地址族（按首次出现顺序）轮询交错重排地址，
// 每个地址族内部保持原始优先级顺序。单栈输入保持原序不变。
func interleaveByAddrFamily(addrs []ma.Multiaddr) []ma.Multiaddr {
	if len(addrs) <= 1 {
		return addrs
	}
	var buckets [3][]ma.Multiaddr
	var order []int
	seenBucket := [3]bool{}
	for _, a := range addrs {
		b := addrFamilyBucket(a)
		if !seenBucket[b] {
			seenBucket[b] = true
			order = append(order, b)
		}
		buckets[b] = append(buckets[b], a)
	}
	if len(order) <= 1 {
		return addrs
	}
	out := make([]ma.Multiaddr, 0, len(addrs))
	for round := 0; len(out) < len(addrs); round++ {
		for _, b := range order {
			if round < len(buckets[b]) {
				out = append(out, buckets[b][round])
			}
		}
	}
	return out
}

// addrFamilyBucket 将承载地址按协议族分桶：0=IPv6、1=IPv4、2=其它（如 /dns）。
func addrFamilyBucket(a ma.Multiaddr) int {
	if ip, ok := AddrIP(a); ok {
		if ip.Is6() && !ip.Is4In6() {
			return 0
		}
		return 1
	}
	return 2
}
