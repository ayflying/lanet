package p2pkit

import (
	"net"
	"net/netip"
	"testing"

	ma "github.com/multiformats/go-multiaddr"
)

// TestCgroupSaysContainer 覆盖各容器运行时的 cgroup 形态，以及裸机形态不被误判。
func TestCgroupSaysContainer(t *testing.T) {
	yes := []struct{ name, content string }{
		// cgroup v2（现代 docker）
		{"docker-v2", "0::/system.slice/docker-3f2a9c1b4e5d.scope\n"},
		// cgroup v1
		{"docker-v1", "12:pids:/docker/3f2a9c1b4e5d\n11:memory:/docker/3f2a9c1b4e5d\n"},
		{"kubepods", "11:memory:/kubepods/besteffort/pod1234/abc\n"},
		{"containerd", "0::/system.slice/containerd.service\n"},
		{"lxc", "10:cpu:/lxc/ubuntu-01\n"},
		{"podman", "0::/machine.slice/libpod-abc123.scope\n"},
		{"uppercase", "0::/SYSTEM.SLICE/DOCKER-ABC.SCOPE\n"},
	}
	for _, c := range yes {
		if !cgroupSaysContainer(c.content) {
			t.Errorf("cgroupSaysContainer(%s) 应为 true，内容=%q", c.name, c.content)
		}
	}

	no := []struct{ name, content string }{
		{"bare-systemd", "0::/init.scope\n"},
		{"bare-user", "1:name=systemd:/user.slice/user-1000.slice/session-1.scope\n"},
		{"empty", ""},
		// 关键防误伤：真机 cgroup 里可能出现 docker 字样仅因挂载了 docker.sock
		// 之类无关路径，这里断言的是「只有明确运行时路径才算」——
		// 命令名单独出现不算，故 /usr/bin/dockerd 这种不进判据。
		{"not-hint", "0::/system.slice/sshd.service\n"},
	}
	for _, c := range no {
		if cgroupSaysContainer(c.content) {
			t.Errorf("cgroupSaysContainer(%s) 应为 false，内容=%q", c.name, c.content)
		}
	}
}

// TestParseAdvertiseSpec 自声明地址解析：ip:port 展开两路、multiaddr 原样、非法项跳过。
func TestParseAdvertiseSpec(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		if got := parseAdvertiseSpec(""); len(got) != 0 {
			t.Errorf("空配置应得 0 条，实际 %d：%v", len(got), got)
		}
		if got := parseAdvertiseSpec("  ,  , "); len(got) != 0 {
			t.Errorf("全空白应得 0 条，实际 %d：%v", len(got), got)
		}
	})

	t.Run("ip4-hostport", func(t *testing.T) {
		got := parseAdvertiseSpec("1.2.3.4:4001")
		want := []string{"/ip4/1.2.3.4/tcp/4001", "/ip4/1.2.3.4/udp/4001/quic-v1"}
		assertAddrStrings(t, got, want)
	})

	t.Run("ip6-hostport-bracket", func(t *testing.T) {
		got := parseAdvertiseSpec("[2408:824e::1]:4001")
		want := []string{"/ip6/2408:824e::1/tcp/4001", "/ip6/2408:824e::1/udp/4001/quic-v1"}
		assertAddrStrings(t, got, want)
	})

	t.Run("multiaddr-passthrough", func(t *testing.T) {
		got := parseAdvertiseSpec("/ip4/9.9.9.9/tcp/4001")
		assertAddrStrings(t, got, []string{"/ip4/9.9.9.9/tcp/4001"})
	})

	t.Run("invalid-skipped", func(t *testing.T) {
		// 一条写错不该让整个节点起不来：合法的照收，非法的静默跳过。
		got := parseAdvertiseSpec("nonsense, 1.2.3.4, /ip4/x/tcp/1, 5.6.7.8:4001")
		assertAddrStrings(t, got, []string{"/ip4/5.6.7.8/tcp/4001", "/ip4/5.6.7.8/udp/4001/quic-v1"})
	})

	t.Run("capped", func(t *testing.T) {
		// maxAdvertise 是硬上限：误配一长串不该把种子名额挤空。
		spec := "1.1.1.1:4001,1.1.1.2:4001,1.1.1.3:4001,1.1.1.4:4001,1.1.1.5:4001,1.1.1.6:4001,1.1.1.7:4001,1.1.1.8:4001"
		got := parseAdvertiseSpec(spec)
		if len(got) != maxAdvertise {
			t.Errorf("应被截到 %d 条，实际 %d", maxAdvertise, len(got))
		}
	})
}

