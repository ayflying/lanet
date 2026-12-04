package p2pkit

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	relayclient "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	ma "github.com/multiformats/go-multiaddr"
)

type testRelayACL struct{ reserve, connect bool }

type floodTestACL struct{ checks int }

func (a *floodTestACL) AllowReserve(p peer.ID, _ ma.Multiaddr) bool {
	a.checks++
	return p == "legitimate"
}
func (a *floodTestACL) AllowConnect(src peer.ID, _ ma.Multiaddr, _ peer.ID) bool {
	a.checks++
	return src == "legitimate"
}

func TestRelayUnauthenticatedFloodDoesNotSpendAuthorizedBudget(t *testing.T) {
	now := time.Now()
	acl := &floodTestACL{}
	a := newRelayAdmission(acl)
	a.now = func() time.Time { return now }
	addr := ma.StringCast("/ip4/127.0.0.1/tcp/1")
	for i := 0; i < 5000; i++ {
		if a.AllowConnect(peer.ID(fmt.Sprint(i)), addr, "victim") || a.AllowReserve(peer.ID(fmt.Sprint(i)), addr) {
			t.Fatal("unauthorized request accepted")
		}
	}
	if acl.checks != 1024 || len(a.requests) != 1024 {
		t.Fatalf("unbounded callback work: checks=%d requests=%d", acl.checks, len(a.requests))
	}
	if len(a.global.connect)+len(a.global.reserve)+len(a.global.leases)+len(a.peers)+len(a.ips) != 0 {
		t.Fatal("unauthorized flood consumed authorized quota/state")
	}
	// A short global gate can saturate under a live flood, but it must recover
	// in one second rather than poison legitimate hour-long traffic quotas.
	now = now.Add(time.Second)
	if !a.AllowConnect("legitimate", addr, "target") || !a.AllowReserve("legitimate", addr) {
		t.Fatal("legitimate peer blocked after unauthenticated gate expired")
	}
	if len(a.global.connect) != 1 || len(a.global.leases) != 1 || len(a.global.reserve) != 1 {
		t.Fatal("authorized accounting incorrect")
	}
}

func (a *testRelayACL) AllowReserve(peer.ID, ma.Multiaddr) bool          { return a.reserve }
func (a *testRelayACL) AllowConnect(peer.ID, ma.Multiaddr, peer.ID) bool { return a.connect }

func TestRelayAdmissionRenewalAndSeparateQuotas(t *testing.T) {
	now := time.Now()
	acl := &testRelayACL{reserve: true, connect: true}
	a := newRelayAdmission(acl)
	a.now = func() time.Time { return now }
	addr := ma.StringCast("/ip4/127.0.0.1/tcp/1")
	if !a.AllowReserve("p", addr) {
		t.Fatal("initial reserve")
	}
	acl.reserve = false
	if a.AllowReserve("p", addr) {
		t.Fatal("renewal cached expired authorization")
	}
	if !a.AllowConnect("p", addr, "q") {
		t.Fatal("reserve attempts affected CONNECT quota")
	}
	acl.connect = false
	if a.AllowConnect("p", addr, "q") {
		t.Fatal("CONNECT ignored caller ACL")
	}
}

func TestRelayAdmissionConcurrentPeerAndIPLimits(t *testing.T) {
	a := newRelayAdmission(nil)
	addr := ma.StringCast("/ip4/127.0.0.1/tcp/1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < groupRelayMaxIPLeases*2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if a.AllowConnect(peer.ID(fmt.Sprint(i)), addr, peer.ID(fmt.Sprint(i+1000))) {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if allowed != groupRelayMaxIPLeases {
		t.Fatalf("same-IP allowed %d, want %d", allowed, groupRelayMaxIPLeases)
	}
}

// 并发租约（占位）必须按「中继侧最长电路时长 + 握手余量」保守保留：
// 建链后立刻断连也不退还，所以反复重连与提前放弃都不能刷新额度，
// 额度只有等租约窗口过去才回收。
//
// 注意时间推进单位：relayCircuitLease 派生自 relayCircuitDuration（0.6.13 起为 60 分钟），
// 因此这里不能用「多批 × 租约」去逼近一小时窗口 —— 租约本身就可能长于一小时，
// 那样每次推进都会把连接窗口一起推出去。此处直接以租约窗口为唯一尺度断言。
func TestRelayAdmissionTrafficQuotaSurvivesReconnect(t *testing.T) {
	now := time.Now()
	a := newRelayAdmission(nil)
	a.now = func() time.Time { return now }
	addr := ma.StringCast("/ip4/127.0.0.1/tcp/1")
	for i := 0; i < groupRelayMaxPeerLeases; i++ {
		if !a.AllowConnect("p", addr, "q") {
			t.Fatalf("connect %d refused", i)
		}
	}
	// 立刻重连不得刷新并发额度：租约仍在占位。
	if a.AllowConnect("p", addr, "q") {
		t.Fatal("reconnect reset concurrent lease budget")
	}
	// 提前断连同样不退还：不推进时间就一直被拒。
	if a.AllowConnect("p", addr, "q") {
		t.Fatal("aborted circuit refunded its lease")
	}
	// 租约窗口过去后额度必须回收。
	now = now.Add(relayCircuitLease + time.Second)
	if !a.AllowConnect("p", addr, "q") {
		t.Fatal("expired lease not reclaimed")
	}
}

