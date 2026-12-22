// 本机可连接网卡 IP 采集：统一服务于控制台「本机设备详情」和 info 协议
// 成员信息交换，只保留外部实际可连接的网卡地址。
//
// 为什么独立封装：原先 sdk/go/lanet 的 deviceinfo.go 与 console.go 各自手写
// net.Interfaces() 遍历，只过滤了回环和链路本地地址，导致多容器宿主机（如
// docker-server、fnos）上报四五十条 Docker/K3s 网桥 IP，既刷屏详情页，
// 也会把无法外连的宿主机内部拓扑广播给同群成员。
// 这里统一复用 reachability.go 与 container.go 的网卡判定规则，一处维护全局生效。
package p2pkit

import (
	"fmt"
	"net"
	"net/netip"
)

// LocalIPInfo 单个可连接网卡 IP 的展示信息（JSON 字段与控制台 /api/local-info 保持兼容）。
type LocalIPInfo struct {
	Iface string `json:"iface"`         // 网卡名
	IP    string `json:"ip"`            // IP 地址（含掩码位数，如 192.168.50.173/24）
	Type  string `json:"type"`          // v4 / v6
	MAC   string `json:"mac,omitempty"` // 网卡 MAC 地址
}

// ifaceSnapshot 供纯函数过滤逻辑使用的网卡快照，避免单测依赖宿主机真实网卡。
type ifaceSnapshot struct {
	name  string
	flags net.Flags
	mac   net.HardwareAddr
	addrs []net.Addr
}

// CollectConnectableLocalIPs 枚举本机可用于外部连接的网卡 IP。
//
// 剔除所有无法对外直连的网卡与地址：
//   - 未启用（DOWN）网卡、回环网卡；
//   - 宿主内部虚拟交换机与容器网桥（docker0/br-*/veth*/cni*/flannel*/WSL/Hyper-V 及 Linux 内核网桥）；
//   - 第三方 VPN / 隧道网卡（ZeroTier/Tailscale/WireGuard/无 MAC 隧道等，除非显式开启 LANET_SHARE_TUNNEL_ADDRS=1）；
//   - 回环、未指定、链路本地（169.254/16、fe80::/10）、组播，以及 Lanet 自身虚拟网段（10.7/16、fd00:6c61:6e65::/48）；
//   - 运行在容器内（InContainer）时的私网地址（容器内网 eth0 无法从宿主机外部直连；公网地址仍保留）。
//
// 若本机确实没有外部可连接地址（例如纯桥接容器且无公网 IP），返回空切片而非回退暴露容器内网 IP。
func CollectConnectableLocalIPs() []LocalIPInfo {
	ifaces, err := net.Interfaces()
	if err != nil {
		return []LocalIPInfo{}
	}
	snaps := make([]ifaceSnapshot, 0, len(ifaces))
	for _, ifc := range ifaces {
		addrs, aerr := ifc.Addrs()
		if aerr != nil {
			continue
		}
		snaps = append(snaps, ifaceSnapshot{
			name:  ifc.Name,
			flags: ifc.Flags,
			mac:   ifc.HardwareAddr,
			addrs: addrs,
		})
	}
	return collectConnectableLocalIPs(snaps, InContainer(), tunnelSharingEnabled(), isHostVirtualIface)
}

func collectConnectableLocalIPs(
	ifaces []ifaceSnapshot,
	inContainer bool,
	shareTunnel bool,
	hostVirtual func(string) bool,
) []LocalIPInfo {
	out := []LocalIPInfo{}
	seen := make(map[string]bool)
	for _, ifc := range ifaces {
		if ifc.flags&net.FlagUp == 0 || ifc.flags&net.FlagLoopback != 0 {
			continue
		}
		if hostVirtual != nil && hostVirtual(ifc.name) {
			continue
		}
		if !shareTunnel && isTunnelIface(ifc.name, ifc.mac) {
			continue
		}
		macStr := ifc.mac.String()
		for _, a := range ifc.addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
				continue
			}
			// 排除 Lanet 自身虚拟网卡地址：详情页上方已单独展示虚拟 IPv4/IPv6，
			// 且它不是外部可直连的底层承载地址。
			if isLanetOverlayIP(ip) {
				continue
			}
			// 容器默认 bridge 等网络下，容器内私网 IP 对外部不可达；仅保留公网可路由地址。
			if inContainer && ip.IsPrivate() {
				continue
			}
			mask, _ := ipn.Mask.Size()
			cidr := fmt.Sprintf("%s/%d", ip.String(), mask)
			key := ifc.name + "|" + cidr
			if seen[key] {
				continue
			}
			seen[key] = true
			ipType := "v6"
			if ip.Is4() {
				ipType = "v4"
			}
			out = append(out, LocalIPInfo{
				Iface: ifc.name,
				IP:    cidr,
				Type:  ipType,
				MAC:   macStr,
			})
		}
	}
	return out
}