// TestHostPortAddrs v4-mapped 归一到 v4，避免出现 /ip6/::ffff:1.2.3.4 这种怪地址。
func TestHostPortAddrs(t *testing.T) {
	cases := []struct{ in, wantProto, wantIP string }{
		{"1.2.3.4", "ip4", "1.2.3.4"},
		{"::ffff:1.2.3.4", "ip4", "1.2.3.4"},
		{"2408:824e::1", "ip6", "2408:824e::1"},
	}
	for _, c := range cases {
		ip := mustAddr(t, c.in)
		got := hostPortAddrs(ip, "4001")
		if len(got) != 2 {
			t.Fatalf("%s 应派生 2 条地址，实际 %d：%v", c.in, len(got), got)
		}
		want := "/" + c.wantProto + "/" + c.wantIP + "/tcp/4001"
		if got[0].String() != want {
			t.Errorf("%s → 首条应为 %s，实际 %s", c.in, want, got[0].String())
		}
	}
}

// TestDropContainerInternalAddrs 本机在容器里时，容器内网地址必须被**剔除**
// （而不是仅降级——降级过的地址名额有余量时照样扩散）。
//
// 这是 VPS stack 61 的真机症状：容器把自己的 docker 内网地址 192.168.64.2
// 当成对外地址发布，同群节点反复拨它空耗超时。
func TestDropContainerInternalAddrs(t *testing.T) {
	dockerInternal := map[string]bool{
		"192.168.64.2": true,
		"172.17.0.2":   true,
	}
	addrs := []ma.Multiaddr{
		ma.StringCast("/ip4/192.168.64.2/tcp/4001"),
		ma.StringCast("/ip4/192.168.64.2/udp/4001/quic-v1"),
		ma.StringCast("/ip4/172.17.0.2/tcp/4001"),
		ma.StringCast("/ip6/2408:824e::99/tcp/4001"), // 容器上的公网 IPv6：真可路由，保留
		ma.StringCast("/ip4/1.2.3.4/tcp/4001"),       // 公网 IPv4：保留
	}
	got := DropAddrSet(addrs, dockerInternal)
	want := []string{"/ip6/2408:824e::99/tcp/4001", "/ip4/1.2.3.4/tcp/4001"}
	assertAddrStrings(t, got, want)

	// 空集合（裸机）不动任何东西。
	if out := DropAddrSet(addrs, nil); len(out) != len(addrs) {
		t.Errorf("空剔除集合不应改动列表：%d → %d", len(addrs), len(out))
	}
}

// TestShareableAddrsInContainer 端到端串一遍：剔除容器内网地址 + 自声明地址置顶。
func TestShareableAddrsInContainer(t *testing.T) {
	addrs := []ma.Multiaddr{
		ma.StringCast("/ip4/192.168.64.2/tcp/4001"),
		ma.StringCast("/ip6/2408:824e::99/tcp/4001"),
	}
	adv := []ma.Multiaddr{ma.StringCast("/ip4/43.136.124.167/tcp/4001")}
	// 容器内被剔除的集合（等价于 collectContainerInternalAddrs 在 VPS 容器上的产出）。
	dockerInternal := map[string]bool{"192.168.64.2": true}

	// 裸机：docker 内网地址仍会按 RFC1918 被分享出去（历史行为）。
	bare := shareableAddrsWith(addrs, nil, nil)
	if len(bare) != 2 {
		t.Fatalf("裸机应保留 2 条，实际 %d：%v", len(bare), bare)
	}

	// 容器：docker 内网地址被剔除，只剩公网 IPv6。
	inC := shareableAddrsWith(addrs, dockerInternal, nil)
	assertAddrStrings(t, inC, []string{"/ip6/2408:824e::99/tcp/4001"})

	// 容器 + 自声明：显式声明的对外地址顶到最前。
	withAdv := shareableAddrsWith(addrs, dockerInternal, adv)
	assertAddrStrings(t, withAdv, []string{"/ip4/43.136.124.167/tcp/4001", "/ip6/2408:824e::99/tcp/4001"})
}

