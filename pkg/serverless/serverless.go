// Package serverless 提供无控制面的群组成员发现：
//
//   - DHT（kad-dht，ModeAutoServer）：跨网段发现。每个节点把
//     「本网络 rendezvous key」作为 provider 记录发布到 DHT 网络，
//     同网络成员通过 FindProviders 互相找到。
//     key 由网络密钥（NetworkKey）派生，不知道密钥就无法定位网络（弱隐私边界）。
//   - 双 DHT（私有优先 + 公共兜底）：私有网络（NetworkKey 非空）在同一张
//     Host 上同时运行两张 DHT——私有 DHT 用固定前缀 /lanet（协议 /lanet/kad/1.0.0），
//     只有 lanet 节点参与；公共 /ipfs DHT 是全公网共享网络，仅作兜底
//     （私有引导节点全不可达时仍能经公共网络找到成员）。
//     发现顺序私有优先；同群成员一经确认即注入私有 DHT 路由表（互为种子）。
//   - 私有 DHT 全网共享（0.5.48 起）：所有 lanet 节点不分网络密钥，共维护同一张
//     私有 DHT 路由表——任何在线节点都能替彼此路由，所以「跨群冷启动」不再押在
//     某单个种子上，整网活性由全网共同维持。网络密钥仍然只决定 provider key
//     （rendezvous 记录，见 providerKey）与控制面协议 ID（GroupProtoID）：异群节点
//     查不到你的记录、也协商不上私有协议。共享 DHT ≠ 共享网络，代价是异群节点
//     可见你的节点 ID 与地址、并替你承担少量路由应答流量。
//   - mDNS：局域网零配置发现（service tag 派生自网络密钥，同网络才互见）。
//   - 节点即服务端：每个节点默认运行 relay service 与 DHT server 模式，
//     公网可达的成员自然成为网络内的引导与中继节点。
//
// 发现到同网络成员后主动建连并交换信息（/lanet/info/1.0.0），
// 本地维护成员表；对外实现 tunnel.GroupNetMap（按虚拟 IP 解析）
// 与 tunnel.RelaySource（中继候选），SDK 的 Dial/OnStream 语义不变。
package serverless

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ayflying/pvn/pkg/netmapclient"
	"github.com/ayflying/pvn/pkg/p2pkit"
	lproto "github.com/ayflying/pvn/pkg/protocol"
	"github.com/ipfs/go-cid"
	kaddht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	ma "github.com/multiformats/go-multiaddr"
	madns "github.com/multiformats/go-multiaddr-dns"
	mh "github.com/multiformats/go-multihash"
	multistream "github.com/multiformats/go-multistream"
)

// 公共 DHT 引导节点（libp2p 官方公共引导列表，dnsaddr 自动解析出节点列表）。
// 国内网络可达性需实测；不可达时可通过 Config.Bootstrap 指定任意
// 已在网成员的 multiaddr（每台节点都是潜在种子）。
const DefaultBootstrap = "/dnsaddr/bootstrap.libp2p.io"

// PrivateDHTPrefix 私有 DHT 的协议前缀（固定值，全网共享）。
// 私有 DHT 的协议为 /lanet/kad/1.0.0（ProtocolPrefix 补全），与公共 /ipfs/kad/1.0.0
// 完全隔离——公共 DHT 是全公网共享网络（实测空载上行 ~4MB/分钟），
// /lanet 上只有 lanet 节点，规模小若干数量级。
//
// 历史：0.5.34~0.5.47 默认改用按群派生的 protocol.DHTPrefixFor，让每个网络一张
// 独立 DHT、跨群流量归零；代价是孤立小群的 DHT 路由表里只有自己那几台机器，
// 唯一种子一挂就无人可查，冷启动极不可靠。0.5.48 起改回本固定前缀，全网共维护
// 一张路由表（可用 Config.LegacyGroupDHT 临时切回按群派生做过渡）。
const PrivateDHTPrefix = "/lanet"

// 默认成员回收时限与下限。过小会误删 NAT 重连慢的成员。
const (
	DefaultMemberTTL = 10 * time.Minute
	MinMemberTTL     = 2 * time.Minute
)

// ProtocolInfo / ProtocolUnfriend 历史固定协议 ID。
// 0.5.34 起默认改为按群密钥派生（见 Discovery.protoInfo/protoUnfriend 与
// pkg/protocol.GroupProtoID），未知网络密钥者在 multistream 协商阶段即被拒。
// 保留这两个常量仅供 Config.LegacyProtocols 逃生开关回退老行为。
const (
	ProtocolInfo     = "/lanet/info/1.0.0"
	ProtocolUnfriend = "/lanet/unfriend/1.0.0"
)

// ErrNotApproved 对端拒绝本次握手：它不是不理你，而是明确告诉你
// 「本机尚未同意你的连接申请」。上层据此给出「等待对方同意」的提示，
// 而不是让用户面对一个看不懂的 EOF 错误。
//
// 注意：拒绝响应里不含名称、版本、主机名等任何身份信息，只有群指纹与
// 这个标记——未审批节点仍拿不到任何成员信息（完全隔离语义不变）。
var ErrNotApproved = errors.New("serverless: 对端尚未同意本次连接（需对方在控制台同意）")

// ErrUnfriended 对端已把它本机删除（删除好友墓碑生效中）：它明确告知
// 「你已被删除，请让它重新添加你」。上层据此把对端从本机地址簿移除，
// 完成双向删除的自愈闭环。
var ErrUnfriended = errors.New("serverless: 对方已将本机删除好友，需对方重新添加你")

// ErrGroupMismatch 对端与本节点不在同一网络（网络密钥或分发渠道不一致）。
//
// 判定依据：入向 info 握手在群指纹校验失败时按防泄漏设计静默关闭流
// （不向陌生网络回任何身份字节），本端表现为「TCP 已连通、协议已协商、
// 但响应读到 EOF」。这个特征几乎只对应跨群拒绝——对端若同群且已审批
// 会正常回 JSON，若未审批会明确回 not_approved 标记。
// 上层据此把裸 EOF 换成用户能看懂的提示（历史上这里直接把
// 「信息交换失败: EOF」抛给用户，无从判断原因）。
var ErrGroupMismatch = errors.New("serverless: 对端与本节点不在同一网络（网络密钥或分发渠道不一致）")

// DefaultPublicDHTTimeout 公共 DHT 临时引导的默认最长运行时长。
// 超时无论是否发现同群成员都自动退出（省流量；重启可重新引导）。
const DefaultPublicDHTTimeout = 10 * time.Minute

// infoHandshakeTimeout info 协议单次握手的真实截止时间。
// 入向 handleInfo / 出向 fetchInfo 都给流设置该截止时间：即使对端
// 不回包也不写响应，读取也不会永久阻塞。出向若携带更短的 ctx 截止，
// 取两者较小者（见 infoStreamDeadline）。
const infoHandshakeTimeout = 10 * time.Second

// maxInfoJSONSize info/unfriend 载荷的有界读取上限（64KiB）。
// 解码必须限制读取字节，避免超长单个 JSON 值占用流与内存。
// 入向额外读取一字节用于判定超限，并拒绝有效 JSON 后的尾随内容。
const maxInfoJSONSize = 64 * 1024

// infoStreamDeadline 计算 info 流应设置的截止时间：ctx 若带更短截止则
// 用之，否则用 infoHandshakeTimeout，保证任何路径都能在合理时间内收尾。
func infoStreamDeadline(ctx context.Context) time.Time {
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < infoHandshakeTimeout {
			return time.Now().Add(left)
		}
	}
	return time.Now().Add(infoHandshakeTimeout)
}

// Config 发现服务配置。
type Config struct {
	// NetworkKey 网络密钥：相同密钥的节点组成同一张 P2P 网络。
	// 留空 = 按节点身份自动派生「本机专属默认网络」（见 DeriveDefaultNetworkKey），
	// 即开箱即用但默认自成一张网；要与他人互通须显式设置相同密钥。
	// 填写任意非空字符串 = 指定网络，只有持相同密钥的节点能互相发现与连接。
	NetworkKey string
	// LegacyDefaultKey 标记「本节点使用历史公共网络密钥（lanet/public）」。
	// 仅用于老网络迁移兼容：历史版本留空即等于此固定值，为避免老节点
	// 升级后突然脱离原网络，配置解析层识别到「显式配置了旧默认值」或
	// 「由旧配置迁移而来」时置为 true，此时留空按 PublicNetworkKey 处理。
	LegacyDefaultKey bool
	// Channel 分发渠道：参与群组密钥派生，用于把不同分发途径的程序隔离在
	// 不同网络（即使 NetworkKey 相同也不互通）。官方程序用 ChannelOfficial，
	// SDK 构建默认 ChannelSDK。留空 = ChannelOfficial（历史派生）。
	Channel string
	// Name 本节点名称（随 info 协议交换给同网络成员）。
	Name string
	// Bootstrap DHT 引导节点 multiaddr 列表。
	// 私有网络（NetworkKey 非空）下作为「私有 DHT 种子」：填任意已在网
	// 成员的 multiaddr 即可加速入网；填 DefaultBootstrap 会被识别为公共
	// 引导（不作为私有种子）。公共网络下即公共 DHT 引导列表。
	Bootstrap []string
	// EnablePublicFallback 启用公共 DHT 兜底（默认关闭）。默认关闭的
	// 原因：公共 DHT 是全公网共享网络，作为 server 节点要持续应答全网
	// 随机查询（实测空载上行 ~4MB/分钟），且国内连 bootstrap.libp2p.io
	// 不稳定，反复重试也会产生无效流量。开启后公共 DHT 作为「临时引导」：
	// 找到第一个「自己人」即自动退出（见 maybeRetirePublicDHT），最长
	// 运行 PublicDHTTimeout（默认 10 分钟）——超时即使没连上也自动退出。
	// 关闭时跨网冷启动需把已在网成员 multiaddr 配置为引导种子。
	EnablePublicFallback bool
	// PublicDHTTimeout 公共 DHT 临时引导的最长运行时长（默认 10 分钟，
	// 0 = 用默认）。超时无论是否发现同群成员都自动退出公共 DHT，避免
	// 开关忘关导致公共 DHT 长期挂载消耗流量。
	PublicDHTTimeout time.Duration
	// EnableMDNS 启用局域网 mDNS 自动发现。
	EnableMDNS bool
	// Interval 广播/发现周期，默认 30s。
	Interval time.Duration
	// MemberTTL 成员不活跃回收时限：超过该时长无任何真实通讯
	// （连通确认 / 信息交换 / 入向握手）的成员将从成员表移除，
	// 其虚拟 IP 派生占用随之释放。默认 10 分钟。
	// 注意：仅发现到（DHT 陈旧 provider 记录）不会续命——必须真正通讯过。
	// 最小值 2 分钟（过小会误删 NAT 重连慢的成员）；0 = 用默认。
	MemberTTL time.Duration
	// Version 本节点程序版本（info 协议交换给同网络成员，
	// 供 P2P 自更新统计全网版本分布）。空 = 不上报。
	Version string
	// Platform 本节点运行平台（GOOS/GOARCH，如 windows/amd64）。
	Platform string
	// OSHostname 本节点操作系统主机名（info 协议交换，供成员识别设备）。空 = 不上报。
	OSHostname string
	// LocalIPs 本节点非回环网卡 IP 列表（info 协议交换，供成员识别设备网段）。空 = 不上报。
	LocalIPs []string
	// LegacyProtocols 逃生开关（0.5.34 引入私有协议后）：置 true 退回历史
	// 固定协议 ID（/lanet/info、/lanet/unfriend）与全局固定私有 DHT 前缀
	// （/lanet/kad），使本网节点能与「未升级的老版本对端」重新互通。
	// 代价是重新暴露于跨群噪音。默认 false = 启用按群派生的私有协议。
	LegacyProtocols bool
	// Quiet 为 true 时不打日志。
	Quiet bool

	// ---- 连接审批（加好友式）与流量控制回调 ----
	// 均为可选：nil 时退化为「无审批」的历史行为（任何同群节点都直接互连），
	// 保证不传回调的既有调用方（测试、SDK 简单用法）行为不变。

	// IsTrusted 查询某个对端节点是否已被审批信任。
	// 返回 false 表示该节点是陌生节点：不接受其 info 握手、不写入成员表、
	// 不与其建立任何 overlay 关系（完全隔离），仅通过 OnPending 上报待审批。
	// nil = 不启用审批，全部放行。
	IsTrusted func(peerID string) bool
	// AutoAccept 陌生节点申请连接时的自动审批钩子（无人值守中央服务器用）。
	// 返回 true 表示本端已自动信任该节点，本次握手按已信任处理。
	// 仅当 IsTrusted 返回 false 时才会被调用；nil = 不自动审批。
	AutoAccept func(peerID string, addrs []string, name string) bool
	// AutoReaccept 仅显式重新申请可调用，允许自动审批时清除删除记录。
	AutoReaccept func(peerID string, addrs []string, name string) bool
	// OnPending 陌生节点申请连接（未信任且未自动放行）时上报，
	// 由上层持久化到待审批列表并在控制台展示。可能被并发调用。
	OnPending func(peerID string, addrs []string, name string)
	// IsUnfriended 查询本机是否主动删除过该节点（删除好友墓碑）。
	// 墓碑存在时回「unfriended」拒绝标记（首次，一次性告知）或按未审批
	// 申请处理（告知已送达后）——删除不是拉黑，恢复仍由用户显式批准。
	// nil = 无墓碑概念（按普通未审批处理）。
	IsUnfriended func(peerID string) bool
	// IsUnfriendedNotified 查询「已被删除」的告知是否已送达过该节点。
	// 每次删除只告知一次：未告知 → 首次握手回 unfriended 并标记已送达；
	// 已告知 → 对方重新申请按普通未审批申请处理（进待审批，可恢复）。
	// nil = 视为未告知（保守：墓碑节点保持完全拒绝，历史行为）。
	IsUnfriendedNotified func(peerID string) bool
	// MarkUnfriendedNotified 标记「已被删除」的告知已送达（首次握手回
	// unfriended 后调用；上层也可在删除推送确认送达时提前置位）。
	MarkUnfriendedNotified func(peerID string)
	// OnUnfriendReceived 删除好友关系被确认时回调，两种触发路径：
	//   1) 收到对端在线时的 unfriend 协议推送（对端主动删除了本机）；
	//   2) 本机出向握手收到 rejection=unfriended（对端早已删除本机、此前离线）。
	// 上层据此把对端从本机地址簿/成员表移除，完成双向删除。可能被并发调用。
	OnUnfriendReceived func(peerID string)

	// ---- 种子表（免好友共享的中继 / 发现入口）----

	// SeedCandidates 返回「已验证可达」的种子节点，用于中继候选与发现加速。
	//
	// 由上层从种子表（pkg/peersdb 的 group_seeds / global_seeds）读取：
	// 种子不要求同群、不要求加过好友——这正是「群里有公网设备，就不用一个个
	// 加好友」的落点。实现方必须只返回**通过验证门**（至少拨通过一次）的记录，
	// 否则会把 NAT 后的节点与死地址也当成入口，反而制造拨号空耗。
	//
	// 纯本地内存/数据库读，不得发起网络请求：autorelay 每次要候选都会调用它。
	// nil = 不用种子（退回只按成员表挑候选）。
	SeedCandidates func(ctx context.Context, number int) []peer.AddrInfo

	// GlobalSeedsLimit 全域种子表容量上限（0 = 用 DefaultGlobalSeedLimit）。
	GlobalSeedsLimit int

	// ---- 种子交换（免好友共享「已验证公网入口」）----
	// 详见 seedex.go 文件头：两条隔离通道 + 硬性流量天花板。

	// GroupSeedsEnabled 群内种子交换开关。开启后：注册按群密钥派生的种子协议、
	// 周期与同群成员交换「已验证的公网入口」。默认关，由上层显式打开。
	GroupSeedsEnabled bool
	// GlobalSeedsEnabled 全域种子交换开关。开启后：额外注册固定 ID 的全域种子
	// 协议，从而与**其他网络密钥**的节点互见并交换种子。这是显式的隐私让渡
	// （异群可见你的节点 ID 与地址），默认关。
	GlobalSeedsEnabled bool
	// SeedSource 返回本机愿意分享的种子。**必须只返回通过验证门（至少拨通过
	// 一次）的记录**：未验证的地址分享出去只会让别人空耗拨号。纯本地读。
	SeedSource func(scope string, max int) []SeedRecord
	// SeedMerge 合并对端送来的记录。实现方必须把这些记录按**未验证**
	// （ok_count=0）入库——「对端能拨通」不等于「本机能拨通」，自报不可采信。
	SeedMerge func(scope string, from string, records []SeedRecord)
	// SeedPeers 返回该范围下额外的交换对象（全域范围通常来自私有 DHT 路由表）。
	// 这是「跨网络密钥打通」的入口。纯本地读。nil = 只用成员表。
	SeedPeers func(scope string, max int) []string
}

