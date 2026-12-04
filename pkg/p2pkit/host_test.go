package p2pkit

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

func TestFilterUnderlayAddrsRemovesLanetOverlay(t *testing.T) {
	input := []ma.Multiaddr{
		ma.StringCast("/ip4/10.7.9.215/tcp/4001"),
		ma.StringCast("/ip4/192.168.50.117/tcp/4001"),
		ma.StringCast("/ip6/::1/tcp/4001"),
		ma.StringCast("/ip4/10.8.9.215/udp/4001/quic-v1"),
	}
	got := FilterUnderlayAddrs(input)
	// ::1 同样被剔除：回环地址只有对端自己可达，播报它只会让对端白拨一条
	//（见 isDialableUnderlay）。
	want := []string{
		"/ip4/192.168.50.117/tcp/4001",
		"/ip4/10.8.9.215/udp/4001/quic-v1",
	}
	if len(got) != len(want) {
		t.Fatalf("filtered addresses = %v, want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("filtered address %d = %s, want %s", i, got[i], want[i])
		}
	}
}

func TestLanetOverlayGaterBlocksOverlayDial(t *testing.T) {
	gater := lanetOverlayGater{}
	tests := []struct {
		addr  string
		allow bool
	}{
		{addr: "/ip4/10.7.0.1/tcp/4001", allow: false},
		{addr: "/ip4/10.7.255.254/udp/4001/quic-v1", allow: false},
		{addr: "/ip4/10.8.0.1/tcp/4001", allow: true},
		{addr: "/ip4/192.168.50.117/tcp/4001", allow: true},
		{addr: "/ip6/::1/tcp/4001", allow: true},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			got := gater.InterceptAddrDial(peer.ID("peer"), ma.StringCast(tt.addr))
			if got != tt.allow {
				t.Fatalf("InterceptAddrDial(%s) = %v, want %v", tt.addr, got, tt.allow)
			}
		})
	}
}

func TestListenProtoHelpersAndFallback(t *testing.T) {
	mixed := []string{
		"/ip4/0.0.0.0/tcp/4001",
		"/ip6/::/tcp/4001",
		"/ip4/0.0.0.0/udp/4001/quic-v1",
		"/ip6/::/udp/4001/quic-v1",
	}
	if !HasIPv4Listen(mixed) || !HasIPv6Listen(mixed) {
		t.Fatalf("应同时检测到 IPv4 与 IPv6 监听项")
	}
	v6Only := StripIPv4Listen(mixed)
	if HasIPv4Listen(v6Only) || !HasIPv6Listen(v6Only) || len(v6Only) != 2 {
		t.Fatalf("StripIPv4Listen 结果异常: %v", v6Only)
	}
	v4Only := StripIPv6Listen(mixed)
	if !HasIPv4Listen(v4Only) || HasIPv6Listen(v4Only) || len(v4Only) != 2 {
		t.Fatalf("StripIPv6Listen 结果异常: %v", v4Only)
	}

	// 若本机支持 IPv6，构造一个「IPv4 绑定必然失败、IPv6 正常」的混合监听列表，
	// 确认 NewHostWithListenFallback 能对称降级到纯 IPv6 成功启动。
	if !IPv6ListenAvailable() {
		return
	}
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法占用 IPv4 测试端口: %v", err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	// 注意：libp2p TCP 开启 reuseport 时同进程可能复用到同一端口，因此用非法不可绑定的
	// IPv4 地址（198.51.100.1）确保 IPv4 绑定必然失败，从而确定性触发 IPv6 回退分支。
	_ = port
	h, err := NewHostWithListenFallback(context.Background(), HostSpec{
		ListenAddrs: []string{
			fmt.Sprintf("/ip4/198.51.100.1/tcp/%d", port),
			"/ip6/::1/tcp/0",
		},
	}, nil)
	if err != nil {
		t.Fatalf("IPv4 监听失败时应回退到仅 IPv6 成功启动: %v", err)
	}
	defer h.Close()
	if len(h.Network().ListenAddresses()) == 0 {
		t.Fatal("回退到纯 IPv6 后应至少有一条有效监听地址")
	}
	for _, a := range h.Network().ListenAddresses() {
		if _, v4Err := a.ValueForProtocol(ma.P_IP4); v4Err == nil {
			t.Fatalf("回退到纯 IPv6 后不应残留 IPv4 监听地址: %s", a)
		}
	}
}
