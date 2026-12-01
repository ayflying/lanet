package p2pkit

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	relayclient "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	ma "github.com/multiformats/go-multiaddr"
)

type stubTierACL struct {
	reserveFn func(peer.ID) RelayTier
	connectFn func(peer.ID, peer.ID) RelayTier
}

func (a *stubTierACL) RelayReserveTier(p peer.ID, _ ma.Multiaddr) RelayTier {
	if a.reserveFn != nil {
		return a.reserveFn(p)
	}
	return RelayTierDeny
}
func (a *stubTierACL) RelayConnectTier(src peer.ID, _ ma.Multiaddr, dst peer.ID) RelayTier {
	if a.connectFn != nil {
		return a.connectFn(src, dst)
	}
	return RelayTierDeny
}
func (a *stubTierACL) AllowReserve(p peer.ID, addr ma.Multiaddr) bool {
	return a.RelayReserveTier(p, addr) != RelayTierDeny
}
func (a *stubTierACL) AllowConnect(src peer.ID, addr ma.Multiaddr, dst peer.ID) bool {
	return a.RelayConnectTier(src, addr, dst) != RelayTierDeny
}

// TestRelayAdmissionDualPoolIsolation 验证全域协助小池打满后，绝不影响本群主池。
func TestRelayAdmissionDualPoolIsolation(t *testing.T) {
	now := time.Now()
	acl := &stubTierACL{
		reserveFn: func(p peer.ID) RelayTier {
			if p == "group-peer" {
				return RelayTierGroup
			}
			return RelayTierGlobalAssist
		},
		connectFn: func(src, dst peer.ID) RelayTier {
			if src == "group-src" && dst == "group-dst" {
				return RelayTierGroup
			}
			return RelayTierGlobalAssist
		},
	}
	a := newRelayAdmissionWithGuard(acl, NewRelayGuard(DefaultRelayLimitsConfig()))
	a.now = func() time.Time { return now }

	// 把全域协助小池每小时 16 条电路额度全部打满（4 批 × 4 条）。
	for batch := 0; batch < 4; batch++ {
		for i := 0; i < 4; i++ {
			id := batch*10 + i
			addr := ma.StringCast(fmt.Sprintf("/ip4/198.51.100.%d/tcp/1", id+1))
			if !a.AllowConnect(peer.ID(fmt.Sprintf("ext-s-%d", id)), addr, peer.ID(fmt.Sprintf("ext-d-%d", id))) {
				t.Fatalf("全域小池第 %d 条合法打洞请求被误拒", id)
			}
		}
		now = now.Add(2 * time.Minute)
	}
	// 第 17 条全域请求必须被拒。
	if a.AllowConnect("ext-extra-s", ma.StringCast("/ip4/203.0.113.99/tcp/1"), "ext-extra-d") {
		t.Fatal("全域协助小池超出每小时 16 条硬上限仍被放行")
	}

	// 同时本群主池必须 100% 畅通，丝毫不受全域拥塞影响。
	groupAddr := ma.StringCast("/ip4/10.0.0.1/tcp/1")
	if !a.AllowReserve("group-peer", groupAddr) {
		t.Fatal("全域池饱和影响了本群预约")
	}
	if !a.AllowConnect("group-src", groupAddr, "group-dst") {
		t.Fatal("全域池饱和影响了本群中继连接")
	}
}

// TestRelayGuardDisableAndHourlyQuota 验证禁用开关、小时流量红线与热更新生效。
func TestRelayGuardDisableAndHourlyQuota(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	guard := NewRelayGuard(RelayLimitsConfig{
		MaxConns:     128,
		RateMBPerSec: 2,
		HourlyMB:     64,
		CircuitMB:    16,
	})
	guard.now = func() time.Time { return now }
	a := newRelayAdmissionWithGuard(nil, guard)
	a.now = func() time.Time { return now }
	addr := ma.StringCast("/ip4/192.0.2.1/tcp/1")

	if !a.AllowReserve("p1", addr) {
		t.Fatal("默认开启状态应允许预约")
	}

	// 热更新为禁用中继（相当于 relay_rate_mb=0）：立刻拒绝预约与连接。
	guard.UpdateLimits(RelayLimitsConfig{DisableRelay: true, HourlyMB: 64, CircuitMB: 16})
	if a.AllowReserve("p2", addr) || a.AllowConnect("p1", addr, "p2") {
		t.Fatal("禁用中继后仍放行预约或连接")
	}

	// 重新开启，并把 64 MiB 小时流量打穿。
	guard.UpdateLimits(RelayLimitsConfig{RateMBPerSec: 2, HourlyMB: 64, CircuitMB: 16})
	if !guard.recordBytes(64<<20, now) && guard.CanAcceptRelay(now) {
		t.Fatal("达到 64 MiB 小时红线后仍允许新建中继")
	}
	if a.AllowConnect("p1", addr, "p2") {
		t.Fatal("小时总流量耗尽后未拒绝新电路")
	}

	// 推进 61 分钟滑出旧窗口后自动恢复。
	now = now.Add(61 * time.Minute)
	if !guard.CanAcceptRelay(now) || !a.AllowConnect("p1", addr, "p2") {
		t.Fatal("旧窗口滑出后未恢复中继配额")
	}
}

