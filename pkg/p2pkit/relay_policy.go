package p2pkit

import (
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
)

const (
	// 单条本群中继电路默认硬上限：最长 10 分钟、单向 32 MiB（可在配置中调整）。
	// 既满足正常隧道通信，又锁死单流风险；断开重连还会继续消耗准入窗口、全局速率与小时总流量配额。
	relayCircuitDuration = 10 * time.Minute
)

// relayResources 构造 Circuit Relay v2 资源上限（单条电路由配置决定，其余预约/槽位为固定硬上限）。
// MaxCircuits 设为 32：纯 IPv6 / 单栈节点需经唯一双栈中继同时维持多条跨栈控制与隧道电路
// （每个对端控制面+数据面最多占 2 条），此前写死 4 会让第 3~5 个成员直接触发 RESOURCE_LIMIT_EXCEEDED。
func relayResources(cfg RelayLimitsConfig) relayv2.Resources {
	norm := cfg.Normalize()
	return relayv2.Resources{
		Limit:           &relayv2.RelayLimit{Duration: relayCircuitDuration, Data: int64(norm.CircuitMB) << 20},
		ReservationTTL:  20 * time.Minute,
		MaxReservations: 128, MaxCircuits: 32, BufferSize: 2048,
		MaxReservationsPerPeer: 1, MaxReservationsPerIP: 8, MaxReservationsPerASN: 32,
	}
}

// nodeRelayOptions 为所有中继入口（普通、Always、Dedicated）统一挂载有限资源与防吸血准入器。
// 当调用方传 nil ACL 时仅保留底层开放成员语义，绝不放开资源与流量硬上限。
func nodeRelayOptions(acl relayv2.ACLFilter, cfg RelayLimitsConfig, guard *RelayGuard) []relayv2.Option {
	return []relayv2.Option{
		relayv2.WithResources(relayResources(cfg)),
		relayv2.WithACL(newRelayAdmissionWithGuard(acl, guard)),
	}
}

// relayResourceManager 创建固定上限的 libp2p ResourceManager。
//
// 设计原因：libp2p 默认限额会按宿主机物理内存与 FD 数量自动膨胀，在大内存机器上等同无上限；
// 这里基于配置的 MaxConns（默认 256，范围 32~1024）推导固定连接/流/内存上限，
// 在进入中继 ACL 之前就先拦住异常连接与流洪水。
func relayResourceManager(cfg RelayLimitsConfig) (network.ResourceManager, error) {
	maxConns := cfg.Normalize().MaxConns
	inOutConns := maxConns * 3 / 4
	if inOutConns < 16 {
		inOutConns = 16
	}
	streams := maxConns * 4
	inOutStreams := maxConns * 3
	transientConns := maxConns / 2
	if transientConns < 32 {
		transientConns = 32
	}
	if transientConns > 128 {
		transientConns = 128
	}
	transientInOut := transientConns * 3 / 4
	if transientInOut < 24 {
		transientInOut = 24
	}

	defaults := rcmgr.DefaultLimits
	limits := rcmgr.PartialLimitConfig{
		System: rcmgr.ResourceLimits{
			Conns:           rcmgr.LimitVal(maxConns),
			ConnsInbound:    rcmgr.LimitVal(inOutConns),
			ConnsOutbound:   rcmgr.LimitVal(inOutConns),
			Streams:         rcmgr.LimitVal(streams),
			StreamsInbound:  rcmgr.LimitVal(inOutStreams),
			StreamsOutbound: rcmgr.LimitVal(inOutStreams),
			FD:              rcmgr.LimitVal(maxConns),
			Memory:          128 << 20,
		},
		Transient: rcmgr.ResourceLimits{
			Conns:           rcmgr.LimitVal(transientConns),
			ConnsInbound:    rcmgr.LimitVal(transientInOut),
			ConnsOutbound:   rcmgr.LimitVal(transientInOut),
			Streams:         rcmgr.LimitVal(transientConns * 2),
			StreamsInbound:  rcmgr.LimitVal(transientInOut * 2),
			StreamsOutbound: rcmgr.LimitVal(transientInOut * 2),
			FD:              rcmgr.LimitVal(transientConns),
			Memory:          16 << 20,
		},
		// 单对端出向并发拨号（如纯 IPv6 节点拨多网卡 IPv4 对端）容易瞬时占满 8 条连接槽，
		// 导致紧随其后的中继 circuit 拨号直接报 cannot reserve outbound connection；
		// 放宽单对端出向/总连接至 32（仍远低于 System 上限），避免死直连地址饿死中继兜底。
		PeerDefault: rcmgr.ResourceLimits{Conns: 32, ConnsInbound: 16, ConnsOutbound: 32,
			Streams: 64, StreamsInbound: 48, StreamsOutbound: 48, FD: 32, Memory: 16 << 20},
	}.Build(defaults.Scale(0, 0))
	return rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(limits))
}
