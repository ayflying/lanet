package p2pkit

import (
	"net"
	"strings"
	"testing"

	ma "github.com/multiformats/go-multiaddr"
)

func mustCIDR(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatalf("parse cidr %q: %v", cidr, err)
	}
	return &net.IPNet{IP: ip, Mask: ipNet.Mask}
}

// TestCollectConnectableLocalIPsFiltersNonConnectable 验证宿主机场景下仅保留
// 外部可连接的网卡地址，剔除 Docker/K3s 网桥、WSL、第三方 VPN/隧道、Lanet 虚拟网段、
// 回环、链路本地及未启用网卡。
func TestCollectConnectableLocalIPsFiltersNonConnectable(t *testing.T) {
	mac := net.HardwareAddr{0x04, 0x7c, 0x16, 0xc0, 0x4d, 0x65}
	ifaces := []ifaceSnapshot{
		{
			name:  "lo",
			flags: net.FlagUp | net.FlagLoopback,
			addrs: []net.Addr{mustCIDR(t, "127.0.0.1/8"), mustCIDR(t, "::1/128")},
		},
		{
			name:  "eth-down",
			flags: 0, // 未启用
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "192.168.50.99/24")},
		},
		{
			name:  "eth0",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{
				mustCIDR(t, "192.168.50.140/24"),
				mustCIDR(t, "240e:36f:15da:2681::607/128"),
				mustCIDR(t, "169.254.10.2/16"),
				mustCIDR(t, "fe80::1/64"),
			},
		},
		{
			name:  "docker0",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "172.17.0.1/16")},
		},
		{
			name:  "br-1a2b3c4d",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "10.200.1.1/24")},
		},
		{
			name:  "cni0",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "10.42.0.1/24")},
		},
		{
			name:  "flannel.1",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "10.42.0.0/32")},
		},
		{
			name:  "custom-bridge",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "10.200.47.1/24")},
		},
		{
			name:  "vEthernet (WSL (Hyper-V firewall))",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "172.25.64.1/20")},
		},
		{
			name:  "NodeBabyLink",
			flags: net.FlagUp,
			mac:   nil, // 空 MAC 隧道网卡
			addrs: []net.Addr{mustCIDR(t, "10.222.222.1/24")},
		},
		{
			name:  "ZeroTier One [abc]",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "10.70.38.92/24")},
		},
		{
			name:  "lanet",
			flags: net.FlagUp,
			mac:   mac, // 即使带 MAC，overlay 网段也必须剔除
			addrs: []net.Addr{
				mustCIDR(t, "10.7.207.102/32"),
				mustCIDR(t, "fd00:6c61:6e65:240f:4528:3084:6637:72dc/48"),
			},
		},
	}
	hostVirtual := func(name string) bool {
		if name == "custom-bridge" {
			return true // 模拟 Linux /sys/class/net/<name>/bridge 命中自建网桥
		}
		return containsAnyHint(strings.ToLower(name), hostVirtualIfaceHints)
	}

	got := collectConnectableLocalIPs(ifaces, false, false, hostVirtual)
	if len(got) != 2 {
		t.Fatalf("应仅保留 2 条可连接物理网卡地址，实际 %d 条: %+v", len(got), got)
	}
	if got[0].Iface != "eth0" || got[0].IP != "192.168.50.140/24" || got[0].Type != "v4" {
		t.Fatalf("第 1 条异常: %+v", got[0])
	}
	if got[1].Iface != "eth0" || got[1].IP != "240e:36f:15da:2681::607/128" || got[1].Type != "v6" {
		t.Fatalf("第 2 条异常: %+v", got[1])
	}

	// 开启隧道逃生口后，仅放行隧道网卡，仍剔除 Docker/K3s/WSL/网桥与 Lanet overlay。
	gotWithTunnel := collectConnectableLocalIPs(ifaces, false, true, hostVirtual)
	if len(gotWithTunnel) != 4 {
		t.Fatalf("开启隧道共享后应有 4 条（eth0×2 + NodeBabyLink + ZeroTier），实际 %d 条: %+v", len(gotWithTunnel), gotWithTunnel)
	}
}