// Member 成员表中的一项。
type Member struct {
	PeerID         string    `json:"peer_id"`
	Name           string    `json:"name"`
	VirtualIP      string    `json:"virtual_ip"`
	VirtualIPv6    string    `json:"virtual_ipv6,omitempty"`
	Addrs          []string  `json:"addrs"`
	Source         string    `json:"source"`     // dht / dht-private / mdns
	FirstSeen      time.Time `json:"first_seen"` // 首次发现时间（不代表成功上线）
	LastSeen       time.Time `json:"last_seen"`  // 最近一次已审批同群 info 握手；零值表示从未成功通信
	LastDiscovered time.Time `json:"-"`          // 初次发现的 TTL 宽限；陈旧发现记录不续命
	// Hostname 本成员的虚拟主机名（含 .lanet 后缀，如 yunloli.lanet）。
	// 由当前成员表确定性推导，重名自动追加后缀。
	Hostname string `json:"hostname,omitempty"`
	// Version 成员程序版本（info 协议交换；旧节点为空）。
	Version string `json:"version,omitempty"`
	// Platform 成员运行平台 GOOS/GOARCH。
	Platform string `json:"platform,omitempty"`
	// OSHostname 成员的操作系统主机名（info 协议交换；旧节点为空）。
	// 与 Name（节点配置名）互相独立，用于识别「这是哪台机器」。
	OSHostname string `json:"os_hostname,omitempty"`
	// LocalIPs 成员本机所有非回环网卡 IP（含掩码位数，如 192.168.50.100/24）。
	// info 协议交换，用于在控制台上识别设备归属网段；旧节点为空。
	LocalIPs []string `json:"local_ips,omitempty"`
}

// freshness 用真实通信决定已验证成员的 TTL；从未通信的占位使用初次发现
// 的宽限，不能由重复 DHT/PEX 记录无限续命。FirstSeen 兼容旧的成员构造。
func (m Member) freshness() time.Time {
	if !m.LastSeen.IsZero() {
		return m.LastSeen
	}
	if !m.LastDiscovered.IsZero() {
		return m.LastDiscovered
	}
	return m.FirstSeen
}

// Discovered 新成员被发现（尚未连通也会触发；连通并确认同群后 Name 有效）。
type Discovered func(Member)

// Discovery 无服务器成员发现服务。
type Discovery struct {
	host             host.Host
	cfg              Config
	groupKey         []byte
	selfIP           string
	selfIPv6         string
	serviceCtx       context.Context
	serviceCancel    context.CancelFunc
	scheduler        *discoveryScheduler
	running          atomic.Bool
	protocolMu       sync.Mutex
	protocolsStarted bool

	// dhtPrivate/dhtPublic 用 atomic.Pointer 承载：它们会在 Close / 运行时开关
	// （EnablePublicDHTRuntime / retirePublicDHT）与周期性广播（Run 循环里的
	// advertiseAndDiscover）之间被并发读写，必须用原子访问避免数据竞争。
	dhtPrivate atomic.Pointer[kaddht.IpfsDHT] // 私有 DHT（前缀按群派生；仅私有网络非 nil）
	dhtPublic  atomic.Pointer[kaddht.IpfsDHT] // 公共 DHT（/ipfs 前缀；兜底与公共网络）

	// closeOnce 保证 Close 并发/重复调用只执行一次资源回收，避免双重关闭
	// DHT（kad.Close 非幂等）或与 retirePublicDHT 竞争关闭同一实例。
	closeOnce sync.Once
	// closed 在 closeOnce 内于 d.mu 下置真，运行时开关据此拒操作。
	closed bool

	mdnsSvc mdns.Service

	// protoInfo / protoUnfriend 控制面协议 ID（0.5.34 起按群密钥派生）。
	// LegacyProtocols 开启时退回历史固定常量 ProtocolInfo / ProtocolUnfriend。
	// 派生 ID 让异群节点 multistream 协商即失败：无效握手、待审批污染、
	// 探测流量在传输层就被挡掉（详见 pkg/protocol 包注释）。
	protoInfo         libprotocol.ID
	protoUnfriend     libprotocol.ID
	protoControl      libprotocol.ID
	control           controlState
	relayReservations relayReservationState
	// protoInfoAlt / protoUnfriendAlt 历史固定协议 ID（派生模式下非空）：
	// 同群新老版本混跑过渡用——出向建流时作为候选兜底（对端只认固定 ID
	// 时仍能握手成功），入向也注册同一 handler（跨群伪造不了载荷里的群
	// 指纹，异群请求在 handleInfo 第一步即被静默丢弃，不会记入待审批）。
	protoInfoAlt     libprotocol.ID
	protoUnfriendAlt libprotocol.ID

	memberTTL time.Duration // 成员不活跃回收时限（Config.MemberTTL 归一化后）

	mu             sync.RWMutex
	members        map[string]*Member // peerID -> member
	expiredMembers memberQuarantine   // 回收成员须真实握手后才能重新发布
	// vaddrs 同群虚拟 IPv4 占用表（PeerID ↔ 虚拟 IP），保证本群内地址唯一。
	// 与 members 同受 mu 保护，且**每次成员表写入/删除后都必须调用
	// claimVirtualIPsLocked** 做全量同步（见 vaddr_conflict.go 锁纪律）。
	vaddrs *virtualIPTable

	// unfriendedAt 复活防护表：近期收到删除好友通知（unfriend / Forget）
	// 的节点 -> 通知处理时间。与 members 同受 mu 保护，读写必须在同一
	// 临界区内完成「删成员 + 记防护」，否则两者之间的窗口恰好被在途
	// 握手命中时，刚删除的成员会被写回（复活）。作用域见 unfriendGuardTTL。
	unfriendedAt map[string]time.Time

	publicRetired      bool      // 公共 DHT 已退出（私有 DHT 就绪后省流量）
	publicRetireReason string    // 退出原因（连上同群成员 / 超时），控制台展示用
	publicStartedAt    time.Time // 公共 DHT 开启时刻（剩余时长展示用）

	trigger chan struct{} // 立即触发一轮发现（用户手动添加节点后不等周期）

	advFailMu sync.Mutex // DHT 广播失败日志降噪计数（独立锁）

	// pexLast/pexMu 成员地址同步（PEX）的入向消化节流：对端 → 上次消化时刻。
	pexMu        sync.Mutex
	pexLast      map[string]time.Time
	advFailCount int    // 连续同一失败模式的次数
	advFailLast  string // 上一次失败错误文案（变化即视为新失败模式，重新计数）

	// cbMu 保护 onDiscovered 切片：OnDiscovered 追加与 emit 迭代并发时需安全，
	// 否则一个 goroutine 在迭代、另一个在 append 会触发 data race。
	cbMu         sync.RWMutex
	onDiscovered []Discovered

	// relayOnce 保证常驻中继预约循环只启动一次（Run 可能被多次调用）。
	relayOnce sync.Once

	// protoSeedsGroup 群内种子交换协议 ID（按群密钥派生，异群协商不上）。
	protoSeedsGroup libprotocol.ID
	// seedGate 种子交换限流（出入向共用：同对端冷却 + 全局并发上限）。
	seedGate    *seedRateLimiter
	controlGate controlRateLimiter
	// seedOnce 保证种子交换循环只启动一次。
	seedOnce sync.Once

	// 种子交换的**运行期**配置。
	//
	// 为什么不直接用 cfg：开关值存在地址簿的设置表里（用户可改），构造
	// Discovery 时上层还不一定读完；而且 cfg 是值字段、被多处无锁读取，
	// 构造后再写它会引入数据竞争。故这里单列一组受 seedMu 保护的字段，
	// 由 EnableSeedExchange 在运行期设置（Config 里的同名项只作初值）。
	seedMu       sync.RWMutex
	seedGroupOn  bool
	seedGlobalOn bool
	seedLimit    int
	seedSourceFn func(scope string, max int) []SeedRecord
	seedMergeFn  func(scope, from string, records []SeedRecord)
	seedPeersFn  func(scope string, max int) []string
	seedCandFn   func(ctx context.Context, number int) []peer.AddrInfo
	seedHandlers bool // handler 是否已注册（避免重复注册/重复日志）
}

// New 创建并启动发现服务：连引导节点、初始化 DHT、启动 mDNS。
func New(ctx context.Context, h host.Host, cfg Config) (*Discovery, error) {
	if cfg.NetworkKey == "" {
		// 密钥留空 = 按节点身份派生「本机专属默认网络」：
		//   - 每台机器开箱即用，但默认自成一张网，不会与所有零配置节点同网
		//     （避免超大网络带来的发现流量与成员表膨胀）；
		//   - 要与他人互通，必须显式设置相同的 NetworkKey（或互发连接种子）。
		// 迁移说明：历史版本留空派生的是固定值 PublicNetworkKey（lanet/public）。
		// 为不打断老网络，若本节点显式配置了旧的公共网络密钥（见 cfg 解析层
		// 的 LegacyDefaultKey 标记），此处保持旧值不变。
		if cfg.LegacyDefaultKey {
			cfg.NetworkKey = PublicNetworkKey
		} else {
			cfg.NetworkKey = DeriveDefaultNetworkKey(h.ID().String())
		}
	}
	// 关闭公共兜底时，公共引导地址不参与任何连接——连 Start 阶段的
	// 引导 Connect 也不去碰 bootstrap.libp2p.io（国内解析/连接常超时，
	// 白白产生重试流量）。
	if !cfg.EnablePublicFallback {
		kept := make([]string, 0, len(cfg.Bootstrap))
		for _, b := range cfg.Bootstrap {
			if b != DefaultBootstrap {
				kept = append(kept, b)
			}
		}
		cfg.Bootstrap = kept
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 30 * time.Second
	}
	if cfg.PublicDHTTimeout <= 0 {
		cfg.PublicDHTTimeout = DefaultPublicDHTTimeout
	}
	switch {
	case cfg.MemberTTL <= 0:
		cfg.MemberTTL = DefaultMemberTTL
	case cfg.MemberTTL < MinMemberTTL:
		cfg.MemberTTL = MinMemberTTL
	}
	d := &Discovery{
		host:         h,
		cfg:          cfg,
		groupKey:     GroupKey(cfg.Channel, cfg.NetworkKey), // 空密钥按公共网络处理
		memberTTL:    cfg.MemberTTL,
		pexLast:      make(map[string]time.Time),
		members:      make(map[string]*Member),
		vaddrs:       newVirtualIPTable(), // 占用表随构造一次性初始化，早于 selfIP
		unfriendedAt: make(map[string]time.Time),
		trigger:      make(chan struct{}, 1),
	}
	d.serviceCtx, d.serviceCancel = context.WithCancel(ctx)
	cooldown := 120 * time.Second
	if d.memberTTL/3 < cooldown {
		cooldown = d.memberTTL / 3
	}
	d.scheduler = newDiscoveryScheduler(d.serviceCtx, cooldown, d.connectAndIdentifyContext)
	ready := false
	defer func() {
		if !ready {
			_ = d.Close()
		}
	}()
	// 种子交换的运行期字段在此统一初始化（Config 同名项只作初值）。
	d.initSeedRuntime(cfg)
	// 控制面协议 ID：默认按群密钥派生（异群 multistream 协商即失败，
	// 从传输层过滤跨群噪音）；LegacyProtocols 逃生开关退回历史固定 ID。
	// 派生模式下保留固定 ID 作为混版本过渡兼容（对端 ≤0.5.33 只认历史固定 ID）：
	// 出向先试派生 ID、协商不上再试固定 ID；入向亦注册固定 ID handler 承接老→新握手，
	// 安全性由载荷首步群指纹校验在审批门之前兜底（异群静默丢弃，零待审批污染）。
	if cfg.LegacyProtocols {
		d.protoInfo = ProtocolInfo
		d.protoUnfriend = ProtocolUnfriend
	} else {
		d.protoInfo = lproto.GroupProtoID(lproto.BaseInfo, d.groupKey)
		d.protoUnfriend = lproto.GroupProtoID(lproto.BaseUnfriend, d.groupKey)
		d.protoInfoAlt = ProtocolInfo
		d.protoUnfriendAlt = ProtocolUnfriend
		// 群内种子交换同样按群密钥派生：异群在 multistream 阶段即失败，
		// 与「群内种子表 / 全域种子表物理隔离」在协议层一一对应。
		d.protoSeedsGroup = lproto.GroupProtoID(lproto.BaseSeeds, d.groupKey)
	}
	d.protoControl = lproto.GroupProtoID("control", d.groupKey)
	d.selfIP = DeriveVirtualIP(d.groupKey, h.ID().String())
	d.selfIPv6 = DeriveVirtualIPv6(d.groupKey, h.ID().String())

	// 1. DHT：每台节点都是 server（客户端即服务端）。
	//    双 DHT：私有（/lanet 前缀，全网 lanet 节点共享一张路由表）优先发现，
	//    公共（/ipfs 前缀）兜底——负责跨网冷启动时找到第一个「自己人」。
	//    密钥留空的节点已在上方归一化为公共网络密钥，同样走此路径。
	privSeeds := make([]string, 0, len(cfg.Bootstrap))
	for _, b := range cfg.Bootstrap {
		if b != DefaultBootstrap { // 公共引导地址不作为私有种子
			privSeeds = append(privSeeds, b)
		}
	}
	privParsed, privSkipped := parseBootstrap(ctx, privSeeds)
	for _, reason := range privSkipped {
		d.logf("引导地址被忽略（不影响启动，修正 bootstrap 配置后重启生效）: %s", reason)
	}
	privParsed = mergeBootstrapPeers(privParsed)
	// 私有 DHT 使用全网共享的固定前缀 /lanet（0.5.48 起），隐私边界由
	// providerKey 与 GroupProtoID 承担。
	var derr error
	priv, derr := kaddht.New(h,
		kaddht.Mode(kaddht.ModeAutoServer),
		kaddht.BootstrapPeers(privParsed...),
		kaddht.ProtocolPrefix(libprotocol.ID(PrivateDHTPrefix)),
	)
	if derr != nil {
		return nil, fmt.Errorf("serverless: init private dht: %w", derr)
	}
	d.dhtPrivate.Store(priv)
	if cfg.EnablePublicFallback {
		pub, perr := newPublicDHT(ctx, h, d.logf)
		if perr != nil {
			return nil, fmt.Errorf("serverless: init public dht: %w", perr)
		}
		d.dhtPublic.Store(pub)
	}

	// 2. mDNS 必须显式启动，失败时由构造回滚释放已有资源。
	if cfg.EnableMDNS {
		tag := MdnsTag(d.groupKey)
		d.mdnsSvc = newDiscoveryMDNS(h, tag, &mdnsNotifee{d: d})
		if err := d.mdnsSvc.Start(); err != nil {
			return nil, fmt.Errorf("serverless: start mdns: %w", err)
		}
	}
	ready = true
	return d, nil
}