// TestMergeAddrsFirst 去重且保序，first 段整体优先。
func TestMergeAddrsFirst(t *testing.T) {
	first := []ma.Multiaddr{ma.StringCast("/ip4/1.1.1.1/tcp/4001")}
	base := []ma.Multiaddr{
		ma.StringCast("/ip4/1.1.1.1/tcp/4001"), // 与 first 重复
		ma.StringCast("/ip4/2.2.2.2/tcp/4001"),
	}
	got := MergeAddrsFirst(first, base)
	assertAddrStrings(t, got, []string{"/ip4/1.1.1.1/tcp/4001", "/ip4/2.2.2.2/tcp/4001"})

	if out := MergeAddrsFirst(nil, base); len(out) != len(base) {
		t.Errorf("first 为空时应原样返回 base")
	}
}

// TestParseAdvertiseSpecMatchesValidateCount 回归验证：ValidateAdvertiseSpec 与 parseAdvertiseSpec
// 共享同一套展开后 maxAdvertise=8 硬上限：4 条 IP:port（展开 8 条）通过且无截断，
// 5 条 IP:port（展开 10 条）在校验阶段即被拦下，不会出现「校验通过但运行期静默丢弃第 5 项」。
func TestParseAdvertiseSpecMatchesValidateCount(t *testing.T) {
	okSpec := "203.0.113.1:4001,203.0.113.2:4001,203.0.113.3:4001,203.0.113.4:4001"
	if err := ValidateAdvertiseSpec(okSpec); err != nil {
		t.Fatalf("4 条合法 IP:port（展开 8 条）应通过校验: %v", err)
	}
	if got := parseAdvertiseSpec(okSpec); len(got) != maxAdvertise {
		t.Fatalf("4 条 IP:port 应全部展开为 %d 条，实际 %d", maxAdvertise, len(got))
	}
	overSpec := okSpec + ",203.0.113.5:4001"
	if err := ValidateAdvertiseSpec(overSpec); err == nil {
		t.Fatal("5 条 IP:port（展开 10 条 > maxAdvertise=8）应在校验期拒绝")
	}
}

// --- 测试助手 ---

func assertAddrStrings(t *testing.T, got []ma.Multiaddr, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("条数不符：want %d %v，got %d %v", len(want), want, len(got), got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("第 %d 条：want %s，got %s", i, want[i], got[i].String())
		}
	}
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("解析 %q 失败：%v", s, err)
	}
	return a
}

// mustMultiaddr 解析 multiaddr，失败直接终止测试。
func mustMultiaddr(t *testing.T, s string) ma.Multiaddr {
	t.Helper()
	a, err := ma.NewMultiaddr(s)
	if err != nil {
		t.Fatalf("解析 multiaddr %q 失败：%v", s, err)
	}
	return a
}