// TestCollectConnectableLocalIPsInContainer 验证容器内不暴露 Docker 内部私网 IP，
// 仅保留容器上的公网可路由 IP；若全是容器内网 IP，返回空而非回退暴露。
func TestCollectConnectableLocalIPsInContainer(t *testing.T) {
	mac := net.HardwareAddr{0x02, 0x42, 0xac, 0x11, 0x00, 0x02}
	privateOnly := []ifaceSnapshot{
		{
			name:  "eth0",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{mustCIDR(t, "172.17.0.2/16"), mustCIDR(t, "192.168.64.2/24")},
		},
	}
	if got := collectConnectableLocalIPs(privateOnly, true, false, isHostVirtualIface); len(got) != 0 {
		t.Fatalf("纯桥接容器无公网 IP 时应返回空，不应暴露容器内网 IP: %+v", got)
	}

	withPublic := []ifaceSnapshot{
		{
			name:  "eth0",
			flags: net.FlagUp,
			mac:   mac,
			addrs: []net.Addr{
				mustCIDR(t, "172.17.0.2/16"),
				mustCIDR(t, "2408:824e:1592:7d80::577/64"),
				mustCIDR(t, "43.136.124.167/32"),
			},
		},
	}
	got := collectConnectableLocalIPs(withPublic, true, false, isHostVirtualIface)
	if len(got) != 2 {
		t.Fatalf("容器内有公网地址时应仅保留公网地址，实际: %+v", got)
	}
	if got[0].IP != "2408:824e:1592:7d80::577/64" || got[1].IP != "43.136.124.167/32" {
		t.Fatalf("容器公网地址结果异常: %+v", got)
	}
}

// TestAnnounceAddrsWithDropDropsDockerAndFallsBackSafely 验证底层 Identify/DHT 通告
// 工厂会直接剔除 Docker 网桥/宿主虚拟网卡地址，不再占用 12 条名额；
// 且当剔除后一条不剩（如纯回环单测）时安全保底，不让 Host 退化为零地址。
func TestAnnounceAddrsWithDropDropsDockerAndFallsBackSafely(t *testing.T) {
	addrs := []ma.Multiaddr{
		ma.StringCast("/ip4/192.168.50.140/tcp/4001"),
		ma.StringCast("/ip4/172.17.0.1/tcp/4001"),
		ma.StringCast("/ip4/10.200.1.1/tcp/4001"),
		ma.StringCast("/ip4/10.222.222.1/tcp/4001"),
	}
	drop := map[string]bool{
		"172.17.0.1":   true,
		"10.200.1.1":   true,
		"10.222.222.1": true,
	}
	got := announceAddrsWithDrop(addrs, drop)
	if len(got) != 1 || got[0].String() != "/ip4/192.168.50.140/tcp/4001" {
		t.Fatalf("应仅通告物理网卡地址，实际: %v", got)
	}

	// 全部命中 drop 时保底回退，保证 Host 不变空。
	onlyDropped := []ma.Multiaddr{ma.StringCast("/ip4/172.17.0.2/tcp/4001")}
	fallback := announceAddrsWithDrop(onlyDropped, map[string]bool{"172.17.0.2": true})
	if len(fallback) != 1 || fallback[0].String() != "/ip4/172.17.0.2/tcp/4001" {
		t.Fatalf("全被剔除时应保底回退，实际: %v", fallback)
	}
}

// TestCollectConnectableLocalIPsSmoke 真机枚举冒烟：验证当前宿主机真实结果不含
// Lanet 虚拟网段与已知宿主内部虚拟交换机 / 容器网桥。
func TestCollectConnectableLocalIPsSmoke(t *testing.T) {
	got := CollectConnectableLocalIPs()
	for _, item := range got {
		if strings.HasPrefix(item.IP, "10.7.") || strings.HasPrefix(item.IP, "fd00:6c61:6e65:") {
			t.Errorf("不应包含 Lanet 虚拟网段: %+v", item)
		}
		if isHostVirtualIface(item.Iface) {
			t.Errorf("不应包含宿主虚拟交换机/容器网桥: %+v", item)
		}
	}
	t.Logf("本机可连接网卡 IP (%d 条): %+v", len(got), got)
}
