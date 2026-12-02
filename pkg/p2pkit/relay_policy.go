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
	relayCircuitDuration       = 10 * time.Minute
	relayCircuitBytes    int64 = int64(DefaultRelayCircuitMB) << 20
)

// relayResources 构造 Circuit Relay v2 资源上限（单条电路由配置决定，其余预约/槽位为固定硬上限）。
func relayResources(cfg RelayLimitsConfig) relayv2.Resources {
	norm := cfg.Normalize()
	return relayv2.Resources{
		Limit:           &relayv2.RelayLimit{Duration: relayCircuitDuration, Data: int64(norm.CircuitMB) << 20},
		ReservationTTL:  20 * time.Minute,
		MaxReservations: 128, MaxCircuits: 4, BufferSize: 2048,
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
	transientConns := maxConns / 4
	if transientConns < 16 {
		transientConns = 16
	}
	if transientConns > 64 {
		transientConns = 64
	}
	transientInOut := transientConns * 3 / 4
	if transientInOut < 12 {
		transientInOut = 12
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
		PeerDefault: rcmgr.ResourceLimits{Conns: 8, ConnsInbound: 8, ConnsOutbound: 8,
			Streams: 64, StreamsInbound: 48, StreamsOutbound: 48, FD: 8, Memory: 16 << 20},
	}.Build(defaults.Scale(0, 0))
	return rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(limits))
}