// ID 轮换不能绕过全机小时连接预算。这里直接驱动 admitConnect（连接窗口），
// 绕开 AllowConnect 的租约占位检查：租约上限（单 Peer 64）比小时连接配额
// （256）更早触发，若走 AllowConnect 就只会测到租约、测不到小时配额。
// 每次都用全新的来源/目标/来源 IP，并且每次只推进 1 秒：512 次共 512 秒仍在同一小时内，
// 且任意滚动一分钟内的连接数远低于 groupRelayMaxGlobalConnectMin，从而只考察全局小时配额。
func TestRelayAdmissionGlobalRotationBudget(t *testing.T) {
	now := time.Now()
	a := newRelayAdmission(nil)
	a.now = func() time.Time { return now }
	for i := 0; i < groupRelayMaxGlobalConnectHour; i++ {
		addr := ma.StringCast(fmt.Sprintf("/ip4/192.0.%d.%d/tcp/1", i/250, i%250+1))
		src, dst := peer.ID(fmt.Sprint(i)), peer.ID(fmt.Sprint(i+1000))
		if !a.admitConnect(src, addr, dst, RelayTierGroup) {
			t.Fatalf("connect %d", i)
		}
		now = now.Add(time.Second)
	}
	if a.admitConnect("new-src", ma.StringCast("/ip4/198.51.100.1/tcp/1"), "new-dst", RelayTierGroup) {
		t.Fatal("ID rotation bypassed global hourly quota")
	}
}

func TestRelayAdmissionStateBoundedAndIPv6Rotation(t *testing.T) {
	now := time.Now()
	a := newRelayAdmission(nil)
	a.now = func() time.Time { return now }
	for i := 0; i < relayAdmissionMaxPeers; i++ {
		a.peers[peer.ID(fmt.Sprint(i))] = &relayAdmissionState{connect: []time.Time{now}}
	}
	if a.AllowReserve("extra", ma.StringCast("/ip4/127.0.0.1/tcp/1")) {
		t.Fatal("peer state table overflow")
	}
	if len(a.peers) != relayAdmissionMaxPeers {
		t.Fatal("live quota state evicted")
	}
	a = newRelayAdmission(nil)
	for i := 0; i < relayAdmissionMaxIPs; i++ {
		ip := relayIPKey(ma.StringCast(fmt.Sprintf("/ip4/192.0.%d.%d/tcp/1", i/256, i%256)))
		a.ips[ip] = &relayAdmissionState{connect: []time.Time{now}}
	}
	if a.AllowReserve("extra", ma.StringCast("/ip4/198.51.100.1/tcp/1")) {
		t.Fatal("IP state table overflow")
	}
	if relayIPKey(ma.StringCast("/ip6/2001:db8::1/tcp/1")) != relayIPKey(ma.StringCast("/ip6/2001:db8::ffff/tcp/1")) {
		t.Fatal("IPv6 interface rotation bypass")
	}
}

func TestRelayACLAllHostEntryPoints(t *testing.T) {
	for _, mode := range []string{"normal", "always", "dedicated", "combined"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			acl := &testRelayACL{reserve: true}
			spec := HostSpec{ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"}, RelayACL: acl}
			switch mode {
			case "normal":
				spec.RelayService = true
			case "always":
				spec.RelayServiceAlways = true
			case "dedicated":
				spec.RelayServiceDedicated = true
			case "combined":
				spec.RelayService = true
				spec.RelayServiceAlways = true
			}
			h, err := NewHost(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if mode == "normal" {
				emitter, err := h.EventBus().Emitter(new(event.EvtLocalReachabilityChanged))
				if err != nil {
					t.Fatal(err)
				}
				defer emitter.Close()
				if err := emitter.Emit(event.EvtLocalReachabilityChanged{Reachability: network.ReachabilityPublic}); err != nil {
					t.Fatal(err)
				}
			}
			client, err := NewHost(ctx, HostSpec{ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"}})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			// First succeed to prove that refusal below is the ACL, not an
			// asynchronously absent hop handler or unrelated resource failure.
			ready := time.NewTicker(10 * time.Millisecond)
			defer ready.Stop()
			for {
				found := false
				for _, p := range h.Mux().Protocols() {
					if p == "/libp2p/circuit/relay/0.2.0/hop" {
						found = true
					}
				}
				if found {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("hop service not started")
				case <-ready.C:
				}
			}
			if _, err = relayclient.Reserve(ctx, client, AddrInfo(h)); err != nil {
				t.Fatal(err)
			}
			acl.reserve = false
			if _, err = relayclient.Reserve(ctx, client, AddrInfo(h)); err == nil {
				t.Fatal("denied ACL accepted reservation")
			}
		})
	}
}
