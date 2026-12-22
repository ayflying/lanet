package lanet

import "github.com/ayflying/pvn/pkg/p2pkit"

// collectLocalIPs 枚举本机可用于外部连接的网卡 IP（含掩码位数，如 192.168.50.100/24）。
// 直接复用 p2pkit.CollectConnectableLocalIPs，与控制台本机详情、连接码分享和
// Identify 对外通告保持同一过滤口径：排除 Docker/容器网桥、宿主机内部虚拟交换机、
// 第三方隧道网卡、回环、链路本地及 Lanet 自身虚拟网段。
// 结果随 info 协议交换给同群成员，供对方在控制台「详情」里识别设备真实网段。
func collectLocalIPs() []string {
	items := p2pkit.CollectConnectableLocalIPs()
	ips := make([]string, 0, len(items))
	for _, item := range items {
		ips = append(ips, item.IP)
	}
	return ips
}