// newPublicDHT 创建公共 IPFS DHT 实例（/ipfs 协议前缀）。
// 公共引导地址解析失败不致命：实例照建，后续每轮广播会重试自举。
func newPublicDHT(ctx context.Context, h host.Host, logf func(string, ...any)) (*kaddht.IpfsDHT, error) {
	pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	pubParsed, pubSkipped := parseBootstrap(pubCtx, []string{DefaultBootstrap})
	cancel()
	for _, reason := range pubSkipped {
		if logf != nil {
			logf("公共引导解析失败，公共兜底暂不可用（下轮重试广播）: %s", reason)
		}
	}
	return kaddht.New(h,
		kaddht.Mode(kaddht.ModeAutoServer),
		kaddht.BootstrapPeers(pubParsed...),
	)
}

// Start 完成引导连接、DHT 自举与信息协议注册。非阻塞部分尽力而为。
func (d *Discovery) Start(ctx context.Context) error {
	d.protocolMu.Lock()
	if d.protocolsStarted {
		d.protocolMu.Unlock()
		return nil
	}
	d.protocolsStarted = true
	d.protocolMu.Unlock()
	// 并发连接全部引导节点（同 PeerID 多地址先合并）：
	// 默认入口同时包含 IPv4 与 IPv6 节点；若串行拨号，纯 IPv6 设备会在首条不可达的
	// IPv4 入口上白白阻塞 10 秒超时才轮到 IPv6（纯 IPv4 亦然）。并发拨号让任一可达
	// 协议栈在几十毫秒内完成首次接触。
	bootstrapPeers := mergeBootstrapPeers(parseBootstrapQuiet(ctx, d.cfg.Bootstrap))
	if len(bootstrapPeers) > 0 {
		var bwg sync.WaitGroup
		for _, b := range bootstrapPeers {
			bwg.Add(1)
			go func(target peer.AddrInfo) {
				defer bwg.Done()
				dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				if err := d.host.Connect(dialCtx, target); err != nil {
					d.logf("引导节点连接失败（不影响运行）: %v", err)
				} else {
					d.logf("已连接引导节点 %s", target.ID.ShortString())
				}
			}(b)
		}
		bwg.Wait()
	}
	if priv := d.dhtPrivate.Load(); priv != nil {
		if err := priv.Bootstrap(ctx); err != nil {
			d.logf("私有 DHT 自举未完成（周期重试）: %v", err)
		}
	}
	if pub := d.dhtPublic.Load(); pub != nil {
		if err := pub.Bootstrap(ctx); err != nil {
			d.logf("公共 DHT 自举未完成（周期重试）: %v", err)
		}
	}
	if d.dhtPrivate.Load() != nil && d.dhtPublic.Load() != nil {
		d.logf("双 DHT 模式：私有发现优先，公共 DHT 临时引导（找到同群成员即退出，最长 %s）",
			d.cfg.PublicDHTTimeout)
	} else {
		d.logf("公共 DHT 兜底已关闭（私有 DHT + mDNS 发现；跨网冷启动需配置成员引导种子）")
	}
	// 公共 DHT 临时引导超时：到点无论是否发现同群成员都自动退出。
	// 与「找到即退」（maybeRetirePublicDHT）双保险，防止开关忘关导致
	// 公共 DHT 长期挂载消耗流量。
	if d.dhtPublic.Load() != nil {
		d.mu.Lock()
		d.publicStartedAt = time.Now()
		pub := d.dhtPublic.Load()
		d.mu.Unlock()
		d.armPublicDHTTimeout(ctx, pub, d.cfg.PublicDHTTimeout)
	}
	d.protocolMu.Lock()
	defer d.protocolMu.Unlock()
	if d.serviceCtx != nil && d.serviceCtx.Err() != nil {
		return d.serviceCtx.Err()
	}
	d.host.SetStreamHandler(d.protoControl, d.handleControl)
	d.host.SetStreamHandler(d.protoInfo, d.gateControl("info", d.handleInfo))
	d.host.SetStreamHandler(d.protoUnfriend, d.gateControl("unfriend", d.handleUnfriend))
	if d.protoInfoAlt != "" {
		// 混版本过渡（0.5.34）：未升级的老版本对端（≤0.5.33）只认历史固定
		// ID。派生模式下同时注册固定 ID handler——老→新握手不断（升级节奏
		// 不一致时好友关系可双向收敛，老用户也能照常把新用户加进待审批）。
		// 安全不依赖 handler 种类：info/unfriend 载荷第一步都有群指纹校验
		// （handleInfo/handleUnfriend 现成逻辑），异群扫描器伪造不出正确
		// 指纹，在审批门之前就被静默丢弃，零待审批污染。
		d.host.SetStreamHandler(d.protoInfoAlt, d.gateControl("info", d.handleInfo))
		d.host.SetStreamHandler(d.protoUnfriendAlt, d.gateControl("unfriend", d.handleUnfriend))
	}
	// 种子交换：构造时若已开启就注册 handler；未开启的范围连 handler 都
	// 不存在（对端拨过来直接协商失败，无法强制本机产生处理开销）。
	// 运行期改开关走 EnableSeedExchange（控制台改了设置立即生效）。
	if d.seedAnyScopeEnabled() {
		d.registerSeedHandlers()
	}
	return nil
}

// protoCandidates 出向建流使用的协议 ID 候选：主 ID（按群派生）优先，
// 附带历史固定 ID 兜底——同群新老版本混跑时，multistream 一次拨号同时
// 携带两个候选，对端注册了哪个就命中哪个。
func (d *Discovery) protoCandidates(primary libprotocol.ID, fallbacks ...libprotocol.ID) []libprotocol.ID {
	protos := make([]libprotocol.ID, 0, 1+len(fallbacks))
	protos = append(protos, primary)
	for _, f := range fallbacks {
		if f != "" && f != primary {
			protos = append(protos, f)
		}
	}
	return protos
}

// armPublicDHTTimeout 为某个公共 DHT 实例装上超时退出计时器：到点若该实例
// 仍是当前实例（未被重开替换）则自动退出。重开时旧计时器因实例不匹配而失效。
func (d *Discovery) armPublicDHTTimeout(ctx context.Context, pub *kaddht.IpfsDHT, timeout time.Duration) {
	if pub == nil {
		return
	}
	go func() {
		t := time.NewTimer(timeout)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.mu.RLock()
			same := d.dhtPublic.Load() == pub
			d.mu.RUnlock()
			if same {
				d.retirePublicDHT(fmt.Sprintf("超时未发现同群成员（引导时限 %s）", timeout))
			}
		}
	}()
}

// EnablePublicDHTRuntime 运行时开启公共 DHT 临时引导（控制台开关，立即生效）。
// 已开启则无操作。开启后同样受 PublicDHTTimeout 约束：连上同群成员立即退出，
// 超时未连上也退出。该操作不改动配置文件——下次启动是否自动开启由配置
// EnablePublicFallback 决定。
func (d *Discovery) EnablePublicDHTRuntime(ctx context.Context) error {
	d.mu.RLock()
	active := d.dhtPublic.Load() != nil
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return nil // 已 Close，运行时开关拒操作（避免挂上永不回收的 DHT）
	}
	if active {
		return nil
	}
	pub, err := newPublicDHT(ctx, d.host, d.logf)
	if err != nil {
		return fmt.Errorf("serverless: enable public dht: %w", err)
	}
	d.mu.Lock()
	// 构造期间可能已关闭或被另一请求抢先启用，不能覆盖并泄漏实例。
	if d.closed || d.dhtPublic.Load() != nil {
		d.mu.Unlock()
		_ = pub.Close()
		return nil
	}
	d.dhtPublic.Store(pub)
	d.publicRetired = false
	d.publicRetireReason = ""
	d.publicStartedAt = time.Now()
	timeout := d.cfg.PublicDHTTimeout
	d.mu.Unlock()
	if err := pub.Bootstrap(ctx); err != nil {
		d.logf("公共 DHT 自举未完成（周期重试）: %v", err)
	}
	d.logf("已开启公共 DHT 临时引导（最长 %s，连上同群成员立即退出）", timeout)
	d.armPublicDHTTimeout(ctx, pub, timeout)
	return nil
}

// DisablePublicDHTRuntime 运行时关闭公共 DHT（控制台开关手动关闭）。
func (d *Discovery) DisablePublicDHTRuntime(reason string) {
	d.retirePublicDHT(reason)
}

// DialSeed 运行时按连接种子（成员 multiaddr，需带 /p2p/<ID>）直接拨号并
// 建立成员关系：连通后经 info 协议确认同群、注入私有 DHT 路由表（互为
// 种子），从而完全不经公共 DHT 完成跨网入网。返回连通的对端节点 ID。
// 支持一次传入多个地址（同一成员的多个候选地址逐个尝试）。
func (d *Discovery) DialSeed(ctx context.Context, addrs []string) (string, error) {
	infos, skipped := parseBootstrap(ctx, addrs)
	if len(infos) == 0 {
		if len(skipped) > 0 {
			return "", fmt.Errorf("连接种子非法: %s", strings.Join(skipped, "; "))
		}
		return "", fmt.Errorf("连接种子非法：需要形如 /ip4/1.2.3.4/tcp/4001/p2p/12D3Koo... 的完整地址")
	}
	for _, reason := range skipped {
		d.logf("连接种子部分地址被忽略: %s", reason)
	}
	var lastErr error
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, ai := range infos {
		if ai.ID == d.host.ID() {
			return "", fmt.Errorf("连接种子指向本机，无需连接")
		}
		d.host.Peerstore().AddAddrs(ai.ID, ai.Addrs, peerstore.PermanentAddrTTL)
		if err := d.host.Connect(dialCtx, ai); err != nil {
			lastErr = err
			continue
		}
		// 建连后立刻走 info 协议确认同群（拿到名称、校验渠道与密钥）。
		if err := d.identifyExplicit(context.WithValue(ctx, connectRequestKey{}, true), ai.ID); err != nil {
			// 对方明确拒绝（未审批 / 已删除本机 / 不在同一网络）：这些是
			// 对端给出的终局结论，不是链路抖动，换下一个地址重试也不会变，
			// 直接原样上抛、保留可识别语义——跨群拒绝尤其不能套「拨号
			// 失败」的外壳，否则用户以为是不通，实际是两边密钥不一样。
			if errors.Is(err, ErrNotApproved) || errors.Is(err, ErrUnfriended) || errors.Is(err, ErrGroupMismatch) {
				return ai.ID.String(), err
			}
			// 这里**不能**再说「同群校验失败（网络密钥或渠道不一致）」：
			// 跨群在 1495 行附近已由 ErrGroupMismatch 单独识别并原样上抛，
			// 走到这一行的只是链路层失败（流重置、超时、协商失败）。
			// 2026-11-20 实测：两端群指纹一致（同为 sdk 渠道）时同样报这句，
			// 把「中继链路抖动」误导成「密钥配错了」，排查方向被带偏。
			lastErr = fmt.Errorf("已连通但成员信息交换失败: %w", err)
			continue
		}
		d.logf("已按连接种子直连成员 %s（未使用公共 DHT）", ai.ID.ShortString())
		return ai.ID.String(), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("连接失败")
	}
	// 终局语义错误（未审批/已删好友/不在同一网络）直接上抛：它们是对端
	// 给出的明确结论，套「连接种子拨号失败」的外壳会把用户引向「网络不通」
	// 的错误方向（历史上跨群拒绝就是这样变成一句看不懂的报错的）。
	if errors.Is(lastErr, ErrNotApproved) || errors.Is(lastErr, ErrUnfriended) || errors.Is(lastErr, ErrGroupMismatch) {
		return "", lastErr
	}
	return "", fmt.Errorf("连接种子拨号失败: %w", lastErr)
}