// TestRelayGuardGlobalAssistHardByteAndDurationCap 真实启动 libp2p 节点验证全域协助电路：
// 轻量打洞消息可通过，但企图持续传输超过 1 MiB 会被服务端强制掐断。
func TestRelayGuardGlobalAssistHardByteAndDurationCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var guard *RelayGuard
	acl := &stubTierACL{
		reserveFn: func(peer.ID) RelayTier { return RelayTierGlobalAssist },
		connectFn: func(peer.ID, peer.ID) RelayTier { return RelayTierGlobalAssist },
	}
	hop, err := NewHost(ctx, HostSpec{
		ListenAddrs:        []string{"/ip4/127.0.0.1/tcp/0"},
		RelayServiceAlways: true,
		RelayACL:           acl,
		RelayLimits:        RelayLimitsConfig{RateMBPerSec: 20, HourlyMB: 512, CircuitMB: 32},
		OnRelayGuard:       func(g *RelayGuard) { guard = g },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hop.Close() })
	if guard == nil {
		t.Fatal("未回传 RelayGuard")
	}

	newPeer := func() host.Host {
		h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.EnableRelay())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	target, source := newPeer(), newPeer()
	if _, err := relayclient.Reserve(ctx, target, peer.AddrInfo{ID: hop.ID(), Addrs: hop.Addrs()}); err != nil {
		t.Fatalf("全域协助预约失败: %v", err)
	}

	const testProto protocol.ID = "/lanet/test-global-assist/1"
	target.SetStreamHandler(testProto, func(st network.Stream) {
		defer st.Close()
		_, _ = io.Copy(st, st)
	})

	circuit := hop.Addrs()[0].Encapsulate(ma.StringCast("/p2p/" + hop.ID().String() + "/p2p-circuit"))
	if err := source.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: []ma.Multiaddr{circuit}}); err != nil {
		t.Fatalf("经全域协助建连失败: %v", err)
	}
	st, err := source.NewStream(network.WithAllowLimitedConn(ctx, "global-assist"), target.ID(), testProto)
	if err != nil {
		t.Fatalf("经全域协助开流失败: %v", err)
	}
	defer st.Close()

	// ① 轻量握手载荷（模拟 DCUtR 打洞，4 KiB）必须顺利通行。
	small := bytes.Repeat([]byte("hp"), 2048)
	buf := make([]byte, len(small))
	if _, err := st.Write(small); err != nil {
		t.Fatalf("轻量打洞消息写入失败: %v", err)
	}
	if _, err := io.ReadFull(st, buf); err != nil || !bytes.Equal(small, buf) {
		t.Fatalf("轻量打洞消息回显异常: err=%v", err)
	}

	// ② 企图通过全域跳板持续传大文件（>1 MiB）必须在 1 MiB 内被强制截断。
	chunk := bytes.Repeat([]byte("X"), 64*1024)
	rBuf := make([]byte, len(chunk))
	cut := false
	for i := 0; i < 32; i++ {
		_ = st.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := st.Write(chunk); err != nil {
			cut = true
			break
		}
		if _, err := io.ReadFull(st, rBuf); err != nil {
			cut = true
			break
		}
	}
	if !cut {
		t.Fatal("全域协助流超过 1 MiB 硬封顶仍未被切断，存在被吸血风险")
	}
	snap := guard.Snapshot()
	if snap.HourlyUsedBytes == 0 {
		t.Fatal("中继守卫未统计真实转发字节数")
	}
}

// TestConnManagerProtectsFriendUnderPressure 验证连接数冲高触发裁剪时，带保护标签的好友连接不被踢掉。
func TestConnManagerProtectsFriendUnderPressure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 用极小总连接数（32 → low=16, high=24）触发真实 ConnManager 裁剪。
	center, err := NewHost(ctx, HostSpec{
		ListenAddrs:        []string{"/ip4/127.0.0.1/tcp/0"},
		RelayServiceAlways: true,
		RelayLimits:        RelayLimitsConfig{MaxConns: 32},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = center.Close() })

	newPeer := func() host.Host {
		h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}

	friend := newPeer()
	if err := center.Connect(ctx, AddrInfo(friend)); err != nil {
		t.Fatal(err)
	}
	center.ConnManager().Protect(friend.ID(), "lanet-member")

	// 再接入 22 个无保护陌生节点。
	for i := 0; i < 22; i++ {
		stranger := newPeer()
		if err := center.Connect(ctx, AddrInfo(stranger)); err != nil {
			t.Fatalf("连接陌生节点 %d 失败: %v", i, err)
		}
	}
	center.ConnManager().TrimOpenConns(ctx)

	if center.Network().Connectedness(friend.ID()) != network.Connected {
		t.Fatal("受保护的好友连接在连接数裁剪中被误踢")
	}
}