// TestAnnounceAddrsReplace 对外通告地址工厂的替换语义：自定义地址生效时
// identify/DHT 只通告自定义地址；未设置时走 CleanUnderlayAddrs 治理管道。
// 入向清洗复用 CleanUnderlayAddrs 本体，绝不能被本机的自定义地址污染——
// 这是替换逻辑独立成 announceAddrs 的原因，用例把两侧行为都钉住。
func TestAnnounceAddrsReplace(t *testing.T) {
	listen := []ma.Multiaddr{mustMultiaddr(t, "/ip4/192.168.1.10/tcp/4001")}

	if got := announceAddrs(listen); len(got) != 1 || got[0].String() != "/ip4/192.168.1.10/tcp/4001" {
		t.Fatalf("未设置自定义时应走治理管道，实际 %v", got)
	}

	withAdvertiseOverride(t, "1.2.3.4:4001")
	got := announceAddrs(listen)
	if len(got) != 2 || got[0].String() != "/ip4/1.2.3.4/tcp/4001" {
		t.Fatalf("自定义生效时对外通告应只含自定义地址，实际 %v", got)
	}

	// 入向清洗不受影响：对端地址 192.168.1.10 在自定义生效时依然原样放行。
	if got := CleanUnderlayAddrs(listen); len(got) != 1 || got[0].String() != "/ip4/192.168.1.10/tcp/4001" {
		t.Fatalf("CleanUnderlayAddrs 不应被本机自定义地址影响，实际 %v", got)
	}
}

// withAdvertiseOverride 设置运行期自声明地址并在测试结束后清除（全局状态，
// 测试里必须恢复，否则污染同包其他用例）。
func withAdvertiseOverride(t *testing.T, spec string) {
	t.Helper()
	SetAdvertiseSpec(spec)
	t.Cleanup(func() { SetAdvertiseSpec("") })
}

// TestSetAdvertiseSpecOverrideEnv 运行期设置优先于 env，且空串 = 清除设置。
func TestSetAdvertiseSpecOverrideEnv(t *testing.T) {
	t.Setenv(envAdvertise, "9.9.9.9:9")
	t.Cleanup(func() { SetAdvertiseSpec("") })

	// 未设置 override：env 生效。
	got := AdvertiseAddrs()
	if len(got) == 0 || got[0].String() != "/ip4/9.9.9.9/tcp/9" {
		t.Fatalf("env 未设置 override 时应生效，实际 %v", got)
	}

	// 设置 override：覆盖 env。
	withAdvertiseOverride(t, "1.2.3.4:4001")
	got = AdvertiseAddrs()
	if len(got) != 2 || got[0].String() != "/ip4/1.2.3.4/tcp/4001" {
		t.Fatalf("override 应优先于 env，实际 %v", got)
	}

	// 清除 override：回退 env。
	SetAdvertiseSpec("")
	got = AdvertiseAddrs()
	if len(got) == 0 || got[0].String() != "/ip4/9.9.9.9/tcp/9" {
		t.Fatalf("清除 override 后应回退 env，实际 %v", got)
	}
}

// TestShareableAddrsReplaceCustom 自定义对外地址的替换语义：
// 设置后 ShareableAddrs 只返回自定义地址，自动枚举地址一条不剩；
// 清除后恢复原有治理管道。AutoShareableAddrs 始终返回自动枚举结果
// （供「系统默认地址」展示，不受替换影响）。
func TestShareableAddrsReplaceCustom(t *testing.T) {
	auto := []ma.Multiaddr{mustMultiaddr(t, "/ip4/192.168.1.10/tcp/4001")}

	if got := ShareableAddrs(auto); len(got) != 1 {
		t.Fatalf("未设置自定义时应走原管道，实际 %v", got)
	}

	withAdvertiseOverride(t, "1.2.3.4:4001")

	got := ShareableAddrs(auto)
	if len(got) != 2 || got[0].String() != "/ip4/1.2.3.4/tcp/4001" {
		t.Fatalf("自定义生效时应只返回自定义地址（TCP+QUIC），实际 %v", got)
	}
	for _, a := range got {
		if a.String() == "/ip4/192.168.1.10/tcp/4001" {
			t.Fatalf("自动枚举地址 %s 不应再出现在分享结果里", a)
		}
	}

	// AutoShareableAddrs 不受替换影响：供「恢复默认」展示系统枚举结果。
	if got := AutoShareableAddrs(auto); len(got) != 1 || got[0].String() != "/ip4/192.168.1.10/tcp/4001" {
		t.Fatalf("AutoShareableAddrs 应始终返回自动枚举结果，实际 %v", got)
	}
}