// ---- 连接审批（加好友式）辅助 ----

// trustPolicy 判定对端是否可建立成员关系。返回 trusted=true 表示放行。
// 未放行时（依赖 OnPending 非 nil 且实际调用了回调）返回 pending=true。
//
// 语义：
//   - 未配置 IsTrusted（nil）= 不启用审批，一律放行（历史行为）。
//   - 已信任 → 放行。
//   - 陌生 → 先问 AutoAccept（无人值守自动同意），命中则放行；
//     未命中则上报 OnPending 并拒绝（完全隔离）。
func (d *Discovery) trustPolicy(peerID string, addrs []string, name string) (trusted, pending bool) {
	if d.cfg.IsUnfriended != nil && d.cfg.IsUnfriended(peerID) {
		// 删除墓碑不是永久拉黑：告知已送达后，被删节点可以重新申请——
		// 直接上报待审批（跳过 auto_accept：删除意图仍优先于无人值守
		// 自动同意，只有本机用户显式批准才恢复好友）。
		// 未告知（nil 视为未告知）→ 保持完全拒绝，让对方先收到一次
		// 「已被删除」的明确告知（一次性），之后才进入可申请状态。
		if d.cfg.IsUnfriendedNotified != nil && d.cfg.IsUnfriendedNotified(peerID) && d.cfg.OnPending != nil {
			d.cfg.OnPending(peerID, addrs, name)
			return false, true
		}
		return false, false
	}
	if d.cfg.IsTrusted == nil {
		return true, false
	}
	if d.cfg.IsTrusted(peerID) {
		return true, false
	}
	if d.cfg.AutoAccept != nil && d.cfg.AutoAccept(peerID, addrs, name) {
		d.logf("已自动同意陌生节点 %s 的连接申请（auto_accept 开启）", shortID(peerID))
		return true, false
	}
	if d.cfg.OnPending != nil {
		d.cfg.OnPending(peerID, addrs, name)
		return false, true
	}
	return false, false
}

// trustPolicyPassive 只检查现有信任，绝不触发自动审批或待审批回调。
// 自动同意只适用于收到的申请，不能把发现陌生节点变成主动申请。
//
// 为什么需要单独一个：被动发现（DHT provider 记录、mDNS）只说明「同群里有
// 这么个节点」，不代表对方申请连接——把它记进待审批会让控制台出现没人申请
// 过的条目，而且发现是周期性的，同一节点会被反复上报。
// 只有入向握手（handleInfo）可以调用带审批副作用的 trustPolicy。
func (d *Discovery) trustPolicyPassive(peerID string, addrs []string, name string) bool {
	if d.cfg.IsUnfriended != nil && d.cfg.IsUnfriended(peerID) {
		return false
	}
	if d.cfg.IsTrusted == nil {
		return true
	}
	if d.cfg.IsTrusted(peerID) {
		return true
	}
	return false
}

// trustedNow 该节点当前是否已被信任（直接问 IsTrusted，不走审批门的
// AutoAccept/OnPending 副作用）。用于墓碑判定：已重新加好友（trusted）
// 的节点即使残留墓碑也按正常握手处理。
func (d *Discovery) trustedNow(peerID string) bool {
	if d.cfg.IsTrusted == nil {
		return true
	}
	return d.cfg.IsTrusted(peerID)
}

func shortID(id string) string {
	if len(id) > 14 {
		return id[:14] + "…"
	}
	return id
}

// SelfVirtualIP 本节点在无服务器模式下的虚拟 IP。
func (d *Discovery) SelfVirtualIP() string { return d.selfIP }

// SelfVirtualIPv6 本节点在无服务器模式下的虚拟 IPv6 ULA。
func (d *Discovery) SelfVirtualIPv6() string { return d.selfIPv6 }

func (d *Discovery) validVirtualIPv6(peerID, value string) bool {
	return value == DeriveVirtualIPv6(d.groupKey, peerID)
}

// FindPeer 按节点 ID 在本群内查找对端地址（仅私有 DHT，绝不出公网）。
//
// 查找顺序由调用方负责（本地地址簿优先）。本方法只做「私有 DHT 查找」这一
// 步：向私有 DHT 的 provider 记录求解。私钥网络下 provider key 由群密钥
// 派生，天然实现「仅同密钥内可查找」——密钥不同的节点根本不在同一张
// provider 表里，即使拿到对方完整 ID 也查不到位址。
//
// 找不到时返回明确错误，调用方据此提示用户核对 ID 与网络密钥。
func (d *Discovery) FindPeer(ctx context.Context, peerID string) (peer.AddrInfo, error) {
	return d.findPeer(ctx, peerID, false)
}

// FindPeerInDHT 忽略本地 peerstore 缓存，直接查询私有 DHT 的最新记录。
// 用于显式连接地址已失效、但其 PeerID 仍可在私有网络中发现的场景。
func (d *Discovery) FindPeerInDHT(ctx context.Context, peerID string) (peer.AddrInfo, error) {
	return d.findPeer(ctx, peerID, true)
}

func (d *Discovery) findPeer(ctx context.Context, peerID string, forceDHT bool) (peer.AddrInfo, error) {
	id, err := peer.Decode(peerID)
	if err != nil {
		return peer.AddrInfo{}, fmt.Errorf("节点 ID 格式非法: %w", err)
	}
	if id == d.host.ID() {
		return peer.AddrInfo{}, fmt.Errorf("这就是本机节点 ID，无需连接")
	}
	priv := d.dhtPrivate.Load()
	if priv == nil {
		return peer.AddrInfo{}, fmt.Errorf("私有 DHT 未就绪")
	}
	// 普通按 ID 查找先看 peerstore（此前连过、或对端主动握手留下）；
	// 显式连接码回退则强制读取 DHT，避免刚失败的连接码地址遮蔽新记录。
	if !forceDHT {
		if addrs := p2pkit.CleanUnderlayAddrs(d.host.Peerstore().Addrs(id)); len(addrs) > 0 {
			return peer.AddrInfo{ID: id, Addrs: addrs}, nil
		}
	}
	findCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pi, err := priv.FindPeer(findCtx, id)
	if err != nil {
		return peer.AddrInfo{}, err
	}
	pi.Addrs = p2pkit.CleanUnderlayAddrs(pi.Addrs)
	if len(pi.Addrs) == 0 {
		return peer.AddrInfo{}, fmt.Errorf("查到节点 %s 但无可用地址", shortID(peerID))
	}
	return pi, nil
}

// Reconnect 仅恢复已有好友的连接，不携带用户重新申请标记。
func (d *Discovery) Reconnect(ctx context.Context, ai peer.AddrInfo) (string, error) {
	if ai.ID == d.host.ID() || !d.trustPolicyPassive(ai.ID.String(), nil, "") {
		return ai.ID.String(), fmt.Errorf("对方节点未被信任，无法重连")
	}
	addrs := p2pkit.CleanUnderlayAddrs(ai.Addrs)
	if len(addrs) > 0 {
		d.host.Peerstore().AddAddrs(ai.ID, addrs, peerstore.PermanentAddrTTL)
	}
	d.mu.Lock()
	if d.unfriendGuardBlocked(ai.ID.String()) {
		d.mu.Unlock()
		return ai.ID.String(), ErrUnfriended
	}
	if _, ok := d.members[ai.ID.String()]; !ok {
		d.members[ai.ID.String()] = &Member{
			PeerID: ai.ID.String(), VirtualIP: d.alignedVirtualIP(ai.ID.String()),
			VirtualIPv6: DeriveVirtualIPv6(d.groupKey, ai.ID.String()), Source: "warmup",
			Addrs: toStrings(addrs), FirstSeen: time.Now(), LastDiscovered: time.Now(),
		}
		updated := d.claimVirtualIPsLocked()
		d.mu.Unlock()
		d.logVirtualIPConflicts(updated)
	} else {
		d.mu.Unlock()
	}
	return ai.ID.String(), d.identifyExplicit(ctx, ai.ID)
}

// RequestConnect 按节点 ID 显式申请连接；调用方须已根据用户动作授予本地信任。
// 返回 (对端节点ID, error)。error 可能表示「已提交申请，等待对方同意」。
func (d *Discovery) RequestConnect(ctx context.Context, ai peer.AddrInfo) (string, error) {
	if ai.ID == d.host.ID() {
		return "", fmt.Errorf("这就是本机节点 ID，无需连接")
	}
	addrs := p2pkit.CleanUnderlayAddrs(ai.Addrs)
	if len(addrs) > 0 {
		d.host.Peerstore().AddAddrs(ai.ID, addrs, peerstore.PermanentAddrTTL)
	}
	if !d.trustPolicyPassive(ai.ID.String(), toStrings(addrs), "") {
		return ai.ID.String(), fmt.Errorf("对方节点未被信任，无法连接")
	}
	// 已信任：按普通成员流程建连 + info 交换（失败即返回真实原因）。
	// RequestConnect 是「用户显式重新添加 / 同意申请」的唯一收敛入口
	// （ApprovePeer、连接码、ID 直连都走这里）：信任由用户动作恢复，
	// 此处解除复活防护，让重新加好友的双向握手立即畅通。
	d.mu.Lock()
	delete(d.unfriendedAt, ai.ID.String())
	if _, ok := d.members[ai.ID.String()]; !ok {
		d.members[ai.ID.String()] = &Member{
			PeerID:         ai.ID.String(),
			VirtualIP:      d.alignedVirtualIP(ai.ID.String()),
			VirtualIPv6:    DeriveVirtualIPv6(d.groupKey, ai.ID.String()),
			Source:         "manual",
			Addrs:          toStrings(addrs),
			FirstSeen:      time.Now(),
			LastDiscovered: time.Now(),
		}
		updated := d.claimVirtualIPsLocked()
		d.mu.Unlock()
		d.logVirtualIPConflicts(updated)
	} else {
		d.mu.Unlock()
	}
	if err := d.identifyExplicit(context.WithValue(ctx, connectRequestKey{}, true), ai.ID); err != nil {
		return ai.ID.String(), err
	}
	return ai.ID.String(), nil
}

// GroupKey 本群的群组密钥（由邀请码派生）。
func (d *Discovery) GroupKey() []byte { return d.groupKey }

// OnDiscovered 注册新成员回调。可运行期并发调用，故需 cbMu 保护切片追加。
func (d *Discovery) OnDiscovered(cb Discovered) {
	d.cbMu.Lock()
	d.onDiscovered = append(d.onDiscovered, cb)
	d.cbMu.Unlock()
}

// Peers 当前成员表快照（不含自身）。Hostname 按当前成员表推导。
func (d *Discovery) Peers() []Member {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]Member, 0, len(d.members))
	refs := make([]MemberRef, 0, len(d.members))
	for _, m := range d.members {
		out = append(out, *m)
		refs = append(refs, MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
	}
	hosts := Hostnames(refs)
	for i := range out {
		if label := hosts[out[i].PeerID]; label != "" {
			out[i].Hostname = label + "." + VirtualDomain
		}
	}
	return out
}

// Run 阻塞运行周期广播与发现，直到 ctx 取消。
// 每轮结束执行一次成员回收：超期无真实通讯的成员移出成员表，
// 其虚拟 IP 派生占用随之释放（Roadmap：虚拟 IP 成员下线回收）。
func (d *Discovery) Run(ctx context.Context) {
	if !d.running.CompareAndSwap(false, true) {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if d.serviceCtx != nil {
		stop := context.AfterFunc(d.serviceCtx, cancel)
		defer stop()
	}
	ctx = runCtx
	// 无服务器模式下唯一会建立中继预约的地方（见 relay.go 文件头）：
	// 不补这一步，纯 NAT 群永远既连不上也打不了洞。
	d.startRelayReservation(ctx)
	// 种子交换循环（开关没开时内部直接返回）。
	d.startSeedExchange(ctx)
	ticker := time.NewTicker(d.cfg.Interval)
	defer ticker.Stop()
	d.advertiseAndDiscover(ctx)
	d.reapExpired()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.trigger:
			// 用户手动添加节点等场景请求立即查找：不等下一个周期，
			// 但也不重置 ticker（周期节奏保持不变）。
			d.advertiseAndDiscover(ctx)
			d.reapExpired()
		case <-ticker.C:
			d.advertiseAndDiscover(ctx)
			d.reapExpired()
		}
	}
}

// TriggerDiscover 请求发现循环立即执行一轮查找（非阻塞，合并重复请求）。
// 典型场景：用户按节点 ID 添加陌生节点但 DHT 尚未查到地址——记录之后触发
// 一轮即时查找，命中即建连，用户不必干等下一个周期或反复点击。
func (d *Discovery) TriggerDiscover() {
	select {
	case d.trigger <- struct{}{}:
	default: // 已有待处理的触发请求：合并，无需排队
	}
}

// reapExpired 清理超过 memberTTL 无真实通讯的成员。
// 被移除的成员进入有界隔离；后续发现只触发重验证，成功握手才重新入表。
func (d *Discovery) reapExpired() {
	cutoff := time.Now().Add(-d.memberTTL)
	d.mu.Lock()
	var removed []Member
	for id, m := range d.members {
		if m.freshness().Before(cutoff) {
			removed = append(removed, *m)
			d.expiredMembers.remember(id)
			delete(d.members, id)
		}
	}
	// 成员离开成员表 → 其虚拟 IP 占用必须立即释放，否则后来者会被迫改派。
	updated := d.claimVirtualIPsLocked()
	d.mu.Unlock()
	d.logVirtualIPConflicts(updated)
	if len(removed) > 0 && !d.cfg.Quiet {
		names := make([]string, 0, len(removed))
		for _, m := range removed {
			label := m.Name
			if label == "" {
				label = m.PeerID
				if len(label) > 10 {
					label = label[:10] + "…"
				}
			}
			names = append(names, fmt.Sprintf("%s(%s)", label, m.VirtualIP))
		}
		d.logf("成员回收：%s 超过 %s 无活跃通讯，已移出成员表", strings.Join(names, ", "), d.memberTTL)
	}
}

