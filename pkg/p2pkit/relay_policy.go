package p2pkit

import (
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
)

const (
	// Ten minutes / 32 MiB per direction by default permits real tunnels,
	// while keeping single-circuit exposure bounded. Reconnects also consume
	// admission quotas and global hourly/rate budgets.
	relayCircuitDuration       = 10 * time.Minute
	relayCircuitBytes    int64 = int64(DefaultRelayCircuitMB) << 20
)

func relayResources(cfg RelayLimitsConfig) relayv2.Resources {
	norm := cfg.Normalize()
	return relayv2.Resources{
		Limit:           &relayv2.RelayLimit{Duration: relayCircuitDuration, Data: int64(norm.CircuitMB) << 20},
		ReservationTTL:  20 * time.Minute,
		MaxReservations: 128, MaxCircuits: 4, BufferSize: 2048,
		MaxReservationsPerPeer: 1, MaxReservationsPerIP: 8, MaxReservationsPerASN: 32,
	}
}

// All relay entry points use the same finite resources and admission wrapper,
// including dedicated relays. A nil caller ACL retains the low-level API's open
// membership semantics, NOT unlimited resource semantics.
func nodeRelayOptions(acl relayv2.ACLFilter, cfg RelayLimitsConfig, guard *RelayGuard) []relayv2.Option {
	return []relayv2.Option{
		relayv2.WithResources(relayResources(cfg)),
		relayv2.WithACL(newRelayAdmissionWithGuard(acl, guard)),
	}
}

// Resource limits must not expand with the host machine's RAM/FD count. Keep
// protocol/service defaults at the fixed minimal libp2p scale and impose hard
// host/peer connection and stream ceilings, also before relay ACL processing.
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