// TestValidateAdvertiseSpec 校验侧：合法全收、非法逐项报错、空与超限拒绝。
func TestValidateAdvertiseSpec(t *testing.T) {
	cases := []struct {
		name    string
		spec    string
		wantErr bool
	}{
		{"合法-ip4", "1.2.3.4:4001", false},
		{"合法-多项", "1.2.3.4:4001,[2408::1]:4001,/ip4/9.9.9.9/tcp/1", false},
		{"空", "", true},
		{"全空白", " , ", true},
		{"非法-hostport", "1.2.3.4", true},
		{"非法-ip", "abc.1.2.3:4001", true},
		{"非法-端口", "1.2.3.4:70000", true},
		{"非法-multiaddr", "/ip4/x/tcp/1", true},
		{"超限", "1.1.1.1:1,1.1.1.2:1,1.1.1.3:1,1.1.1.4:1,1.1.1.5:1,1.1.1.6:1,1.1.1.7:1,1.1.1.8:1,1.1.1.9:1", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateAdvertiseSpec(c.spec)
			if (err != nil) != c.wantErr {
				t.Errorf("ValidateAdvertiseSpec(%q) err=%v，wantErr=%v", c.spec, err, c.wantErr)
			}
		})
	}
}

// TestHasHostNetworkDistinguishesHostAndBridgeContainer 验证通过物理网卡与宿主机网桥探测
// 自动区分 Docker network_mode: host 容器（含 PVE LXC 宿主机）与隔离 bridge 容器：
//   - bridge 容器里只有 lo 和 veth 虚拟网卡 eth0（无 device 目录也无网桥）→ 返回 false；
//   - 物理机/云主机 host 模式容器可见启用物理网卡 → 返回 true；
//   - LXC 宿主机上的 host 模式容器虽 eth0 无 device，但可见宿主机 docker0/br-* 网桥 → 返回 true；
//   - 仅存在未启用物理网卡且无网桥 → 返回 false。
func TestHasHostNetworkDistinguishesHostAndBridgeContainer(t *testing.T) {
	noProbe := func(string) bool { return false }
	bridgeIfaces := []net.Interface{
		{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Name: "eth0", Flags: net.FlagUp},
	}
	if hasHostNetworkIn(bridgeIfaces, noProbe, noProbe) {
		t.Fatal("桥接容器只有 veth 虚拟网卡，不应判定为宿主机网络")
	}

	hostPhysIfaces := []net.Interface{
		{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Name: "enp3s0", Flags: net.FlagUp},
	}
	physOnly := func(name string) bool { return name == "enp3s0" }
	if !hasHostNetworkIn(hostPhysIfaces, physOnly, noProbe) {
		t.Fatal("host 模式容器可见启用物理网卡 enp3s0，应判定为宿主机网络")
	}

	// PVE LXC 宿主机（如 docker-server / sonow-common）上跑 Docker host 模式：
	// eth0 是 LXC veth（无 /device），但可见宿主机上的 docker0 / br-* 网桥。
	lxcHostIfaces := []net.Interface{
		{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Name: "eth0", Flags: net.FlagUp},
		{Name: "br-0f132b873b37", Flags: net.FlagUp},
	}
	brOnly := func(name string) bool { return name == "br-0f132b873b37" }
	if !hasHostNetworkIn(lxcHostIfaces, noProbe, brOnly) {
		t.Fatal("LXC 宿主机 host 模式容器可见宿主机容器网桥，应判定为宿主机网络")
	}

	downOnly := []net.Interface{
		{Name: "enp3s0", Flags: 0},
	}
	if hasHostNetworkIn(downOnly, physOnly, noProbe) {
		t.Fatal("未启用物理网卡且无网桥时不应触发 host 网络判定")
	}
}
