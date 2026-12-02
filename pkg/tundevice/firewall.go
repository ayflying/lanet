// TUN 入向包的统一防火墙判定：解析 IP 头，按「源虚拟 IP + 传输层协议 + 目标端口」
// 过 pkg/firewall。与 PortFWD、OnStream 共用同一套规则与模式。
package tundevice

import (
	"encoding/binary"
	"log"
	"net"

	"github.com/ayflying/pvn/pkg/firewall"
)

// parsedFirewallPacket 为 CheckPacket 与拒绝日志共用的单一包头解析结果，
// 防止两处各自维护 IPv4/IPv6 与扩展头解析而发生口径漂移。
type parsedFirewallPacket struct {
	src                    string
	proto                  string
	port                   int
	ipv6FragmentNonInitial bool
	valid                  bool
}

func parseFirewallPacket(packet []byte) parsedFirewallPacket {
	res := parsedFirewallPacket{proto: "other"}
	if len(packet) == 0 {
		return res
	}

	var nextHeader byte
	var transportOffset int
	ipv6PayloadEnd := 0
	switch packet[0] >> 4 {
	case 4:
		if len(packet) < 20 {
			return res
		}
		ihl := int(packet[0]&0x0f) * 4
		if ihl < 20 || len(packet) < ihl {
			return res
		}
		res.src = net.IP(packet[12:16]).String()
		nextHeader = packet[9]
		transportOffset = ihl
	case 6:
		if len(packet) < 40 {
			return res
		}
		res.src = net.IP(packet[8:24]).String()
		payloadLen := int(binary.BigEndian.Uint16(packet[4:6]))
		if payloadLen == 0 && packet[6] == 0 {
			return res // 不支持 IPv6 jumbogram 扩展链
		}
		ipv6PayloadEnd = 40 + payloadLen
		if ipv6PayloadEnd > len(packet) {
			return res
		}
		nextHeader = packet[6]
		transportOffset = 40
		// 限制扩展头跳数（最多 8 跳）防止恶意构造的超长链。
		for count := 0; nextHeader == 0 || nextHeader == 43 || nextHeader == 44 || nextHeader == 60 || nextHeader == 51 || nextHeader == 135 || nextHeader == 139 || nextHeader == 140; count++ {
			if count >= 8 || ipv6PayloadEnd < transportOffset+2 {
				return res
			}
			headerLen := (int(packet[transportOffset+1]) + 1) * 8
			if nextHeader == 44 {
				headerLen = 8
				res.ipv6FragmentNonInitial = binary.BigEndian.Uint16(packet[transportOffset+2:transportOffset+4])&0xfff8 != 0
			} else if nextHeader == 51 {
				headerLen = (int(packet[transportOffset+1]) + 2) * 4
			}
			if ipv6PayloadEnd < transportOffset+headerLen {
				return res
			}
			nextHeader = packet[transportOffset]
			transportOffset += headerLen
		}
	default:
		return res
	}

	switch nextHeader {
	case 6:
		res.proto = firewall.ProtoTCP
	case 17:
		res.proto = firewall.ProtoUDP
	default:
		res.valid = true
		return res
	}
	if res.ipv6FragmentNonInitial {
		res.valid = true
		return res
	}
	if len(packet) < transportOffset+2 || (ipv6PayloadEnd != 0 && ipv6PayloadEnd < transportOffset+2) {
		return res
	}
	res.port = int(binary.BigEndian.Uint16(packet[transportOffset : transportOffset+2]))
	res.valid = true
	return res
}

// CheckPacket 解析 IPv4 或 IPv6 包并按防火墙判定是否放行（写回 TUN / 本机协议栈）。
// fw 为 nil 时放行（未启用防火墙）。非 TCP/UDP 包无端口可匹配：allow-all 放行，
// deny-all / allow-list 拒绝。
func CheckPacket(fw *firewall.Firewall, packet []byte) bool {
	if fw == nil {
		return true // 未启用防火墙：放行
	}
	p := parseFirewallPacket(packet)
	if !p.valid {
		return false
	}
	if p.ipv6FragmentNonInitial {
		return fw.Allow(p.src, "other", 0)
	}
	return fw.Allow(p.src, p.proto, p.port)
}

// firewallPacketLogFields 从 IPv4/IPv6 包安全提取防火墙拒绝日志字段。
// 畸形包返回空来源、协议 other 和端口 0，不进行越界读取。
func firewallPacketLogFields(packet []byte) (src, proto string, port int) {
	p := parseFirewallPacket(packet)
	return p.src, p.proto, p.port
}

// dropLog 限频打印拒绝日志（避免洪水刷屏）。
var dropLog = newDropLogger()

func newDropLogger() func(src, proto string, port int) {
	var (
		count int
		last  string
	)
	return func(src, proto string, port int) {
		count++
		key := src + proto
		if key != last || count%100 == 1 {
			log.Printf("[firewall] TUN 入向包被拒绝：来源=%s 协议=%s 端口=%d（累计 %d）", src, proto, port, count)
			last = key
		}
	}
}