// advertiseAndDiscover 一轮：广播自身 + 查找同群成员 + 尝试建连。
// 私有 DHT 与公共 DHT 并行工作：私有命中快，公共兜底（跨网冷启动）。
func (d *Discovery) advertiseAndDiscover(ctx context.Context) {
	var wg sync.WaitGroup
	if priv := d.dhtPrivate.Load(); priv != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.dhtRound(ctx, priv, "dht-private", 15*time.Second, 8*time.Second)
		}()
	}
	if pub := d.dhtPublic.Load(); pub != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.dhtRound(ctx, pub, "dht", 20*time.Second, 25*time.Second)
		}()
	}
	wg.Wait()
}

// dhtRound 单张 DHT 的一轮：把自身发布为群的 provider（TTL 由 DHT 管理，
// 周期刷新），再查找同群 provider 列表并逐个建连确认。
//
// 地址簿为空也查找同组协作节点；查找有总超时和结果上限，后续控制证明
// 另有并发、冷却和缓存限额。能提供连接线索不等于获准成为业务成员。
func (d *Discovery) dhtRound(ctx context.Context, dht *kaddht.IpfsDHT, source string, advTimeout, findTimeout time.Duration) {
	key := d.providerKey()

	advCtx, cancel := context.WithTimeout(ctx, advTimeout)
	if err := dht.Provide(advCtx, key, true); err != nil {
		d.logAdvFailure(source, err)
	}
	cancel()

	// 空地址簿也需要发现协作节点；addMember 会将未授权目标送往
	// 独立、有界的组证明协议，而不是制造申请或授予业务权限。
	findCtx, cancel := context.WithTimeout(ctx, findTimeout)
	defer cancel()
	for pi := range dht.FindProvidersAsync(findCtx, key, 64) {
		if pi.ID == d.host.ID() {
			continue
		}
		d.addMember(pi.ID, pi.Addrs, source)
	}
}

// logAdvFailure DHT 广播失败日志降噪：广播按固定周期重试，持续失败时错误
// 基本不变（路由表空 / context deadline exceeded 等），每轮都记就是纯刷屏
// （20s 周期 ≈ 180 条/小时）。规则：
//   - 错误文案变化（新的失败模式）立即记录并重新计数；
//   - 文案不变则前 2 次每条都记，之后每 20 次记一次（20s 周期 ≈ 7 分钟一条）；
//   - 路由表空仍附带冷启动提示。
func (d *Discovery) logAdvFailure(source string, err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	d.advFailMu.Lock()
	defer d.advFailMu.Unlock()
	if text != d.advFailLast {
		d.advFailLast = text
		d.advFailCount = 0
	}
	d.advFailCount++
	if d.advFailCount > 2 && d.advFailCount%20 != 0 {
		return
	}
	if strings.Contains(text, "failed to find any peer in table") {
		d.logf("DHT 广播失败（%s，第 %d 次，多为路由表空/无种子的冷启动状态，下轮重试）: %v",
			source, d.advFailCount, err)
		return
	}
	d.logf("DHT 广播失败（%s，第 %d 次，下轮重试）: %v", source, d.advFailCount, err)
}

// publicRetireThreshold 达到该数量的同群节点后，公共 DHT 视为
// 「已完成冷启动使命」并退出（省流量）。
// 1 = 只要有一个同群种子就退（同群成员互为种子，后续发现可持续）。
const publicRetireThreshold = 1

// maybeRetirePublicDHT 仅在已有足够多真实已连接的同群节点时退出公共 DHT。
// 同群证据来自 memberTTL 内有真实通讯的业务成员，或 ControlPeers 返回的
// 新鲜双向组证明；两者按 peer ID 去重。默认私有 DHT 路由表跨群共享，
// 不能把路由表人数或未经验证的发现缓存当作同群证据。
//
// 成员与控制缓存分别取快照，绝不同时持有 d.mu 和 control.mu，避免锁反序。
// 退出后不自动回归公共——mDNS、控制协作与成员表地址仍可重连；彻底失联时
// 重启节点即可重新冷启动。
func (d *Discovery) maybeRetirePublicDHT() {
	d.mu.RLock()
	if d.dhtPublic.Load() == nil || d.publicRetired {
		d.mu.RUnlock()
		return
	}
	cutoff := time.Now().Add(-d.memberTTL)
	members := make([]string, 0, len(d.members))
	for id, m := range d.members {
		if m.LastSeen.After(cutoff) {
			members = append(members, id)
		}
	}
	d.mu.RUnlock()

	verified := make(map[peer.ID]struct{}, len(members))
	for _, id := range members {
		if pid, err := peer.Decode(id); err == nil {
			verified[pid] = struct{}{}
		}
	}
	for _, ai := range d.ControlPeers() {
		verified[ai.ID] = struct{}{}
	}
	var n int
	for id := range verified {
		if id != "" && id != d.host.ID() && d.host.Network().Connectedness(id) == network.Connected {
			n++
		}
	}
	if n < publicRetireThreshold {
		return
	}
	reason := fmt.Sprintf("已连接 %d 个已验证同群节点（业务成员或控制协作）", n)
	d.logf("%s，退出公共 DHT 省流量", reason)
	go d.retirePublicDHT(reason)
}

