package serverless

import (
	"context"
	"fmt"
	"time"

	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
)

const (
	// memberDirectDialTimeout 直连预算。对端直连地址可能已经是黑洞
	// （NAT 重映射、IPv6 隐私地址滚动），必须给够时间再判失败。
	memberDirectDialTimeout = 10 * time.Second
	// memberRelayDialTimeout 中继兜底总预算（整段，不是每条路径）。经中继要
	// 多跳 Relay 转发，RTT 天然高于直连（实测跨省中继单次可达数秒）。
	memberRelayDialTimeout = 30 * time.Second
	// memberRelayAttemptTimeout 单个中继候选的预算上限。整段预算再按剩余
	// 候选数摊分取小值：既能覆盖全部 10 个有界候选，又不让少数黑洞候选把整轮拖死。
	memberRelayAttemptTimeout = 6 * time.Second
	// memberRelayDialCandidates 一轮最多试几个中继候选：与预约池上限（relayCandidatesMax=10）
	// 对齐，避免单栈成员因双栈中继 PeerID 字典序靠后（如排第 5）被永久截断。
	memberRelayDialCandidates = relayCandidatesMax
	// memberRelayAddrsPerCandidate 同一个中继上最多试两条承载地址（双栈按 v6/v4 交错）。
	memberRelayAddrsPerCandidate = 2
)

// connectMember 建立到成员的 libp2p 连接：先直连，失败后经中继兜底。
//
// 为什么必须有中继兜底（2026-11-20 实机缺陷）：两端都在 NAT 后时，peerstore
// 里的直连地址会全部失效；而发现链会把 /p2p-circuit 地址当作「结构性有害」
// 主动清理（p2pkit.PrunePeerstoreAddrs），所以「只拨 peerstore 地址」等价于
// 「直连一失败就再无手段」。控制面（成员握手）没有这条兜底，而数据面
// （pkg/tunnel.openViaRelay）有——数据面又依赖控制面先确认成员才拿得到
// netmap 路由，于是形成死锁：成员永远离线，中继兜底永远触发不了。
//
// 这里把中继路径改成拨号时现拼：用本机已有预约的中继候选 + 目标 PeerID
// 组成 /p2p-circuit 路径，尝试结束后立即清掉临时写入的 circuit 地址，
// 避免 peerstore 被历史 circuit 变体刷爆。
func (d *Discovery) connectMember(ctx context.Context, id peer.ID) error {
	// 拨号前先压一遍膨胀的 peerstore，防止多网桥对端累积 60+ 条死地址撑爆出向限额。
	p2pkit.PrunePeerstoreAddrs(d.host.Peerstore(), id)
	directCtx, cancelDirect := context.WithTimeout(ctx, memberDirectDialTimeout)
	directErr := d.host.Connect(network.WithForceDirectDial(directCtx, "member direct dial"), peer.AddrInfo{ID: id})
	cancelDirect()
	if directErr == nil {
		return nil
	}
	relayCtx, cancelRelay := context.WithTimeout(ctx, memberRelayDialTimeout)
	defer cancelRelay()
	relayErr := d.connectMemberViaRelay(relayCtx, id)
	if relayErr != nil {
		return fmt.Errorf("直连失败（%v）；中继兜底失败: %w", directErr, relayErr)
	}
	d.logf("成员 %s 直连不通，已经中继建立连接", id.ShortString())
	return nil
}

// connectMemberViaRelay 取中继候选后逐个尝试打开到 target 的 circuit 路径。
//
// 只做连接建立，不做握手：握手由调用方在同一连接上走 info 协议完成，
// 这样连接与协议协商的失败原因能分开报，不再把链路抖动误报成「不同群」。
func (d *Discovery) connectMemberViaRelay(ctx context.Context, target peer.ID) error {
	candidates, err := d.Candidates(ctx, memberRelayDialCandidates)
	if err != nil {
		return fmt.Errorf("取中继候选失败: %w", err)
	}
	if len(candidates) == 0 {
		return fmt.Errorf("没有可用中继候选")
	}
	return d.connectMemberViaCandidates(ctx, target, candidates)
}

type dialBackoffProvider interface {
	Backoff() *swarm.DialBackoff
}

// clearPeerDialBackoff 清除目标节点的 swarm 拨号退避。
// 中继节点重启后目标会短暂返回 NO_RESERVATION，导致该 circuit 地址落入最长 5 分钟的
// swarm 退避表；进入新一轮中继兜底前清一次，避免恢复后长期被 dial backoff 挡住。
func (d *Discovery) clearPeerDialBackoff(target peer.ID) {
	if d.host == nil || d.host.Network() == nil {
		return
	}
	if bp, ok := d.host.Network().(dialBackoffProvider); ok {
		if b := bp.Backoff(); b != nil {
			b.Clear(target)
		}
	}
}

// connectMemberViaCandidates 用给定的中继候选逐个尝试建立 circuit 连接。
// 与候选来源解耦：候选既可以来自成员表（Candidates），也可以来自后续新增的
// 其他可信来源；测试也能确定性地覆盖拨号逻辑，不受本机网卡形态影响。
func (d *Discovery) connectMemberViaCandidates(ctx context.Context, target peer.ID, candidates []peer.AddrInfo) error {
	// 压缩存量地址并清理退避，确保本轮 circuit 尝试不被死直连或旧退避饿死。
	p2pkit.PrunePeerstoreAddrs(d.host.Peerstore(), target)
	d.clearPeerDialBackoff(target)

	var lastErr error
	attempted := 0
	ps := d.host.Peerstore()
	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		circuitAddrs := p2pkit.CircuitAddrs(candidate, target, memberRelayAddrsPerCandidate)
		if len(circuitAddrs) == 0 {
			continue
		}
		budget := memberRelayAttemptTimeout
		if deadline, ok := ctx.Deadline(); ok {
			remaining := len(candidates) - i
			if remaining < 1 {
				remaining = 1
			}
			// 按剩余候选数均分但不高于单候选上限：既保证后面候选有机会，也允许首候选及时成功。
			if share := time.Until(deadline) / time.Duration(remaining); share < budget {
				budget = share
			}
		}
		if budget <= 0 {
			return ctx.Err()
		}
		attempted += len(circuitAddrs)
		// 同一候选的双栈（v6 + v4）路径并发尝试：纯 IPv6 节点走 v6 秒通、纯 IPv4 节点走 v4 秒通，
		// 不必先在不可达协议族上白等超时；不带 WithAllowLimitedConn，确保即便当前只存在
		// 老版本对端发起的入向私有中继连接（会 Reset 入向 info 流），仍能真正拨出本端
		// 独立的出向中继连接到对端 Swarm；尝试结束后立刻撤销临时写入的 circuit 地址。
		attemptCtx, cancel := context.WithTimeout(ctx, budget)
		err := d.host.Connect(attemptCtx, peer.AddrInfo{ID: target, Addrs: circuitAddrs})
		cancel()
		// BasicHost.Connect / Swarm.addrsForDial 可能以带或不带尾部 /p2p/<target> 两种形态写入
		// 临时 circuit 地址；统一走 PrunePeerstoreAddrs 彻底清净，不给 peerstore 留残留。
		p2pkit.PrunePeerstoreAddrs(ps, target)
		if err == nil {
			d.logf("中继路径可用：经 %s 连到 %s", candidate.ID.ShortString(), target.ShortString())
			return nil
		}
		lastErr = err
	}
	if lastErr == nil {
		return fmt.Errorf("中继候选都拼不出可用承载地址")
	}
	return fmt.Errorf("尝试 %d 条中继路径均失败: %w", attempted, lastErr)
}