// PublicDHTState 公共 DHT 临时引导的运行状态（控制台展示用）。
// Enabled=启动时开启了公共兜底；Active=当前仍挂在公共 DHT 上；
// Reason=退出原因（连上同群成员 / 超时），未退出时为空；
// StartedAt=开启时刻；Timeout=最长运行时长（前端可据此算剩余时间）。
type PublicDHTState struct {
	Enabled   bool      `json:"enabled"`
	Active    bool      `json:"active"`
	Retired   bool      `json:"retired"`
	Reason    string    `json:"reason,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	Timeout   float64   `json:"timeout_seconds"`
}

func (d *Discovery) PublicDHTState() PublicDHTState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return PublicDHTState{
		Enabled:   d.cfg.EnablePublicFallback,
		Active:    d.dhtPublic.Load() != nil,
		Retired:   d.publicRetired,
		Reason:    d.publicRetireReason,
		StartedAt: d.publicStartedAt,
		Timeout:   d.cfg.PublicDHTTimeout.Seconds(),
	}
}

// retirePublicDHT 退出公共 DHT（幂等，可被「找到即退」与「超时退出」并发触发）：
// 锁内移交公共实例并置 nil，后续不再跑公共轮；Close 停掉公共 kad 协议
// 流处理与周期刷新，不再应答公网随机查询。
//
// 不 ClosePeer 或关闭底层 Conns：无法确知公共 DHT 对连接的独占所有权。
// 即使非业务成员，也可能承载共享私有 RT、种子交换、控制协作或其他业务流，
// 不能冒险断开共享 underlay；连接回收交给 connmgr。
func (d *Discovery) retirePublicDHT(reason string) {
	d.mu.Lock()
	if d.dhtPublic.Load() == nil || d.publicRetired {
		d.mu.Unlock()
		return
	}
	d.publicRetired = true // 先置位，防并发重复触发
	d.publicRetireReason = reason
	// 锁内移交关闭所有权，避免 Close 同时取得相同实例而重复关闭。
	pub := d.dhtPublic.Swap(nil)
	d.mu.Unlock()
	if err := pub.Close(); err != nil {
		d.logf("公共 DHT 关闭失败（忽略）: %v", err)
	}
	d.logf("已退出公共 DHT（%s；同群发现继续：mDNS + 成员表 + 私有 DHT，彻底失联时重启可重新冷启动）", reason)
}

// addMember 记录成员并异步建连（连通后经 info 协议确认同群、拿名称）。
//
// 活跃语义：只有真实通讯（connectAndIdentify 成功 / handleInfo 入向握手）
// 才刷新 LastSeen。DHT 的 provider 记录带 TTL（本端 Provide 后仍能在
// 查询结果里出现数分钟），已下线成员会以「陈旧记录」形式反复出现——
// 这里不把发现本身当作活跃证据，否则死成员永远不过期。
func (d *Discovery) addMember(id peer.ID, addrs []ma.Multiaddr, source string) (inserted bool) {
	if id == d.host.ID() {
		return
	}
	// TUN 地址只能承载 overlay 流量，不能作为承载 libp2p 的 underlay 地址。
	// 旧节点可能已把 10.7/16 通告进 DHT；接收侧也必须过滤并清理 peerstore，
	// 否则拨号隧道时会再次进入同一隧道，形成递归拨号和队列堆积。
	// 清洗 + 收敛：剔除 overlay / 回环 / 链路本地 / circuit，并把同一对端的
	// 地址折叠到每条链路 + 传输一条（详见 p2pkit.CleanUnderlayAddrs）。
	// 不做这一步，一台装了 WSL/VMware 的对端就能让本机每次连接都并发拨号
	// 上百次——实测单个节点地址簿曾达 110 条、全库 404 条。
	addrs = p2pkit.CleanUnderlayAddrs(addrs)
	// 同轮顺手清掉 peerstore 里已不合规的存量地址：peerstore 带 1h TTL，但
	// 发现循环每轮都会重写，等价于永不过期，指望它自然收敛是等不到的。
	if n := p2pkit.PrunePeerstoreAddrs(d.host.Peerstore(), id); n > 0 {
		d.logf("清理节点 %s 的 %d 条不可达地址（回环/链路本地/circuit）", id.ShortString(), n)
	}

	// 审批门：陌生节点不进成员表、不能作为业务成员被访问（路由完全隔离）。
	// 但发现到的地址仍写入 peerstore —— 地址本身不是权限，能不能被当成成员
	// 访问由审批门决定；缓存地址的收益是「用户输入对方节点 ID 时能立刻查到地址」，
	// 不必等下一轮发现。这里**不**上报待审批：被动发现只是「知道有这个人」，
	// 不代表对方申请连接，记入待审批只会让列表被同网段无关节点刷屏。
	// 真正的申请由入向握手（handleInfo）或用户主动添加（RequestConnect）产生。
	//
	// 必须用 trustPolicyPassive 而非 trustPolicy：后者会调用 OnPending
	// 产生「收到陌生节点…的连接申请」的副作用。被动发现（DHT provider
	// 记录 / mDNS）每轮都会重新发现同一批节点，用 trustPolicy 会让同一句
	// 假「连接申请」按发现周期刷屏，并在控制台「待审批」里堆出根本没人
	// 申请过的条目（含已下线节点留下的陈旧 provider 记录）。
	// 中继准入只认独立的同组挑战证明；好友也走相同有界握手刷新，
	// 不能因好友身份绕过证明，也不把控制协作写入业务成员表。
	d.queueControl(peer.AddrInfo{ID: id, Addrs: addrs})
	if !d.trustPolicyPassive(id.String(), toStrings(addrs), "") {
		if len(addrs) > 0 {
			d.host.Peerstore().AddAddrs(id, addrs, time.Hour)
		}
		// 同群可见但未信任 → 不进成员表、界面上也不出现（「附近在线节点」已删除）。
		//
		// 边界（P2P 连接 ≠ 业务成员）：这里仍然排队一次组证明协作，
		// 未审批的同群节点照样会自动建立 libp2p 连接、交换控制线索（成员摘要 /
		// 地址线索 / PEX / 种子交换 / 更新分发），不需要用户点任何按钮。
		// 审批门管的是「能不能被当成成员访问」：虚拟 IP 路由、隧道、端口转发、
		// 成员表可见性与 ping 都在下面的 trusted 分支之后才解锁。
		// 同组控制协作不等于成员授权：只在独立证明协议中交换连接线索。
		return
	}

	// 信任检查后进锁写入；guard 拦下检查与写入之间收到 unfriend 通知的
	// 迟到发现记录（见 unfriendGuardTTL）。
	d.mu.Lock()
	m, ok := d.members[id.String()]
	if !ok {
		if d.unfriendGuardBlocked(id.String()) {
			d.mu.Unlock()
			return // 刚被删除好友的节点，迟到的发现记录不复活成员
		}
		if d.expiredMembers.requiresHandshake(id.String()) {
			d.mu.Unlock()
			// 隔离不是拉黑：保留最新地址并继续退避重试，真实重启可主动恢复。
			if len(addrs) > 0 {
				d.host.Peerstore().AddAddrs(id, addrs, time.Hour)
			}
			d.scheduleIdentify(id)
			return
		}
		inserted = true
		m = &Member{
			PeerID:         id.String(),
			VirtualIP:      d.alignedVirtualIP(id.String()),
			VirtualIPv6:    DeriveVirtualIPv6(d.groupKey, id.String()),
			Source:         source,
			FirstSeen:      time.Now(),
			LastDiscovered: time.Now(),
		}
		d.members[id.String()] = m
	}
	if !inserted && m.Source == "inbound" && source != "" && source != "inbound" {
		// 入向握手可能抢先到达；真实发现成功后补齐来源，避免永久停留在占位来源。
		m.Source = source
	}
	if len(addrs) > 0 {
		m.Addrs = toStrings(addrs)
	}
	// 新成员入表时，与成员表写操作同一临界区同步虚拟 IP 占用表并回写裁决
	// 结果（非新成员不需要：成员集合没变，裁决不会变）。
	var vaddrUpdated []string
	if inserted {
		vaddrUpdated = d.claimVirtualIPsLocked()
	}
	snapshot := cloneMember(*m)
	d.mu.Unlock()
	d.logVirtualIPConflicts(vaddrUpdated)

	// peerstore 记录地址，供 Connect / 隧道直连使用。
	if len(addrs) > 0 {
		d.host.Peerstore().AddAddrs(id, addrs, time.Hour)
	}
	if !ok {
		d.emit(snapshot)
	}
	if source == "pex" && ok && time.Since(snapshot.LastSeen) < time.Minute {
		return
	}
	d.scheduleIdentify(id)
	return
}

// connectAndIdentify 建连并交换成员信息；失败静默（下轮发现会重试）。
// 返回 error 供主动拨号场景（DialSeed）判成败；周期发现路径忽略返回值。
func (d *Discovery) connectAndIdentify(id peer.ID) error {
	return d.identifyExplicit(context.Background(), id)
}

func (d *Discovery) connectAndIdentifyContext(ctx context.Context, id peer.ID) error {
	// 出向只检查现有信任，不自动审批，也不伪造收到申请的记录。
	if !d.trustPolicyPassive(id.String(), nil, "") {
		d.mu.Lock()
		delete(d.members, id.String())
		d.releaseVirtualIPsLocked()
		d.mu.Unlock()
		return fmt.Errorf("对端尚未通过本地连接审批，无法主动建连")
	}
	connectedness := d.host.Network().Connectedness(id)
	if connectedness != network.Connected && connectedness != network.Limited {
		// 直连优先，失败后经中继兜底。控制面缺这条兜底时，NAT 后的成员
		// 永远是离线状态，数据面的中继兜底（tunnel.openViaRelay）也永远
		// 触发不了——它要求成员先被确认才拿得到 netmap 路由。
		if err := d.connectMember(ctx, id); err != nil {
			d.logf("连接成员 %s 失败: %v", id.ShortString(), err)
			return fmt.Errorf("建连失败: %w", err)
		}
	}
	// 握手用独立预算：建连（尤其经中继）可能已经耗掉大半时间，与建连共用
	// 一个 ctx 会让握手只剩零头，表现为「刚连上就被流重置」，被误判成抖动
	// 甚至不同群。
	infoCtx, cancelInfo := context.WithTimeout(ctx, infoHandshakeTimeout)
	info, err := d.fetchInfo(infoCtx, id)
	cancelInfo()
	// 兼容老版本（0.6.6~0.6.12）对端发起的入向私有中继连接（privateConn）：
	// 对端会把入向 info 流全部 Reset(code 0x0)，导致仅有该入向 Limited 连接时
	// 握手持续失败、10 分钟后触发成员回收。此处遇非跨群失败时主动补拨一条本端
	// 出向中继连接（落在对端 Swarm 上）并重试一次握手。
	if err != nil && !errors.Is(err, ErrGroupMismatch) && connectedness == network.Limited && !relayDirectConnection(d.host.Network(), id) {
		relayCtx, cancelRelay := context.WithTimeout(ctx, memberRelayDialTimeout)
		relayErr := d.connectMemberViaRelay(relayCtx, id)
		cancelRelay()
		if relayErr == nil {
			retryCtx, cancelRetry := context.WithTimeout(ctx, infoHandshakeTimeout)
			info, err = d.fetchInfo(retryCtx, id)
			cancelRetry()
		}
	}
	if err != nil {
		// 跨群拒绝：对端静默关流的特征已在上游识别为 ErrGroupMismatch。
		// 这是终局结论（不是抖动），把它从成员表摘掉，避免界面出现
		// 「连上了但握手没成」的幽灵成员；错误原样上抛供主动拨号场景
		// 给出友好提示，不再套「信息交换失败」这种看不懂的包装。
		if errors.Is(err, ErrGroupMismatch) {
			d.logf("节点 %s 与本节点不在同一网络，握手被对端静默拒绝", id.ShortString())
			d.mu.Lock()
			delete(d.members, id.String())
			d.releaseVirtualIPsLocked()
			d.mu.Unlock()
			return err
		}
		d.logf("成员信息交换失败 %s: %v", id.ShortString(), err)
		return fmt.Errorf("信息交换失败: %w", err)
	}
	// 对端明确拒绝：区分两种语义。
	//   - unfriended：本机已被对端删除（对端持有墓碑）→ 触发本机同步移除，
	//     完成双向删除的离线自愈路径（下次握手自动收敛，无需人工）。
	//   - not_approved：只是还没被对方审批 → 保持「等待同意」中间态。
	if info.Rejected != "" {
		d.mu.Lock()
		delete(d.members, id.String())
		d.releaseVirtualIPsLocked()
		d.mu.Unlock()
		if info.Rejected == rejectionUnfriended {
			d.logf("节点 %s 已删除本机好友，本机同步移除", id.ShortString())
			if d.cfg.OnUnfriendReceived != nil {
				go d.cfg.OnUnfriendReceived(id.String())
			}
			return ErrUnfriended
		}
		return ErrNotApproved
	}
	if info.Group != GroupFingerprint(d.groupKey) {
		d.logf("忽略异群节点 %s", id.ShortString())
		d.mu.Lock()
		delete(d.members, id.String())
		d.releaseVirtualIPsLocked()
		d.mu.Unlock()
		return ErrGroupMismatch
	}
	// 同群成员互为私有 DHT 种子：确认后立即进路由表，
	// 后续发现不再依赖公共 DHT（快路径生效）。
	if priv := d.dhtPrivate.Load(); priv != nil {
		_, _ = priv.RoutingTable().TryAddPeer(id, false, false)
	}
	// 确认同群即检查公共 DHT 退出（公共网络模式无私有 DHT，同样适用）。
	d.maybeRetirePublicDHT()
	// 已确认同群的活跃直连成员顺手排队一次控制证明刷新，防止 15m TTL 因 DHT 槽位
	// 被离线节点占满而过期、引发中继 PERMISSION_DENIED(202)。
	if relayDirectConnection(d.host.Network(), id) {
		d.queueControlMode(peer.AddrInfo{ID: id, Addrs: d.host.Peerstore().Addrs(id)}, false)
	}
	d.mu.Lock()
	var vaddrUpdated []string
	if m := d.verifiedMemberLocked(id.String(), "revalidated"); m != nil {
		m.Addrs = toStrings(p2pkit.CleanUnderlayAddrs(d.host.Peerstore().Addrs(id)))
		m.Name = info.Name
		if d.validVirtualIPv6(id.String(), info.VirtualIPv6) {
			m.VirtualIPv6 = info.VirtualIPv6
		}
		m.Version = info.Version
		m.Platform = info.Platform
		m.OSHostname = info.OSHostname
		// 带 OSHostname 的 0.5.16+ 节点即使过滤后无外部可达 IP（如纯桥接容器），
		// 也必须同步覆盖，防止成员表里长期残留升级前的 Docker 内网 IP。
		if info.OSHostname != "" || len(info.LocalIPs) > 0 {
			m.LocalIPs = info.LocalIPs
		}
		m.LastSeen = time.Now()
		// verifiedMemberLocked 可能刚从空表恢复该成员（新建 Member），
		// 在解锁前同时完成占用表同步与事件快照，避免解锁后重加读锁。
		vaddrUpdated = d.claimVirtualIPsLocked()
		snapshot := cloneMember(*m)
		d.mu.Unlock()
		d.logVirtualIPConflicts(vaddrUpdated)
		d.emit(snapshot)
		return nil
	}
	d.mu.Unlock()
	return nil
}

// ---- 成员地址同步（PEX，0.5.58）----

const (
	// pexMaxMembers 单次握手携带的成员摘要条数上限。
	pexMaxMembers = 32
	// pexMaxAddrs 单条摘要携带的地址数上限。
	pexMaxAddrs = 4
	// pexMinInterval 同一对端两次 PEX 消化的最小间隔（防握手风暴放大）。
	// 出向握手本身有发现周期节流，这里主要拦入向侧的重复消化。
	pexMinInterval = 2 * time.Minute
)

// pexSnapshot 取本机成员表摘要（按 LastSeen 新鲜度优先，截断到上限）。
// 地址复用成员表里已清洗的值；不含自己。锁内快照、锁外构造。
func (d *Discovery) pexSnapshot() []memberHint {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]memberHint, 0, len(d.members))
	for _, m := range d.members {
		if m.PeerID == "" || len(m.Addrs) == 0 || m.LastSeen.IsZero() || time.Since(m.LastSeen) > d.memberTTL {
			continue
		}
		addrs := m.Addrs
		if len(addrs) > pexMaxAddrs {
			addrs = addrs[:pexMaxAddrs]
		}
		cp := make([]string, len(addrs))
		copy(cp, addrs)
		out = append(out, memberHint{PeerID: m.PeerID, Addrs: cp})
		if len(out) >= pexMaxMembers {
			break
		}
	}
	return out
}

// pexAllow 判断是否消化该对端本轮摘要（冷却已过才消化，但始终回包）。
// d.pexLast 记录每个对端最近一次消化时刻；同对端 2 分钟内重复摘要不重复消化。
func (d *Discovery) pexAllow(remote string, now time.Time) bool {
	d.pexMu.Lock()
	defer d.pexMu.Unlock()
	if t, ok := d.pexLast[remote]; ok && now.Sub(t) < pexMinInterval {
		return false
	}
	if len(d.pexLast) > 512 {
		for k, v := range d.pexLast {
			if now.Sub(v) > time.Hour {
				delete(d.pexLast, k)
			}
		}
	}
	d.pexLast[remote] = now
	return true
}

// applyMemberHints 消化对端带来的成员摘要：逐条走 addMember 的完整审批门
// （信任检查 / unfriend 墓碑 / 地址清洗 / peerstore / 建连确认）。摘要里的
// 节点若不可信，addMember 只做控制协作排队、不会建连——PEX 不产生
// 任何越权连接。
func (d *Discovery) applyMemberHints(hints []memberHint) {
	if len(hints) > pexMaxMembers {
		hints = hints[:pexMaxMembers]
	}
	if len(hints) == 0 {
		return
	}
	applied := 0
	for _, h := range hints {
		if len(h.Addrs) > pexMaxAddrs {
			h.Addrs = h.Addrs[:pexMaxAddrs]
		}
		id, err := peer.Decode(h.PeerID)
		if err != nil || id == d.host.ID() {
			continue
		}
		addrs := make([]ma.Multiaddr, 0, len(h.Addrs))
		for _, raw := range h.Addrs {
			if a, err := ma.NewMultiaddr(raw); err == nil {
				addrs = append(addrs, a)
			}
		}
		if d.addMember(id, addrs, "pex") {
			applied++
		}
	}
	if applied > 0 && !d.cfg.Quiet {
		d.logf("成员地址同步：从对端摘要新纳入 %d 个成员", applied)
	}
}

// infoPayload info 协议载荷。
// Rejected 非空表示本端拒绝了这次握手（未通过连接审批）——此时其余字段
// 一律留空，不向对方泄漏任何身份信息，只告知「你还没被同意」。
type infoPayload struct {
	ConnectRequest bool     `json:"connect_request,omitempty"` // 仅用户显式添加/重新申请时置位，后台重连不携带。
	Name           string   `json:"name"`
	Group          string   `json:"group"`
	OS             string   `json:"os"`
	Version        string   `json:"version,omitempty"`     // 程序版本（P2P 自更新用）
	Platform       string   `json:"platform,omitempty"`    // GOOS/GOARCH
	OSHostname     string   `json:"os_hostname,omitempty"` // 操作系统主机名（0.5.15 起）
	LocalIPs       []string `json:"local_ips,omitempty"`   // 本机非回环网卡 IP（0.5.15 起）
	Rejected       string   `json:"rejected,omitempty"`    // 非空 = 拒绝原因（连接审批）
	// Members 成员表摘要（0.5.58 起，成员地址同步 / PEX）：把本机已知
	// 同群成员的节点 ID 与地址分享给对端，解决「唯一种子一挂全网失联」
	// ——种子恢复前，先恢复的成员把其他成员的地址带给还没恢复的。
	// 只含 ID+地址（无名称/主机名等身份细节），接收方仍走完整审批门。
	Members     []memberHint `json:"members,omitempty"`
	VirtualIPv6 string       `json:"virtual_ipv6,omitempty"` // IPv6 ULA（旧节点省略）
}

// memberHint 成员地址同步的单条摘要。Addrs 已按 underlay 清洗（无回环/
// overlay/circuit），上限 pexMaxMembers 条、每条 pexMaxAddrs 个地址。
type memberHint struct {
	PeerID string   `json:"peer_id"`
	Addrs  []string `json:"addrs,omitempty"`
}

// rejectionNotApproved 拒绝原因常量（info 协议内传递）。
const rejectionNotApproved = "not_approved"

// rejectionUnfriended 拒绝原因常量：本机已主动删除过该节点（墓碑）。
// 对方收到后应把本机从它的地址簿/成员表同步删除——这使「删除好友」即使
// 在删除发生时对方离线，也能在下次通讯时自愈式地变成双向删除。
const rejectionUnfriended = "unfriended"

// handleInfo 入向信息交换。
// 注意顺序：先回写响应再结束——libp2p 流半关闭（CloseWrite）后写端已关，
// 提前 CloseWrite 会导致响应丢失（对端读 EOF）。
func (d *Discovery) handleInfo(s network.Stream) {
	defer s.Close()
	// 真实流截止时间：防止对端不回包时读取永久阻塞（历史读无超时）。
	_ = s.SetDeadline(infoStreamDeadline(context.Background()))
	var req infoPayload
	// 对端半关闭写端后校验完整 JSON；最多读取 64KiB+1，超限或尾随垃圾即 Reset。
	if err := decodeControlJSON(s, &req); err != nil {
		_ = s.Reset()
		return
	}
	if req.Group != GroupFingerprint(d.groupKey) {
		return
	}
	remote := s.Conn().RemotePeer()
	// 显式重新申请可在自动审批开启时恢复；普通后台握手不能越过删除保护。
	autoRestored := false
	if req.ConnectRequest && d.cfg.IsUnfriended != nil && d.cfg.IsUnfriended(remote.String()) && d.cfg.AutoReaccept != nil {
		autoRestored = d.cfg.AutoReaccept(remote.String(), nil, req.Name)
		if autoRestored {
			d.mu.Lock()
			delete(d.unfriendedAt, remote.String())
			d.mu.Unlock()
		}
	}
	// 墓碑优先（两阶段）：本机主动删除过对方时——
	//   首次握手：回明确的「unfriended」告知并标记已送达，它收到后自动把
	//   本机从它的列表同步删除（双向删除的离线自愈路径）；
	//   之后的握手：删除不是拉黑，落入下方审批门按未审批申请处理——对方
	//   会进入本机待审批列表，用户显式批准（ApprovePeer 清墓碑）即恢复。
	// 普通后台握手保留墓碑；显式申请可由上方自动审批恢复。
	if !autoRestored && d.cfg.IsUnfriended != nil && d.cfg.IsUnfriended(remote.String()) {
		notified := d.cfg.IsUnfriendedNotified != nil && d.cfg.IsUnfriendedNotified(remote.String())
		if !notified {
			if d.cfg.MarkUnfriendedNotified != nil {
				d.cfg.MarkUnfriendedNotified(remote.String())
			}
			d.logf("拒绝节点 %s 的握手：告知其本机已删除该好友（一次性告知）", remote.ShortString())
			_ = json.NewEncoder(s).Encode(infoPayload{
				Group:    GroupFingerprint(d.groupKey),
				Rejected: rejectionUnfriended,
			})
			return
		}
		d.logf("节点 %s 再次握手：删除已告知，按未审批申请处理（进入待审批）", remote.ShortString())
	}
	// 审批门：陌生节点一律不响应 info（不回写名称/版本/主机名，避免身份
	// 信息与网络拓扑泄漏），不进成员表、不进私有 DHT 路由表。
	// 但会明确回一个「未同意」标记——对端据此提示「等待对方同意」，
	// 而不是让用户面对一个沉默的 EOF 无从判断。
	// info 也用于后台重连、身份交换，并不等同于用户申请。
	// 只有显式申请标记才允许自动审批/写入待审批；缺失标记的旧节点
	// 同样按普通握手处理，宁可要求升级，也不能凭在线探测伪造申请。
	trusted := autoRestored
	pending := false
	if !trusted {
		if req.ConnectRequest {
			trusted, pending = d.trustPolicy(remote.String(), nil, req.Name)
		} else {
			trusted = d.trustPolicyPassive(remote.String(), nil, req.Name)
		}
	}
	if !trusted {
		if pending {
			d.logf("收到节点 %s 的显式连接申请（未审批，已记入待审批列表）", remote.ShortString())
		} else {
			d.logf("拒绝节点 %s 的普通握手（未信任，不产生连接申请）", remote.ShortString())
		}
		_ = json.NewEncoder(s).Encode(infoPayload{
			Group:    GroupFingerprint(d.groupKey),
			Rejected: rejectionNotApproved,
		})
		return
	}
	// 成员地址同步（PEX）：消化对端带来的成员摘要（冷却节流内），
	// 并在回包里带上本机成员表摘要——一次握手双向互换。
	if len(req.Members) > 0 && d.pexAllow(remote.String(), time.Now()) {
		go d.applyMemberHints(req.Members)
	}
	// 对端主动来握手：同样视为活跃成员，顺带补齐名称与活跃时间
	// （本端出向 connectAndIdentify 失败时也能从这里拿到名称）。
	//
	// 注意必须支持「新增」而不只是「更新」：典型场景是对端先把本机加为好友
	// 并主动拨入，而本机此前从未成功建连过对方（出向曾因未审批被拒、
	// 成员表里没有它）。若只更新已有条目，就会出现「对方已握手成功、
	// 本机成员表却始终为空」的假象。
	var addrs []ma.Multiaddr
	if conn := s.Conn(); conn != nil {
		addrs = p2pkit.CleanUnderlayAddrs([]ma.Multiaddr{conn.RemoteMultiaddr()})
	}
	// 信任检查后进锁写入；guard 拦下「检查已通过、写入未完成」期间收到
	// unfriend 通知的迟到握手（见 unfriendGuardTTL）。
	d.mu.Lock()
	m, ok := d.members[remote.String()]
	inserted := false
	if !ok {
		if d.unfriendGuardBlocked(remote.String()) {
			d.mu.Unlock()
			d.logf("忽略节点 %s 的迟到握手：删除好友通知刚处理过，不复活成员", remote.ShortString())
			return
		}
		inserted = true
		m = &Member{
			PeerID:         remote.String(),
			VirtualIP:      d.alignedVirtualIP(remote.String()),
			VirtualIPv6:    DeriveVirtualIPv6(d.groupKey, remote.String()),
			Source:         "inbound",
			Addrs:          toStrings(addrs),
			FirstSeen:      time.Now(),
			LastDiscovered: time.Now(),
		}
		d.members[remote.String()] = m
	}
	if req.Name != "" {
		m.Name = req.Name
	}
	if d.validVirtualIPv6(remote.String(), req.VirtualIPv6) {
		m.VirtualIPv6 = req.VirtualIPv6
	}
	m.Version = req.Version
	m.Platform = req.Platform
	m.OSHostname = req.OSHostname
	if req.OSHostname != "" || len(req.LocalIPs) > 0 {
		m.LocalIPs = req.LocalIPs
	}
	if len(addrs) > 0 {
		m.Addrs = toStrings(addrs)
	}
	m.LastSeen = time.Now()
	d.expiredMembers.verified(remote.String())
	var vaddrUpdated []string
	if inserted {
		// 新成员入表：同一临界区同步占位表并回写裁决结果。
		vaddrUpdated = d.claimVirtualIPsLocked()
	}
	snapshot := cloneMember(*m)
	d.mu.Unlock()
	d.logVirtualIPConflicts(vaddrUpdated)
	d.emit(snapshot)
	// 对端地址入 peerstore：后续建立隧道/直连要用（与成员表同步）。
	if len(addrs) > 0 {
		d.host.Peerstore().AddAddrs(remote, addrs, time.Hour)
	}
	// 入向握手同样顺手清一遍存量脏地址（老版本对端仍会写入回环/链路本地/
	// circuit，见 p2pkit.PrunePeerstoreAddrs）。
	p2pkit.PrunePeerstoreAddrs(d.host.Peerstore(), remote)
	if priv := d.dhtPrivate.Load(); priv != nil {
		_, _ = priv.RoutingTable().TryAddPeer(remote, false, false)
	}
	d.maybeRetirePublicDHT()
	if relayDirectConnection(d.host.Network(), remote) {
		d.queueControlMode(peer.AddrInfo{ID: remote, Addrs: d.host.Peerstore().Addrs(remote)}, false)
	}
	resp := infoPayload{
		Name:        d.cfg.Name,
		Group:       GroupFingerprint(d.groupKey),
		VirtualIPv6: d.selfIPv6,
		Version:     d.cfg.Version,
		Platform:    d.cfg.Platform,
		OSHostname:  d.cfg.OSHostname,
		LocalIPs:    d.cfg.LocalIPs,
		Members:     d.pexSnapshot(),
	}
	_ = json.NewEncoder(s).Encode(resp)
}

// connectRequestKey 仅沿显式连接调用传递，不存入后台调度器，避免重试误带申请标记。
type connectRequestKey struct{}

// fetchInfo 主动交换成员信息。
// 当到对端存在多条连接（如直连 + 老版本对端发起的入向私有中继连接）时，
// 按「直连优先 → 本端出向中继 → 对端入向中继」逐条尝试，避免单条会 Reset
// 入向流的连接长期饿死成员保活（导致 10 分钟后误回收）。
func (d *Discovery) fetchInfo(ctx context.Context, id peer.ID) (infoPayload, error) {
	protos := d.protoCandidates(d.protoInfo, d.protoInfoAlt)
	var conns []network.Conn
	if d.host != nil && d.host.Network() != nil {
		conns = orderedInfoConns(d.host.Network().ConnsToPeer(id))
	}
	if len(conns) == 0 {
		stream, err := d.host.NewStream(network.WithAllowLimitedConn(ctx, "member info over relay"), id, protos...)
		if err != nil {
			return infoPayload{}, err
		}
		return d.fetchInfoOnStream(ctx, id, stream)
	}
	var lastErr error
	for _, conn := range conns {
		if ctx.Err() != nil {
			return infoPayload{}, ctx.Err()
		}
		stream, err := openInfoStreamOnConn(ctx, conn, protos)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := d.fetchInfoOnStream(ctx, id, stream)
		if err == nil || errors.Is(err, ErrGroupMismatch) {
			return resp, err
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no healthy connection to %s", id.ShortString())
	}
	return infoPayload{}, lastErr
}

// orderedInfoConns 将到同一对端的活跃连接按 info 握手可靠性排序：
// 非受限直连 > 本端出向连接（必落对端 Swarm）> 对端入向受限连接（老版本 privateConn 可能 Reset）。
func orderedInfoConns(conns []network.Conn) []network.Conn {
	var direct, outLimited, inLimited []network.Conn
	for _, c := range conns {
		if c == nil || c.IsClosed() {
			continue
		}
		st := c.Stat()
		switch {
		case !st.Limited:
			direct = append(direct, c)
		case st.Direction == network.DirOutbound:
			outLimited = append(outLimited, c)
		default:
			inLimited = append(inLimited, c)
		}
	}
	out := make([]network.Conn, 0, len(direct)+len(outLimited)+len(inLimited))
	out = append(out, direct...)
	out = append(out, outLimited...)
	out = append(out, inLimited...)
	return out
}

// openInfoStreamOnConn 在指定连接上打开并显式协商 info 协议流。
func openInfoStreamOnConn(ctx context.Context, conn network.Conn, protos []libprotocol.ID) (network.Stream, error) {
	stream, err := conn.NewStream(network.WithAllowLimitedConn(ctx, "member info over relay"))
	if err != nil {
		return nil, err
	}
	_ = stream.SetDeadline(infoStreamDeadline(ctx))
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	selected, err := multistream.SelectOneOf(protos, stream)
	stop()
	if err != nil {
		_ = stream.Reset()
		return nil, fmt.Errorf("failed to negotiate protocol: %w", err)
	}
	if err := stream.SetProtocol(selected); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	return stream, nil
}

// fetchInfoOnStream 在已协商好协议的流上收发 infoPayload。
func (d *Discovery) fetchInfoOnStream(ctx context.Context, id peer.ID, stream network.Stream) (infoPayload, error) {
	// 真实流截止时间：携带更短 ctx 截止时取 ctx，否则用默认握手超时。
	_ = stream.SetDeadline(infoStreamDeadline(ctx))
	// 复用 bindControlIO（context.AfterFunc）监听取消并立即 Reset，避免手写监听 goroutine。
	defer bindControlIO(ctx, stream)()
	defer func() {
		if ctx.Err() != nil {
			_ = stream.Reset()
		} else {
			_ = stream.Close()
		}
	}()
	connectRequest, _ := ctx.Value(connectRequestKey{}).(bool)
	req := infoPayload{
		ConnectRequest: connectRequest,
		Name:           d.cfg.Name,
		Group:          GroupFingerprint(d.groupKey),
		VirtualIPv6:    d.selfIPv6,
		Version:        d.cfg.Version,
		Platform:       d.cfg.Platform,
		OSHostname:     d.cfg.OSHostname,
		LocalIPs:       d.cfg.LocalIPs,
		Members:        d.pexSnapshot(),
	}
	if err := json.NewEncoder(stream).Encode(req); err != nil {
		return infoPayload{}, err
	}
	_ = stream.CloseWrite()
	var resp infoPayload
	// 有界 JSON：截断到 64KiB，防止对端回超长响应占用流与内存。
	if err := decodeControlJSON(stream, &resp); err != nil {
		// 对端在群指纹校验失败时按防泄漏设计静默关流（不回任何身份字节），
		// 本端表现为协议已协商、但响应读到「干净 EOF」。把这一特征识别为
		// 「跨群拒绝」，上抛可判定的 ErrGroupMismatch，避免把裸 EOF 抛给用户。
		// 只能用干净的 io.EOF 判定：超长 JSON 被 LimitReader 截断时 json 返回
		// *json.SyntaxError("unexpected EOF")，那是「超限/畸形」，必须走下面的
		// Reset 分支终止半开流——绝不能用 strings.Contains(err, "EOF") 误判成
		// 跨群而跳过 Reset（历史 bug，见 TestInfoOverlimitResponse）。
		if errors.Is(err, io.EOF) {
			return infoPayload{}, ErrGroupMismatch
		}
		// 其他解码错误（超限/截断/非法）：Reset 终止，不留下半开流。
		_ = stream.Reset()
		return infoPayload{}, err
	}
	// 成员地址同步（PEX）：消化对端回包里的成员摘要（冷却节流内）。
	if len(resp.Members) > 0 && d.pexAllow(id.String(), time.Now()) {
		go d.applyMemberHints(resp.Members)
	}
	return resp, nil
}

// ---- 双向删除好友（unfriend 协议） ----

// unfriendPayload 删除好友通知载荷。Group 群指纹防止跨网误删（不同网络
// 密钥的节点即使端口暴露也拨不进这条协议——校验失败直接丢弃）。
type unfriendPayload struct {
	PeerID string `json:"peer_id"` // 发起删除方（显式携带，防伪造：与连接身份比对）
	Group  string `json:"group"`
}

// Forget 立即把某节点移出本机成员表并断开其连接（用户主动删除好友时调用），
// 不等 TTL 回收，避免删完仍显示在线、隧道仍可复用的错觉。
func (d *Discovery) Forget(peerID string) {
	id, err := peer.Decode(peerID)
	if err != nil {
		return
	}
	d.mu.Lock()
	delete(d.members, id.String())
	d.releaseVirtualIPsLocked()
	d.markUnfriendedLocked(id.String())
	d.mu.Unlock()
	for _, c := range d.host.Network().ConnsToPeer(id) {
		_ = c.Close()
	}
}

// NotifyUnfriend 主动通知对端「本机已把它删除好友」：对端在线时即时送达，
// 它收到后自动把本机从它的地址簿/成员表移除，实现双向删除。
// 对端离线时返回 error，调用方忽略即可——离线场景由下次握手的
// rejection=unfriended 自愈送达，不阻塞本机删除动作。
func (d *Discovery) NotifyUnfriend(ctx context.Context, peerID string) error {
	id, err := peer.Decode(peerID)
	if err != nil {
		return fmt.Errorf("节点 ID 格式非法: %w", err)
	}
	stream, err := d.host.NewStream(ctx, id, d.protoCandidates(d.protoUnfriend, d.protoUnfriendAlt)...)
	if err != nil {
		return fmt.Errorf("对端不在线或未连通: %w", err)
	}
	defer bindControlIO(ctx, stream)()
	if err = json.NewEncoder(stream).Encode(unfriendPayload{
		PeerID: d.host.ID().String(),
		Group:  GroupFingerprint(d.groupKey),
	}); err != nil {
		return err
	}
	_ = stream.CloseWrite()
	return nil
}

// handleUnfriend 入向删除好友通知：校验群指纹与发起方身份（载荷里的
// PeerID 必须与连接身份一致，防第三方冒名通知拆别人的好友关系），
// 然后回调上层做本机侧同步移除 + 断开与该节点的连接。
func (d *Discovery) handleUnfriend(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(10 * time.Second))
	var req unfriendPayload
	if err := decodeControlJSON(s, &req); err != nil {
		_ = s.Reset()
		return
	}
	if req.Group != GroupFingerprint(d.groupKey) {
		return // 跨网络误发/探测，静默丢弃
	}
	remote := s.Conn().RemotePeer()
	if req.PeerID != "" && req.PeerID != remote.String() {
		return // 显式伪造他人身份，丢弃
	}
	d.logf("收到节点 %s 的删除好友通知：本机将同步移除该节点", remote.ShortString())
	// 成员表立即移除（不等上层回调），再断开连接。
	// 复活防护必须与 delete 处于同一临界区（与 Forget 同一语义）：
	// OnUnfriendReceived 是异步回调，上层地址簿/信任翻转滞后——窗口期内
	// 对端的在途握手会在 handleInfo 里通过信任检查（回调尚未翻转），
	// 没有 guard 就会把刚删除的成员写回成员表（复活，「删了还在」）。
	d.mu.Lock()
	delete(d.members, remote.String())
	d.releaseVirtualIPsLocked()
	d.markUnfriendedLocked(remote.String())
	d.mu.Unlock()
	if d.cfg.OnUnfriendReceived != nil {
		go d.cfg.OnUnfriendReceived(remote.String())
	}
	for _, c := range d.host.Network().ConnsToPeer(remote) {
		_ = c.Close()
	}
}

// unfriendGuardTTL 收到删除好友通知后的「复活防护期」：期内该节点不得
// 重新进入成员表。只需覆盖「信任检查已通过、成员表写入还未发生」的
// 在途握手/发现窗口（握手超时与发现周期均为 30s 量级），取 5 分钟留足
// 余量。重新添加好友不受影响：guard 只拦「信任尚未恢复」的节点，用户
// 重新同意对方申请后 IsTrusted=true，写入正常放行。
const unfriendGuardTTL = 5 * time.Minute

// markUnfriendedLocked 在已持有 d.mu 写锁的前提下记录复活防护起点。
// 必须与 delete(d.members,…) 处于同一临界区：分开会在两者之间留出窗口，
// 在途握手恰好落在窗内就会把刚删除的成员写回成员表（复活）——
// 成员表只在删除时刻移除一次，复活后要等 TTL 回收，表现为「删了还在」。
// 顺带惰性清理过期项，防 map 无界增长（unfriend 频率低，量极小）。
func (d *Discovery) markUnfriendedLocked(peerID string) {
	if d.unfriendedAt == nil {
		d.unfriendedAt = make(map[string]time.Time)
	}
	now := time.Now()
	d.unfriendedAt[peerID] = now
	for pid, t := range d.unfriendedAt {
		if now.Sub(t) > unfriendGuardTTL {
			delete(d.unfriendedAt, pid)
		}
	}
}

// unfriendGuardBlocked 复活防护判定：防护期内（unfriendGuardTTL）收到过
// 删除好友通知的节点一律不得重新进入成员表——「删除前放行、删除后写入」
// 的迟到握手/发现记录，以及「信任检查时回调尚未翻转」的灰区握手全部
// 拦下。放行只能走显式恢复路径（RequestConnect 清除防护记录）。
// 须在持有 d.mu 时调用。
func (d *Discovery) unfriendGuardBlocked(peerID string) bool {
	t, banned := d.unfriendedAt[peerID]
	return banned && time.Since(t) < unfriendGuardTTL
}

// Resolve 实现 tunnel.GroupNetMap：按 IPv4 或 IPv6 虚拟地址解析成员。
// 若成员表中出现重复地址，拒绝路由，避免 map 遍历顺序决定流量去向。
func (d *Discovery) Resolve(virtualIP string) (netmapclient.Route, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var matched *Member
	for _, m := range d.members {
		if m.VirtualIP != virtualIP && (m.VirtualIPv6 == "" || m.VirtualIPv6 != virtualIP) {
			continue
		}
		if matched != nil {
			return netmapclient.Route{}, false
		}
		matched = m
	}
	if matched == nil {
		return netmapclient.Route{}, false
	}
	return netmapclient.Route{
		VirtualIP:   matched.VirtualIP,
		VirtualIPv6: matched.VirtualIPv6,
		PeerID:      matched.PeerID,
		Addrs:       append([]string(nil), matched.Addrs...),
	}, true
}

// Candidates 实现 tunnel.RelaySource 与 autorelay 候选来源：返回中继候选。
//
// 候选顺序与筛选规则见 relay.go 文件头——简言之：已验证种子优先，
// 其次成员表里「未超期 + 有可用地址」的节点；地址会剔掉 link-local 与
// /p2p-circuit；顺序稳定（同一输入必得同一输出），避免 autorelay 每次
// 对着不同的随机候选反复重试。
func (d *Discovery) Candidates(ctx context.Context, number int) ([]peer.AddrInfo, error) {
	if d.host == nil || number <= 0 {
		return nil, nil
	}
	if number > relayCandidatesMax {
		number = relayCandidatesMax
	}
	d.mu.RLock()
	out := d.collectRelayCandidates(ctx, number)
	d.mu.RUnlock()
	return out, nil
}

// providerKey rendezvous key 的 DHT 记录形式。
func (d *Discovery) providerKey() cid.Cid {
	sum := sha256.Sum256([]byte(RendezvousKey(d.groupKey)))
	mhash, _ := mh.Encode(sum[:], mh.SHA2_256)
	return cid.NewCidV1(cid.Raw, mhash)
}

// DHTRoutingPeers 私有 DHT 路由表里的其他节点 ID（不含本机）。
//
// 0.5.48 起私有 DHT 前缀全网共享（PrivateDHTPrefix），所有 lanet 节点维护
// 同一张路由表——因此这个列表天然覆盖**整个 lanet 私有 DHT 网络**：不同
// 网络密钥的节点、没加过好友的节点、只是被 DHT 路由过的节点都在里面。
//
// P2P 自更新用它做候选来源：用户要求「只要在 DHT 网络里发现有新版本就获取，
// 不一定需要加过好友、也不一定同网络密钥」。被动发现到的节点既不建连也不进
// 成员表（见 trustPolicyPassive 注释），只靠成员表永远发现不了它们。
//
// 只返回节点 ID，不返回地址：建流时由 libp2p 从路由表/DHT 自行解析地址。
// 纯本地内存读取，零网络开销。
func (d *Discovery) DHTRoutingPeers() []string {
	if d.host == nil {
		return nil
	}
	priv := d.dhtPrivate.Load()
	if priv == nil {
		return nil
	}
	rt := priv.RoutingTable()
	if rt == nil {
		return nil
	}
	self := d.host.ID()
	list := rt.ListPeers()
	out := make([]string, 0, len(list))
	for _, p := range list {
		if p == self {
			continue
		}
		out = append(out, p.String())
	}
	return out
}

func (d *Discovery) emit(m Member) {
	// 先快照再回调：回调内部可能再次 OnDiscovered（追加到切片），
	// 若在迭代中并发追加会 data race；快照隔离后回调可自由注册新回调。
	d.cbMu.RLock()
	cbs := make([]Discovered, len(d.onDiscovered))
	copy(cbs, d.onDiscovered)
	d.cbMu.RUnlock()
	for _, cb := range cbs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					d.logf("OnDiscovered 回调发生 panic: %v\n%s", r, debug.Stack())
				}
			}()
			cb(cloneMember(m))
		}()
	}
}

// Close 释放发现服务持有的长生命周期资源：私有/公共 DHT 与 mDNS（幂等）。
// 周期 Run 循环由调用方取消其 ctx 停止，本方法负责 Run 之外仍需显式关闭的
// 网络资源（DHT kad 协议流处理 / mDNS 监听），避免进程退出后端口与 goroutine
// 残留。重复/并发调用安全：closeOnce 保证资源只回收一次，不会双重关闭 DHT。
func (d *Discovery) Close() error {
	if d.serviceCancel != nil {
		d.serviceCancel()
	}
	if d.scheduler != nil {
		d.scheduler.close()
	}
	var firstErr error
	d.closeOnce.Do(func() {
		d.protocolMu.Lock()
		if d.host != nil {
			if d.protocolsStarted {
				for _, p := range []libprotocol.ID{d.protoControl, d.protoInfo, d.protoInfoAlt, d.protoUnfriend, d.protoUnfriendAlt} {
					if p != "" {
						d.host.RemoveStreamHandler(p)
					}
				}
			}
			d.seedMu.RLock()
			seedRegistered := d.seedHandlers
			d.seedMu.RUnlock()
			if seedRegistered {
				if d.protoSeedsGroup != "" {
					d.host.RemoveStreamHandler(d.protoSeedsGroup)
				}
				d.host.RemoveStreamHandler(ProtocolSeedsGlobal)
			}
		}
		d.protocolMu.Unlock()
		d.mu.Lock()
		// 加锁内置置 nil：与 retirePublicDHT / EnablePublicDHTRuntime 对
		// dhtPublic 的读写都在 d.mu 下，配合 closeOnce 杜绝重复关闭同一实例。
		priv := d.dhtPrivate.Load()
		pub := d.dhtPublic.Load()
		d.dhtPrivate.Store(nil)
		d.dhtPublic.Store(nil)
		d.closed = true
		d.mu.Unlock()

		if priv != nil {
			if err := priv.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if pub != nil {
			if err := pub.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if d.mdnsSvc != nil {
			d.mdnsSvc.Close()
		}
	})
	return firstErr
}

func (d *Discovery) logf(format string, args ...any) {
	if d.cfg.Quiet {
		return
	}
	log.Printf("[lanet-serverless] "+format, args...)
}

// mdnsNotifee mDNS 发现回调。
type mdnsNotifee struct{ d *Discovery }

func (n *mdnsNotifee) HandlePeerFound(pi peer.AddrInfo) {
	n.d.addMember(pi.ID, pi.Addrs, "mdns")
}

// parseBootstrap 解析引导地址：支持普通 multiaddr 与 /dnsaddr/（经 DNS TXT
// 记录解析出具体地址列表，含 /p2p 节点 ID，如官方公共 DHT）。
//
// 单条非法不致命：引导种子只是入网加速器，配置写错一条（拼错 multiaddr、
// dnsaddr 暂时解析不出、漏了 /p2p 节点 ID）不应拦住整个节点启动——历史
// 行为是直接返回错误导致节点起不来，只能手改配置文件才能恢复。现在坏条目
// 被跳过并记入 skipped（形如 "地址: 原因"），由调用方记日志；全部非法时
// 节点照常启动（退化为仅 mDNS / 运行期手动拨种子入网）。
func parseBootstrap(ctx context.Context, addrs []string) ([]peer.AddrInfo, []string) {
	out := make([]peer.AddrInfo, 0, len(addrs))
	var skipped []string
	for _, raw := range addrs {
		infos, err := parseOneBootstrap(ctx, raw)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: %v", raw, err))
			continue
		}
		out = append(out, infos...)
	}
	return out, skipped
}

// parseOneBootstrap 解析单条引导地址。返回解析出的 AddrInfo（dnsaddr 展开
// 后可能多条）；一条都没解析出来时返回原因。个别展开项缺 /p2p 组件时跳过
// 该项（保持旧版逐项容错），其余展开项正常返回。
func parseOneBootstrap(ctx context.Context, raw string) ([]peer.AddrInfo, error) {
	ma0, err := ma.NewMultiaddr(raw)
	if err != nil {
		return nil, fmt.Errorf("非法 multiaddr: %w", err)
	}
	resolved := []ma.Multiaddr{ma0}
	if _, isDNS := ma0.ValueForProtocol(ma.P_DNSADDR); isDNS == nil {
		rs, rerr := madns.DefaultResolver.Resolve(ctx, ma0)
		if rerr != nil {
			return nil, fmt.Errorf("dnsaddr 解析失败: %w", rerr)
		}
		if len(rs) == 0 {
			return nil, errors.New("dnsaddr 解析结果为空")
		}
		resolved = rs
	}
	out := make([]peer.AddrInfo, 0, len(resolved))
	var lastErr error
	for _, r := range resolved {
		ai, err := peer.AddrInfoFromP2pAddr(r)
		if err != nil || ai == nil {
			// 无 /p2p 组件的地址无法确定节点 ID：跳过该项继续看其余展开项。
			lastErr = errors.New("缺少 /p2p/<节点ID> 组件，无法确定对端身份")
			continue
		}
		out = append(out, *ai)
	}
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func parseBootstrapQuiet(ctx context.Context, addrs []string) []peer.AddrInfo {
	out, _ := parseBootstrap(ctx, addrs)
	return out
}

// mergeBootstrapPeers 将同一 PeerID 的多条引导地址合并为单个 AddrInfo 并去重，
// 保持首次出现顺序。避免同节点配了 TCP + QUIC 时在启动阶段重复建连与刷日志。
func mergeBootstrapPeers(infos []peer.AddrInfo) []peer.AddrInfo {
	if len(infos) <= 1 {
		return infos
	}
	out := make([]peer.AddrInfo, 0, len(infos))
	idxByID := make(map[peer.ID]int, len(infos))
	seenAddr := make(map[peer.ID]map[string]bool, len(infos))
	for _, ai := range infos {
		idx, ok := idxByID[ai.ID]
		if !ok {
			idx = len(out)
			idxByID[ai.ID] = idx
			seenAddr[ai.ID] = make(map[string]bool, len(ai.Addrs))
			out = append(out, peer.AddrInfo{ID: ai.ID})
		}
		for _, a := range ai.Addrs {
			if a == nil {
				continue
			}
			key := a.String()
			if seenAddr[ai.ID][key] {
				continue
			}
			seenAddr[ai.ID][key] = true
			out[idx].Addrs = append(out[idx].Addrs, a)
		}
	}
	return out
}

func toStrings(addrs []ma.Multiaddr) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.String())
	}
	return out
}
