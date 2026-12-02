// Package lanet 是 Lanet 群组制 P2P 虚拟局域网的 Go SDK。
//
// 宿主程序只需十几行代码即可作为一个节点加入群组网格，并与
// 同群组成员建立流式连接（直连优先、中继兜底，与内置 agent
// 的三段隧道策略一致）：
//
//	client, err := lanet.New(lanet.Config{
//		CTLURL:     "http://ctl.example.com:8600",
//		Name:       "my-service",
//		InviteCode: code, // 留空则创建新群组
//		GroupName:  "my-group",
//	})
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer client.Close()
//
//	// 接收入向流（可选）。
//	client.OnStream(func(stream lanet.Stream) {
//		defer stream.Close()
//		io.Copy(stream, stream) // echo 示例
//	})
//
//	// 按虚拟 IP 主动开流（可选）。
//	stream, viaRelay, err := client.Dial(ctx, "10.7.x.x")
//
//	client.Run(ctx) // 阻塞：周期刷新 NetMap / 通告地址 / 补充中继预约
//
// 浏览器/网页接入不走本包：网页 SDK 基于信令 + WebRTC（阶段 2）。
package lanet

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ayflying/pvn/pkg/firewall"
	"github.com/ayflying/pvn/pkg/invitecode"
	"github.com/ayflying/pvn/pkg/netmapclient"
	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/ayflying/pvn/pkg/peersdb"
	"github.com/ayflying/pvn/pkg/peersource"
	"github.com/ayflying/pvn/pkg/protocol"
	"github.com/ayflying/pvn/pkg/serverless"
	"github.com/ayflying/pvn/pkg/tundevice"
	"github.com/ayflying/pvn/pkg/tunnel"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
)

// Stream 是隧道流的对外视图：io.ReadWriteCloser + 链路信息。
type Stream interface {
	io.ReadWriteCloser
	// CloseWrite 半关闭写端：发送完毕必须调用，
	// 对端才能 ReadAll 判 EOF（Windows 语义尤其如此）。
	CloseWrite() error
	// Reset 强制中止流（异常场景，不等对端）。
	Reset() error
	// ViaRelay 本流是否经中继转发（false 即 P2P 直连）。
	ViaRelay() bool
	// Protocol 流上的协议 ID。
	Protocol() string
	// RemotePeer 对端 PeerID 文本。
	RemotePeer() string
}

// streamAdapter 把 libp2p network.Stream 适配为 SDK 的 Stream。
type streamAdapter struct {
	network.Stream
	viaRelay bool
}

func (s streamAdapter) CloseWrite() error { return s.Stream.CloseWrite() }
func (s streamAdapter) ViaRelay() bool    { return s.viaRelay }
func (s streamAdapter) Protocol() string  { return string(s.Stream.Protocol()) }

// RemotePeer 返回对端 PeerID 文本。
func (s streamAdapter) RemotePeer() string { return s.Stream.Conn().RemotePeer().String() }

// Handler 收到入向流时的回调。
type Handler func(stream Stream)

// 分发渠道常量（见 Config.Channel）：SDK 构建默认 ChannelSDK，
// 与官方发行版（ChannelOfficial）的网络互相隔离。
const (
	ChannelOfficial = serverless.ChannelOfficial
	ChannelSDK      = serverless.ChannelSDK
)

// Config SDK 配置。
type Config struct {
	// CTLURL 控制面地址（必填），如 http://127.0.0.1:8600。
	CTLURL string
	// Name 节点名称（必填）。
	Name string
	// OS 操作系统标识，留空取 runtime.GOOS。
	OS string
	// InviteCode 凭邀请码加入群组；留空则创建新群组。
	// 仅常规模式（CTLURL 非空）使用；Standalone 模式请改用 NetworkKey。
	InviteCode string
	// GroupName 创建模式下的群组名称（Join 模式忽略）。
	GroupName string
	// ListenAddrs 覆盖默认监听地址（默认 tcp/udp 全部随机端口）。
	ListenAddrs []string
	// Advertise 自定义对外地址（0.5.66，替换语义）：逗号分隔的 "IP:端口"
	// （同时展开 TCP 与 QUIC）或完整 multiaddr。设置后连接码、连接种子、
	// identify/DHT 对外通告都只使用这批地址，自动枚举的本机网卡地址不再
	// 对外出现。适用于 NAT/EIP、容器端口映射、多网卡噪音等「系统拿到的
	// 地址不可用」的场景。留空 = 自动枚举（原有行为）。
	// 端口必须与实际监听一致（默认随机端口时需配合 ListenAddrs 固定端口）。
	Advertise string
	// WebRTC 启用 webrtc-direct 传输层（默认开启），浏览器节点可直连本节点。
	WebRTC *bool
	// NetMapInterval 周期任务间隔，默认 15s。
	NetMapInterval time.Duration
	// MemberTTL Standalone 模式成员不活跃回收时限：超过该时长无任何
	// 真实通讯的成员从成员表移除，虚拟 IP 派生占用随之释放。
	// 默认 10 分钟，最小 2 分钟；0 = 默认。DHT 陈旧记录不会续命。
	MemberTTL time.Duration
	// Version 本程序版本号（ldflags 注入），随 info 协议上报给同网络成员，
	// 供 P2P 自更新统计全网版本分布。空 = 不上报。
	Version string
	// Platform 本程序平台，默认 runtime.GOOS+"/"+runtime.GOARCH。
	Platform string
	// DialTimeout 开流超时，默认 8s。
	DialTimeout time.Duration
	// Quiet 为 true 时不打日志。
	Quiet bool
	// Standalone 无服务器模式：不依赖 ctl/relay，经 DHT + mDNS 自动发现
	// 同网络成员组网。开启后 CTLURL 可留空；网络归属由 NetworkKey 决定
	// （留空 = 公共网络）。每个节点同时运行 DHT server 与 relay service
	// （客户端即服务端），公网可达成员自动成为网络内的引导与中继节点。
	Standalone bool
	// NetworkKey 仅 Standalone 模式生效：网络密钥。
	//   - 留空：使用「按本机身份（PeerID）派生」的专属默认网络——开箱即用，
	//     但默认自成一张网，不会与其他零配置节点同网（避免超大网络带来的
	//     发现流量与成员表膨胀）。要与他人互通须显式设置相同密钥。
	//   - 填写非空值（任意约定字符串）：加入指定网络，只有持相同密钥的节点
	//     能互相发现与连接（密钥经 SHA256 派生，不可反推）。
	// 注意：SDK 构建的程序与官方发行版程序默认互相隔离（渠道隔离），
	// 即使使用完全相同的 NetworkKey 也不在同一张网络内；如确需互通，
	// 将 Channel 显式设为与对方一致的渠道值（见 Channel 字段说明）。
	NetworkKey string
	// LegacyDefaultKey 迁移兼容开关（仅 Standalone 模式生效）：
	// 置 true 时「NetworkKey 留空」按历史公共网络密钥（lanet/public）处理，
	// 用于老部署升级后保持原有网络关系不失效。新部署不应设置此项。
	LegacyDefaultKey bool
	// LegacyProtocols 迁移兼容开关（仅 Standalone 模式生效，0.5.34 起）：
	// 0.5.34 起控制面协议（成员信息交换、删除好友通知、P2P 更新分发、
	// 私有 DHT、探测回显）的协议 ID 按群组密钥派生——不知道网络密钥的
	// 节点连协议都协商不上，跨群噪音（陌生握手、伪装待审批、公网扫描器
	// 拉取二进制）在传输层归零。置 true 退回历史固定协议 ID，用于与
	// 「未升级的老版本对端」重新互通（出向已自带固定 ID 兜底，一般无需开启）。
	LegacyProtocols bool
	// Channel 分发渠道（仅 Standalone 模式生效）：参与群组密钥派生，
	// 用于把不同分发途径的程序隔离在不同网络。留空默认 ChannelSDK
	// （第三方 SDK 构建与官方发行版互不相通）；官方发行版程序
	// 使用 ChannelOfficial。这是防止官方公共网络被 SDK 程序混入的
	// 软隔离边界：显式设置相同 Channel 值即可互通。
	Channel string
	// Bootstrap 仅 Standalone 模式生效：DHT 引导节点 multiaddr 列表。
	// 作为「私有 DHT 种子」——填任意已在网成员的 multiaddr 可加速入网
	// （每台节点都是种子）；填 DefaultBootstrap 且开启 EnablePublicDHT
	// 时作为公共引导。
	Bootstrap []string
	// EnablePublicDHT 启用公共 DHT 兜底（默认关闭）。公共 DHT 是全公网
	// 共享网络，挂上去会持续消耗上行流量（实测空载 ~4MB/分钟），故默认
	// 关闭、只用私有 DHT + mDNS 发现。跨网冷启动需保证首次通过种子节点
	// 或局域网入网；需要零配置跨网冷启动时再显式开启。
	EnablePublicDHT bool
	// PublicDHTTimeout 公共 DHT 临时引导的最长运行时长（0 = 默认 10 分钟）。
	// 超时无论是否发现同群成员都自动退出公共 DHT；找到同群成员则提前退出。
	PublicDHTTimeout time.Duration
	// LANForwards 局域网端口转发初始映射表：入向请求端口命中 Listen 时，
	// 转发到 Target（本机所在真实局域网内的设备地址，如 192.168.1.100:5000）。
	// 运行中可经 Web 控制台热更新；入向转发始终受防火墙约束（默认全拒绝）。
	LANForwards []LANForward
	// LANForwardMaxConns 单条转发监听器允许的最大并发活动连接；
	// 超出后新连接被直接拒绝（连接关闭），防止单端口被打爆拖垮节点。
	// 0 = 使用默认上限（见 fwdDefaultQuota）；设负数等同 0。
	LANForwardMaxConns int
	// ConsoleAddr 内置 Web 控制台监听地址，默认 127.0.0.1:8900
	// （仅本机可访问；端口被占用时自动向后尝试到 8910）；设为 "-" 关闭控制台。
	// 如需局域网/远程访问请显式设为 0.0.0.0:8900 并务必配合 ConsolePassword。
	ConsoleAddr string
	// ConsolePassword 控制台访问密码；非空时启用登录页 + 会话 Cookie（7 天有效），
	// 未登录访问全部跳转登录页，API 返回 401。空 = 无密码（默认，仅本机监听时安全）。
	ConsolePassword string
	// StateFile 控制台状态（防火墙规则 + 转发映射）持久化文件路径；
	// 空 = 仅内存，节点重启后回到 Config 初始值。
	StateFile string
	// ConsoleExtra 宿主程序向内置 Web 控制台追加的自定义路由。
	// key 为 Go 1.22 http.ServeMux 路由模式（如 "GET /api/node-config"），
	// value 为处理函数；与内置路由共存，路径冲突时启动报错。
	ConsoleExtra map[string]http.HandlerFunc
	// FirewallMode 防火墙初始模式：deny-all（默认，拒绝一切入向）/
	// allow-list（按 FirewallRules 放行）/ allow-all（全开）。
	// 统一管控三类入向暴露面：PortFWD 端口转发、TUN 虚拟网卡入向（IP 层）、
	// OnStream 应用流（协议 /pvn/tunnel/1.0.0 等）。
	// 运行中可经 Web 控制台或 SetFirewall 热更新。
	FirewallMode FirewallMode
	// FirewallRules 防火墙初始放行规则（allow-list 模式生效）。
	FirewallRules []FirewallRule
	// IdentityFile 节点身份密钥文件（Ed25519）。强烈建议配置（如 "node.key"）：
	// 未配置时每次启动随机生成身份，PeerID 与派生虚拟 IP 都会变化；
	// 配置后身份跨重启稳定，虚拟 IP 恒定，其他成员可始终按本节点名称连入。
	// 文件不存在时自动生成并写回（权限 0600）。
	IdentityFile string
	// Tun 创建 TUN 虚拟网卡，启用 IP 层互通：组内成员可通过虚拟 IP 直接
	// ping 本机、访问任意 TCP/UDP 端口（入向仍受防火墙约束）。
	// Windows 需管理员权限、Linux 需 /dev/net/tun + CAP_NET_ADMIN；
	// 创建失败时自动降级为仅应用层（Dial/PortFWD 不受影响），不阻断入网。
	Tun bool
	// TunCompression 控制 TUN 智能压缩（nil = 默认开启，false = 仅使用旧版 TUN 协议）。
	// 仅在 New 时读取，不影响应用流或传输层加密。
	TunCompression *bool
	// TunName TUN 网卡名，默认 "lanet"。
	TunName string
	// TunFD Android 外部 TUN：由宿主 VpnService 建立虚拟网卡后交出的文件
	// 描述符（>0 生效；需同时置 Tun=true）。置位时启用 IP 数据面，但**跳过**
	// NewNative 建卡与 ConfigureTUN 配地址/路由——这两件事已由
	// VpnService.Builder 在 Java 侧完成，Android 上重复配置会直接失败。
	// 桌面端（Windows/Linux/macOS）不支持，恒为 0。
	TunFD int
	// .lanet DNS 强制开启（无开关）：入网即启动内置 DNS 应答器，把
	// <成员名>.lanet 的 A 查询按成员表实时解析为虚拟 IP，成员重启换 IP
	// 时名字解析自动跟随。绑定 53 端口需要特权；启动失败仅记日志
	// （不影响组网，虚拟 IP 直连不受影响）。操作系统把 .lanet 查询路由到
	// 本服务的配置（Windows NRPT / macOS /etc/resolver）由宿主程序负责；
	// Windows 官方程序已自动注册 NRPT 规则。
	// LanetDNSAddr 覆盖 DNS 监听地址，默认 127.0.0.1:53。
	LanetDNSAddr string

	// ---- 连接审批（加好友式）与地址簿（仅 Standalone 模式生效）----

	// DBPath 地址簿与审批记录 SQLite 文件路径，默认 "lanet.db"
	// （空 = 用默认；设为 "-" 关闭持久化，仅内存运行）。
	// 保存内容：已知节点（含各自可用地址、连接成功次数）、待审批申请、
	// 信任白名单。有了本地地址簿，重复连接无需再走 DHT 查询。
	DBPath string
	// AutoAccept 自动同意连接审批（默认 false）。开启后陌生节点申请连接
	// 无需人工确认即自动信任——供无人值守的中央服务器/种子节点使用。
	// 普通客户端不建议开启（等于放弃了「加好友」这道安全边界）。
	AutoAccept bool
	// RequireApproval 是否要求连接审批（默认 true）。
	// true：只有已信任（用户同意过）的节点才能互连，陌生节点进待审批列表；
	// false：同网络密钥的节点可直接互连（旧版行为，兼容用）。
	RequireApproval *bool
	// RelayLimits 连接数、中继带宽与小时总流量防吸血配额（零值取安全默认）。
	RelayLimits p2pkit.RelayLimitsConfig
}

// LoadOrCreateIdentity 加载（或首次生成）Ed25519 节点身份密钥。
func LoadOrCreateIdentity(path string) (crypto.PrivKey, error) {
	if data, err := os.ReadFile(path); err == nil {
		return crypto.UnmarshalPrivateKey(data)
	}
	key, _, err := crypto.GenerateEd25519Key(cryptorand.Reader)
	if err != nil {
		return nil, fmt.Errorf("lanet: 生成节点身份: %w", err)
	}
	raw, err := crypto.MarshalPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("lanet: 序列化节点身份: %w", err)
	}
	// 父目录不存在时自动创建（自定义路径/文件夹移动后的新位置都覆盖）。
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("lanet: 创建身份文件目录 %s: %w", dir, err)
		}
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		return nil, fmt.Errorf("lanet: 写入身份文件 %s: %w", path, err)
	}
	return key, nil
}

// LANForward 一条局域网端口转发映射。
type LANForward struct {
	// Listen 转发端口（群内成员看到的端口）。
	Listen int `json:"listen"`
	// Target 真实目标地址 "IP:端口"（如 192.168.1.100:5000）。
	Target string `json:"target"`
}

// Client 一个已入网的 SDK 节点。
type Client struct {
	cfg        Config
	node       host.Host
	peerSource *peersource.Client
	netmapCli  *netmapclient.Client
	tunnelSvc  *tunnel.Service
	disc       *serverless.Discovery // Standalone 模式的本地发现服务

	peerID  string
	groupID string
	group   string
	myIP    string
	// myIPv6 控制面分配的虚拟 IPv6（常规模式）；Standalone 模式的 IPv6 由
	// 本地发现服务按（群密钥, PeerID）派生，不写这里。构造期（create/join）
	// 一次性写入，之后只读，因此无需加锁。
	myIPv6  string
	created bool // 是否为本 SDK 创建的群组

	handlers []Handler

	fw           *firewall.Firewall // 入向转发防火墙（默认 deny-all）
	fwMu         sync.RWMutex
	forwards     []LANForward     // 局域网转发映射表（热更新）
	statePath    string           // 状态持久化文件
	consoleSrv   *http.Server     // 内置 Web 控制台
	consoleURL   string           // 控制台实际访问地址（端口回退后）
	sessionToken string           // 控制台会话令牌（设置 ConsolePassword 后生成）
	loginLimiter loginRateLimiter // 控制台登录防爆破限流器

	lfReconcileMu sync.Mutex // 完整调和串行化；先于 fwMu/lfMu，Close 不获取此锁
	lfMu          sync.Mutex
	lfListeners   map[int]*fwdListener // 端口转发本地监听表（listen 端口 → 监听器）
	rootCtx       context.Context      // 节点生命周期 context（监听 goroutine 用）
	cancel        context.CancelFunc   // 取消 rootCtx：触发全部生命周期 goroutine 退出
	closeOnce     sync.Once            // Close 幂等保证
	ready         chan struct{}        // 构造完成后关闭，安全发布初始化字段

	tunMu     sync.Mutex
	tunDevice tundevice.Device  // TUN 虚拟网卡（cfg.Tun 且创建成功时非 nil）
	tunRouter *tundevice.Router // TUN 数据面路由器（非 nil 时 Tunnel 协议已由 TUN 接管）

	dns *serverless.DNSServer // .lanet DNS 应答器（启动成功时非 nil）

	// 地址簿指针在构造后不可变：异步协议回调可与 Close 并发读取。
	// Close 只关闭底层并发安全的 sql.DB；保留句柄让迟到访问返回关闭错误，
	// 不能置 nil，否则既产生数据竞争，也会误走「未启用地址簿」的放行路径。
	peers      *peersdb.DB        // Standalone 且 DBPath != "-" 时非 nil
	relayACL   *relayGroupACL     // 分层中继准入（支持运行期热切换全域打洞协助）
	relayGuard *p2pkit.RelayGuard // 中继防吸血守卫（支持运行期热更新带宽与小时配额）
}

// Info 节点入网后的身份信息。
type Info struct {
	PeerID      string `json:"peer_id"`
	GroupID     string `json:"group_id"`
	Group       string `json:"group"`
	VirtualIP   string `json:"virtual_ip"`
	VirtualIPv6 string `json:"virtual_ipv6,omitempty"`
	// Name 节点名称（Standalone 即配置名；常规模式为创建/加入时登记的名）。
	Name string `json:"name,omitempty"`
	// VirtualHost 本节点的虚拟地址（<规范化名>.lanet，组内重名自动带后缀）。
	VirtualHost string `json:"virtual_host,omitempty"`
	// Created 仅创建模式为 true（同时携带 InviteCode）。
	Created    bool   `json:"created,omitempty"`
	InviteCode string `json:"invite_code,omitempty"`
}

// New 创建节点并入网：
//   - 常规模式：CTLURL 必填；InviteCode 为空则创建新群组，否则凭码加入。
//   - Standalone 模式：CTLURL 留空；NetworkKey 留空 = 公共网络，
//     填写相同 NetworkKey 的节点组成私有网络，经 DHT + mDNS 自动发现。
func New(ctx context.Context, cfg Config) (c *Client, err error) {
	if cfg.Standalone && cfg.CTLURL != "" {
		return nil, fmt.Errorf("lanet: Standalone 模式不需要 CTLURL")
	}
	if !cfg.Standalone && cfg.CTLURL == "" {
		return nil, fmt.Errorf("lanet: CTLURL 为必填项（或开启 Standalone 无服务器模式）")
	}
	if cfg.Name == "" {
		return nil, fmt.Errorf("lanet: Name 为必填项")
	}
	if cfg.OS == "" {
		cfg.OS = defaultOS()
	}
	if cfg.NetMapInterval <= 0 {
		cfg.NetMapInterval = 15 * time.Second
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 8 * time.Second
	}
	// 自有生命周期 context：与调用方传入的 ctx 解耦——Close 通过 cancel
	// 统一退出全部 goroutine，调用方提前 cancel 我们也会跟着退出（双保险）。
	// 失败回滚：任何一步出错都走 defer 调 Close 释放已启动的子资源。
	// 本机设备信息（info 协议交换给同群成员，供对方控制台「详情」识别设备）：
	// 操作系统主机名 + 全部非回环网卡 IP。采集失败仅留空，不影响入网。
	localHostname, _ := os.Hostname()
	localIPs := collectLocalIPs()
	if cfg.Standalone {
		// 密钥留空会在 serverless.New 内归一化为默认公共网络密钥
		//（群身份与历史一致），此处仅做 InviteCode 兼容回退。
		if cfg.NetworkKey == "" {
			cfg.NetworkKey = cfg.InviteCode
		}
		// 渠道隔离：SDK 构建默认归属 sdk 渠道，与官方发行版网络互相隔离
		//（即使 NetworkKey 相同也不互通）。
		if cfg.Channel == "" {
			cfg.Channel = serverless.ChannelSDK
		}
	}

	// 节点对象 + 自有生命周期 context（在资源分配前创建，保证任何一步
	// 失败时 defer 回滚都能安全关闭已启动的子资源）。
	lifeCtx, cancel := context.WithCancel(ctx)
	c = &Client{cfg: cfg, rootCtx: lifeCtx, cancel: cancel, ready: make(chan struct{})}
	// 捕获实际实例：错误返回会把命名返回值 c 改成 nil。
	defer func(owned *Client) {
		if err != nil {
			_ = owned.Close()
		}
	}(c)

	// 1. libp2p Host。
	// 自定义对外地址必须在 NewHost 之前生效：AddrsFactory 在 host 构造时挂上，
	// 首次 identify / DHT announce 就按它对外通告，晚了会让首批对端学到
	// 自动枚举的地址。
	//
	// **无条件**设置（含空串）：advertiseOverride 是进程级状态，只在非空才
	// Set 会让同进程里第二个空 Advertise 的 Client 残留前一个的自定义地址
	//（审计矩阵第 9 条跨 Client 污染）。空串显式清除，后创建者生效。
	// 已知限制：同进程并存多个不同 Advertise 的 Client 仍互相覆盖（进程级
	// 单值），根治需把 advertise 下沉到 HostSpec 逐 host 隔离——发行版
	// pvn-node 单实例锁保证单 Client，此限制只影响 SDK 多 Client 集成。
	p2pkit.SetAdvertiseSpec(cfg.Advertise)
	if cfg.Advertise != "" {
		c.logf("自定义对外地址已启用（替换语义）：%s", cfg.Advertise)
	}
	listenAddrs := cfg.ListenAddrs
	if len(listenAddrs) == 0 {
		listenAddrs = defaultListenAddrs()
	}
	spec := p2pkit.HostSpec{
		UserAgent:   "lanet-sdk-go/1.1.0",
		ListenAddrs: listenAddrs,
		WebRTC:      cfg.WebRTC == nil || *cfg.WebRTC,
		RelayLimits: cfg.RelayLimits,
		OnRelayGuard: func(g *p2pkit.RelayGuard) {
			c.relayGuard = g
		},
	}
	if cfg.IdentityFile != "" {
		identity, idErr := LoadOrCreateIdentity(cfg.IdentityFile)
		if idErr != nil {
			return nil, idErr
		}
		spec.Identity = identity
	}
	var disc *serverless.Discovery
	groupRelayACL := &relayGroupACL{}
	c.relayACL = groupRelayACL
	if cfg.Standalone {
		spec.RelayACL = groupRelayACL
		// 无服务器：节点即服务端（无条件启动 hop 中继），打洞直连优先，
		// 成员表充当 relay 候选。
		spec.RelayServiceAlways = true
		spec.HolePunching = true
	} else {
		c.peerSource = peersource.NewClient(cfg.CTLURL)
		spec.RelaySource = c.peerSource.AutoRelayPeerSource()
	}
	node, err := p2pkit.NewHost(c.rootCtx, spec)
	if err != nil && p2pkit.HasIPv6Listen(spec.ListenAddrs) {
		// IPv6 监听失败不应拖垮整个节点：摘掉 IPv6 项重试一次，成功则按
		// 仅 IPv4 继续（记日志说明降级）。探测过「能监听」也可能因端口占用、
		// 宿主策略变化而失败，这层兜底保证「加了 IPv6 支持」不会变成
		// 「节点起不来」——这比多一条地址重要得多。
		// 若降级后仍失败，则上报**首次**错误：它更可能指向真正的根因。
		c.logf("IPv6 监听失败，回退为仅 IPv4 继续启动: %v", err)
		fallback := spec
		fallback.ListenAddrs = p2pkit.StripIPv6Listen(spec.ListenAddrs)
		if node2, err2 := p2pkit.NewHost(c.rootCtx, fallback); err2 == nil {
			node, err = node2, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("lanet: create host: %w", err)
	}
	c.node = node
	c.peerID = node.ID().String()
	c.logf("节点 PeerID=%s", c.peerID)

	// 2. 入网。
	if cfg.Standalone {
		// 地址簿 + 审批记录（SQLite，独立 lanet.db）：本地保存已知节点、
		// 待审批申请与信任白名单。DBPath 为 "-" 时关闭持久化（仅内存）。
		if db, dbErr := c.openPeersDB(c.rootCtx); dbErr != nil {
			c.logf("地址簿打开失败（连接审批降级为内存态）: %v", dbErr)
		} else {
			c.peers = db
			// 启动瞬间即对齐全域协助开关与既有好友的连接保护，不等异步种子接线延迟。
			if s, serr := readSeedSettings(c.rootCtx, db); serr == nil {
				groupRelayACL.SetGlobalAssist(s.GlobalEnabled)
			}
			c.protectTrustedPeersFromDB(c.rootCtx)
		}
		disc, err = serverless.New(c.rootCtx, node, serverless.Config{
			NetworkKey:             cfg.NetworkKey,
			LegacyDefaultKey:       cfg.LegacyDefaultKey,
			LegacyProtocols:        cfg.LegacyProtocols,
			Channel:                cfg.Channel,
			Name:                   cfg.Name,
			Bootstrap:              cfg.Bootstrap,
			EnablePublicFallback:   cfg.EnablePublicDHT,
			PublicDHTTimeout:       cfg.PublicDHTTimeout,
			EnableMDNS:             true,
			Interval:               cfg.NetMapInterval,
			MemberTTL:              cfg.MemberTTL,
			Version:                cfg.Version,
			Platform:               cfg.Platform,
			OSHostname:             localHostname,
			LocalIPs:               localIPs,
			Quiet:                  cfg.Quiet,
			IsTrusted:              c.isTrustedPeer,
			AutoAccept:             c.maybeAutoAccept,
			AutoReaccept:           c.maybeAutoReaccept,
			OnPending:              c.onPendingRequest,
			HasKnownPeers:          c.hasKnownPeers,
			IsUnfriended:           c.isUnfriendedPeer,
			IsUnfriendedNotified:   c.isUnfriendedNotifiedPeer,
			MarkUnfriendedNotified: c.markUnfriendedNotifiedPeer,
			OnUnfriendReceived:     c.onUnfriendReceived,
		})
		if err == nil {
			groupRelayACL.discovery.Store(disc)
			disc.OnDiscovered(c.persistVerifiedMember)
			err = disc.Start(c.rootCtx)
		}
		if err != nil {
			return nil, err
		}
		c.disc = disc
		c.groupID = "standalone"
		c.group = "standalone-" + serverless.GroupFingerprint(disc.GroupKey())
		c.myIP = disc.SelfVirtualIP()
		c.created = true
		keyLabel := cfg.NetworkKey
		if keyLabel == "" {
			keyLabel = "本机专属默认网络"
		}
		c.logf("无服务器模式入网：虚拟 IPv4=%s，虚拟 IPv6=%s，网络密钥=%s", c.myIP, disc.SelfVirtualIPv6(), keyLabel)
		if c.requireApproval() {
			mode := "需要用户同意"
			if cfg.AutoAccept {
				mode = "自动同意（无人值守）"
			}
			c.logf("连接审批：开启（%s）；其他节点需先在控制台添加本机节点 ID 才能互通", mode)
		}
	} else {
		c.netmapCli = netmapclient.NewClient(cfg.CTLURL, c.peerID)
		if cfg.InviteCode == "" {
			if err = c.createGroup(c.rootCtx); err != nil {
				return nil, err
			}
		} else {
			if err = c.joinGroup(c.rootCtx); err != nil {
				return nil, err
			}
		}
		// 首次 NetMap 校准：创建/加入响应里没带 IPv6（控制面版本较旧或该字段
		// 只在 netmap 上）时，从成员表里补上自身的 IPv6。不补的话整段 IPv6
		// 数据面会静默失效——TUN 不配 v6 地址、也不写成员 v6 路由。
		if c.myIPv6 == "" {
			if _, err := c.netmapCli.Refresh(c.rootCtx); err != nil {
				c.logf("首次刷新 NetMap 失败（IPv4 入网不受影响，运行期会周期重试）: %v", err)
			} else if own := c.ownIPv6FromNetMap(); own != "" {
				c.myIPv6 = own
				c.logf("已从 NetMap 采用控制面分配的虚拟 IPv6：%s", own)
			}
		}
	}

	// 3. 隧道服务（standalone 用本地发现实现 NetMap/中继候选接口）。
	if cfg.Standalone {
		c.tunnelSvc = tunnel.New(node, disc, disc)
	} else {
		c.tunnelSvc = tunnel.New(node, c.netmapCli, c.peerSource)
	}
	// 4. 统一入向防火墙（默认 deny-all）：管控 PortFWD / TUN 入向 /
	// OnStream 应用流三类暴露面 + 局域网映射表。
	c.fw = firewall.New()
	c.fw.Set(cfg.FirewallMode, cfg.FirewallRules)
	c.forwards = append([]LANForward(nil), cfg.LANForwards...)
	c.statePath = cfg.StateFile
	c.lfListeners = make(map[int]*fwdListener)
	c.loadState()
	c.enablePortFWD()
	// 4.4 端口转发本地监听：转发表里的端口在虚拟 IP 上真实监听并代理到
	// 目标——容器节点只有虚拟 IP 可达时（TUN 数据面），没有监听的端口
	// 会被内核 RST，表现为「ping 得通但服务连不上」。
	c.startListenForwards(c.rootCtx)
	// 4.5 TUN 虚拟网卡（IP 层互通，可选）：放在防火墙初始化之后，
	// Router 的入向 IP 包判定复用同一套防火墙规则。
	if cfg.Tun {
		c.startTUN(c.rootCtx)
	}
	// 4.6 .lanet DNS 应答器（可选）：把成员名域名解析交给操作系统，
	// `ping <成员名>.lanet` 可直接用。成员表实时读取，IP 变化自动跟随。
	// .lanet DNS 强制开启：入网即启动内置应答器（默认 127.0.0.1:53）。
	c.startDNS(c.rootCtx, cfg.LanetDNSAddr)
	// 5. 内置 Web 控制台。
	if err = c.startConsole(); err != nil {
		return nil, err
	}
	close(c.ready)
	return c, nil
}

// startDNS 启动 .lanet DNS 应答器（默认 127.0.0.1:53）。失败仅记日志降级——
// DNS 不可用不影响组网，虚拟 IP 直连始终可用。
func (c *Client) startDNS(ctx context.Context, addr string) {
	d := serverless.NewDNSServer(c.memberRefs)
	listen := addr
	if listen == "" {
		listen = "127.0.0.1:53"
	}
	go func() {
		if err := d.ListenAndServeAddr(ctx, listen); err != nil {
			c.logf(".lanet DNS 服务启动失败（虚拟 IP 直连不受影响；ping <成员名>.lanet 不可用）: %v", err)
			return
		}
		c.logf(".lanet DNS 服务已退出")
	}()
	c.dns = d
}

// memberRefs 当前成员表快照（DNS 解析与 selfHostname 同源同规则）。
func (c *Client) memberRefs() []serverless.MemberRef {
	var members []serverless.MemberRef
	if c.disc != nil {
		for _, m := range c.disc.Peers() {
			members = append(members, serverless.MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
		}
	} else if c.netmapCli != nil {
		for _, m := range c.netmapCli.Current().Members {
			members = append(members, serverless.MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
		}
	}
	return members
}

// defaultListenAddrs 默认监听地址：IPv4 上开 tcp + ws（浏览器可直连）+ quic，
// 若本机支持监听 IPv6 再补一组 IPv6 监听。webrtc-direct 由 WebRTC 选项追加。
//
// 为什么要 IPv6：跨网场景下双方若都有公网 IPv6 即可直连，不需要 VPS 中继
// 也不需要打洞——是成功率与延迟都最好的路径。此前只绑 /ip4/0.0.0.0，本机
// 已拿到的公网 IPv6 完全没被利用（实测本机同时有 2408:824e::/32 段的公网
// 地址，而分享出去的连接种子里一条 IPv6 都没有，跨网只能绕中继）。
// 探测不支持（系统禁用 IPv6、容器网络限制等）则不加，保持仅 IPv4 的历史行为。
//
// 监听 /ip6/::/... 而非具体地址：libp2p 会把通配地址展开为本机所有 IPv6
// 网卡地址，网卡变动（插网线、连 VPN）无需改配置。
func defaultListenAddrs() []string {
	addrs := []string{
		"/ip4/0.0.0.0/tcp/0",
		"/ip4/0.0.0.0/tcp/0/ws",
		"/ip4/0.0.0.0/udp/0/quic-v1",
	}
	if p2pkit.IPv6ListenAvailable() {
		addrs = append(addrs,
			"/ip6/::/tcp/0",
			"/ip6/::/udp/0/quic-v1",
		)
	}
	return addrs
}

// selfVirtualIPv6 本节点的虚拟 IPv6：
//   - Standalone：由本地发现服务按（群密钥, PeerID）派生，不依赖控制面；
//   - 常规模式：用控制面分配的地址（控制面按群组 /64 与 IPv4 主机号分配）。
//
// 控制面没返回地址时（旧版控制面，或成员 IPv6 尚未分配）返回空串：此时不配
// TUN 的 IPv6、也不写成员 IPv6 路由，行为与只有 IPv4 的旧版本完全一致。
func (c *Client) selfVirtualIPv6() string {
	if c.disc != nil {
		return c.disc.SelfVirtualIPv6()
	}
	return c.myIPv6
}

// ownIPv6FromNetMap 从当前 NetMap 快照里取本节点的虚拟 IPv6（控制面模式用）。
func (c *Client) ownIPv6FromNetMap() string {
	if c.netmapCli == nil {
		return ""
	}
	for _, m := range c.netmapCli.Current().Members {
		if m.PeerID == c.peerID {
			return m.VirtualIPv6
		}
	}
	return ""
}

// Info 返回节点身份信息。
func (c *Client) Info() Info {
	return Info{
		PeerID: c.peerID, GroupID: c.groupID, Group: c.group,
		VirtualIP:   c.myIP,
		VirtualIPv6: c.selfVirtualIPv6(),
		Name:        c.cfg.Name,
		VirtualHost: c.selfHostname(),
		Created:     c.created,
		InviteCode:  c.cfg.InviteCode,
	}
}

// SeedAddrs 本节点的连接种子：可分享给同群成员作为引导地址的 multiaddr
// 列表（已剔除回环、未指定与 TUN overlay 地址，均带 /p2p/<ID> 后缀）。
// 对端把它填入 Bootstrap（或 Web 控制台「连接种子」）即可不经任何公共 DHT
// 直接入网。同群成员在控制台填入后重启生效；家庭宽带 IP 变化后需重新复制分享。
//
// 覆盖本机**全部网卡**，即「每块网卡 × 每种传输」各一条，并按可达性排序：
// 公网 IPv6 → 私有 IPv4 → 公网 IPv4 → ULA IPv6 → 链路本地。两点值得说明：
//   - 顺序有实际意义：拨号侧逐个尝试且共享总超时预算（见 serverless.DialSeed
//     的 15 秒），排在前面却不可达的地址会先把预算吃掉。
//   - 同一块网卡的多个地址会被折叠（见 p2pkit.CollapseRedundant）：Windows
//     隐私扩展地址会让同一 IPv6 前缀下出现七八个地址、同一端口重复七八遍，
//     它们走的是同一条链路，留着只会挤占名额。
func (c *Client) SeedAddrs() []string {
	addrs := p2pkit.ShareableAddrs(c.node.Addrs())
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.String()+"/p2p/"+c.peerID)
	}
	return out
}

// SystemShareHostPorts 返回「系统自动枚举」的分享地址（IP:端口 摘要，去重，
// 至多 8 条）。
//
// 刻意绕开 ShareableAddrs 的自定义替换（走 AutoShareableAddrs）：它是节点
// 配置页「对外地址」输入框的默认填充值与「恢复默认」的来源——哪怕自定义
// 已生效，用户也需要看到系统本来会分享什么，才能决定保留自定义还是还原。
//
// 输入源必须是 Network().ListenAddresses()（原始监听地址）而非 node.Addrs()：
// 后者经过 announceAddrs/AddrsFactory，custom 生效时它返回的就是自定义地址，
// 再怎么走 AutoShareableAddrs 也还原不出系统地址（审计矩阵第 10 条）。
// ListenAddresses 绕过 factory，才是「系统拿到的」的真正源头。
//
// 还要先 ExpandWildcardAddrs：测试与实际监听常绑定 /ip4/0.0.0.0/tcp/N，
// 这是 unspecified 地址，会被可达性排序剔除，不展开成具体网卡地址就会得到空列表。
func (c *Client) SystemShareHostPorts() []string {
	addrs := p2pkit.AutoShareableAddrs(p2pkit.ExpandWildcardAddrs(c.node.Network().ListenAddresses()))
	out := make([]string, 0, 8)
	seen := make(map[string]bool, 8)
	for _, a := range addrs {
		if len(out) >= 8 {
			break
		}
		hp, _, ok := p2pkit.DialableHostPort(a)
		if !ok || seen[hp] {
			continue
		}
		seen[hp] = true
		out = append(out, hp)
	}
	return out
}

// InviteCode 本节点的连接码：把「节点 ID + 直拨地址」合并成一串短字符串
// （lanet://<ID>@ip1:port1,ip2:port2,…），用户复制粘贴一串即可完成连接。
//
// 携带**多个地址**：一台机器常有多块网卡（物理网卡、公网 IPv6、VPN、
// 虚拟网卡），究竟哪条路能从对端到达、只有试过才知道。早先只取首个可用地址，
// 等于把成功率押在随机选中的那一块网卡上——实测本机首个地址恰是 ZeroTier
// 虚拟网卡的 10.70.38.92，对端若在同一物理局域网反而连不上。
// 现在按可达性排序后为每块网卡取一个代表端口，最多 invitecode.MaxAddrs 个；
// 无可用地址时回退仅身份形式 lanet://<ID>（对端识别后自动退回按 ID 查找）。
// 连接码与连接种子语义等价，但更短、可读、不易复制出错。
func (c *Client) InviteCode() string {
	if c.peerID == "" {
		return ""
	}
	return invitecode.EncodeList(c.peerID, c.inviteHostPorts())
}

// inviteHostPorts 按可达性顺序为每块网卡挑一个代表「IP:端口」。
func (c *Client) inviteHostPorts() []string {
	return pickInviteHostPorts(p2pkit.ShareableAddrs(c.node.Addrs()))
}

// pickInviteHostPorts 从（已按可达性排序的）地址列表中，为每块网卡挑一个
// 代表「IP:端口」。纯函数，便于单测覆盖挑选与去重规则。
//
// 同一块网卡只取一个端口：对端拿到后会据它同时展开 TCP 与 QUIC 两条地址，
// 若把该网卡的 TCP 端口与 QUIC 端口都塞进连接码，反而会拼出「TCP 端口配
// QUIC 传输」这类拨不通的组合，白白占用拨号预算。优先裸 TCP（国内网络
// 普遍比 UDP 更易通过），该网卡没有裸 TCP 监听时才退回 QUIC 端口。
// /ws、/webrtc-direct 这类需要额外协议协商的端口会被跳过（见
// p2pkit.DialableHostPort）。
func pickInviteHostPorts(addrs []ma.Multiaddr) []string {
	type ports struct{ tcp, quic string }
	byIP := make(map[string]*ports, 4)
	var order []string
	for _, a := range addrs {
		hp, transport, ok := p2pkit.DialableHostPort(a)
		if !ok {
			continue
		}
		ip, ok := p2pkit.AddrIP(a)
		if !ok {
			continue
		}
		key := ip.String()
		p, seen := byIP[key]
		if !seen {
			p = &ports{}
			byIP[key] = p
			order = append(order, key) // order 保持传入的可达性顺序
		}
		if transport == "tcp" {
			if p.tcp == "" {
				p.tcp = hp
			}
		} else if p.quic == "" {
			p.quic = hp
		}
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		p := byIP[key]
		hp := p.tcp
		if hp == "" {
			hp = p.quic
		}
		if hp == "" {
			continue
		}
		out = append(out, hp)
		if len(out) >= invitecode.MaxAddrs {
			break
		}
	}
	return out
}

// PublicDHTStatus 公共 DHT 临时引导的运行状态（仅 Standalone 模式有值）。
func (c *Client) PublicDHTStatus() (serverless.PublicDHTState, bool) {
	if c.disc == nil {
		return serverless.PublicDHTState{}, false
	}
	return c.disc.PublicDHTState(), true
}

// ConnectSeed 立即按连接种子直连一个同群节点（运行时生效，无需重启）。
// seed 为对方在控制台「成员」页复制的连接种子（multiaddr，需带 /p2p/<ID>），
// 可一次传入多个地址（逗号/换行分隔），逐个尝试。连通并确认同群后，
// 对方会注入本机私有 DHT 路由表，后续发现不再依赖公共 DHT。
// 仅 Standalone（无服务器）模式支持。
func (c *Client) ConnectSeed(seed string) (string, error) {
	if c.disc == nil {
		return "", fmt.Errorf("仅 Standalone（无服务器）模式支持连接种子")
	}
	addrs := []string{}
	for _, part := range strings.FieldsFunc(seed, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t' || r == ';'
	}) {
		if p := strings.TrimSpace(part); p != "" {
			addrs = append(addrs, p)
		}
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("请填写对方的连接种子")
	}
	ctx := c.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	// 先完整校验输入，避免后续地址非法或指向本机时，已为前面的目标授予信任。
	infos := make([]peer.AddrInfo, 0, len(addrs))
	for _, addr := range addrs {
		maddr, err := ma.NewMultiaddr(addr)
		if err != nil {
			return "", fmt.Errorf("连接种子非法: %w", err)
		}
		ai, err := peer.AddrInfoFromP2pAddr(maddr)
		if err != nil || len(ai.Addrs) == 0 {
			return "", fmt.Errorf("连接种子非法：需要带 /p2p/<ID> 的完整节点地址: %s", addr)
		}
		if ai.ID.String() == c.peerID {
			return "", fmt.Errorf("连接种子指向本机，无需连接")
		}
		infos = append(infos, *ai)
	}
	// 连接种子是用户主动添加：本地先授权，对方是否接受仍由其审批策略决定。
	// 不借用 auto_accept，否则出向握手会绕过真实申请的边界。
	for _, ai := range infos {
		peerAddrs := make([]string, 0, len(ai.Addrs))
		for _, addr := range ai.Addrs {
			peerAddrs = append(peerAddrs, addr.String())
		}
		if err := c.restorePeer(ctx, ai.ID.String(), peerAddrs); err != nil {
			return "", fmt.Errorf("记录并信任连接种子失败: %w", err)
		}
	}
	// 终局语义错误（跨群/未审批/已删好友）翻译成可读文案，
	// 不再让「信息交换失败: EOF」这类裸错误直达用户。
	id, err := c.disc.DialSeed(ctx, addrs)
	return id, friendlyDialErr(err)
}

// SetPublicDHT 运行时开启/关闭公共 DHT 临时引导（控制台开关，立即生效）。
// 仅 Standalone（无服务器）模式支持。开启后受临时引导时长约束：连上同群
// 成员立即退出，超时未连上也退出；不改动配置文件（下次启动由配置决定）。
func (c *Client) SetPublicDHT(enable bool) error {
	if c.disc == nil {
		return fmt.Errorf("仅 Standalone（无服务器）模式支持公共 DHT 开关")
	}
	if !enable {
		c.disc.DisablePublicDHTRuntime("手动关闭（控制台开关）")
		return nil
	}
	ctx := c.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return c.disc.EnablePublicDHTRuntime(ctx)
}

// selfHostname 本节点的虚拟地址：把自己并入当前成员表后按同一规则推导，
// 保证与远端节点计算出的本节点地址一致（组内重名时自动带 -xxxx 后缀）。
func (c *Client) selfHostname() string {
	if c.cfg.Name == "" {
		return ""
	}
	refs := []serverless.MemberRef{{PeerID: c.peerID, Name: c.cfg.Name, VirtualIP: c.myIP, VirtualIPv6: c.selfVirtualIPv6()}}
	if c.disc != nil {
		for _, m := range c.disc.Peers() {
			refs = append(refs, serverless.MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
		}
	} else if c.netmapCli != nil {
		for _, m := range c.netmapCli.Current().Members {
			refs = append(refs, serverless.MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
		}
	}
	hosts := serverless.Hostnames(refs)
	if label := hosts[c.peerID]; label != "" {
		return label + "." + serverless.VirtualDomain
	}
	return ""
}

// OnStream 注册入向流处理器（协议 Tunnel）。可注册多个，按序调用。
//
// 注意：TUN 虚拟网卡创建成功时，/pvn/tunnel/1.0.0 协议已被 SDK 接管为
// IP 层数据面（入向流写回 TUN 网卡，承载 ping / TCP / UDP 等全部流量），
// 本方法注册的处理器在该协议上不再被调用——否则会与 TUN 数据面互相抢流
// （历史上 pvn-node 的 echo handler 曾因此吞掉全部入向 IP 包导致
// ping 双向 100% 丢包）。应用层入向流请用 DialProtocol 配自定义协议。
// TUN 未启用或创建失败（如 Windows 非管理员）时，行为与从前一致。
func (c *Client) OnStream(handler Handler) {
	c.handlers = append(c.handlers, handler)
	if c.tunActive() {
		c.logf("OnStream 已忽略：TUN 虚拟网卡已接管 /pvn/tunnel/1.0.0（IP 数据面），应用流处理器不再作用于该协议")
		return
	}
	if len(c.handlers) == 1 {
		c.node.SetStreamHandler(protocol.Tunnel, c.handleInbound)
	}
}

// tunActive TUN 数据面是否已激活（创建成功且已接管 Tunnel 协议）。
func (c *Client) tunActive() bool {
	c.tunMu.Lock()
	defer c.tunMu.Unlock()
	return c.tunRouter != nil
}

// resolveVirtualIP 虚拟地址解析：目标可以是虚拟 IP、
// <成员名>.lanet 完整虚拟地址、短名或原始成员名（详见 serverless.ResolveTarget）。
// 解析基于实时成员表——成员重启后虚拟 IP 变化不影响按名字连入。
func (c *Client) resolveVirtualIP(target string) (string, error) {
	m, err := c.resolveMember(target)
	if err != nil {
		return "", err
	}
	return memberVirtualAddress(target, m), nil
}

func memberVirtualAddress(target string, member serverless.MemberRef) string {
	// IP 字面量保留用户选择的地址族；名称目标仍兼容默认走 IPv4。
	if ip, err := netip.ParseAddr(strings.TrimSpace(target)); err == nil && ip.Is6() {
		if member.VirtualIPv6 == "" {
			return ""
		}
		return member.VirtualIPv6
	}
	return member.VirtualIP
}

// resolveMember 把连接目标解析为成员（serverless.ResolveTarget 的两种入网模式适配）。
func (c *Client) resolveMember(target string) (serverless.MemberRef, error) {
	var members []serverless.MemberRef
	if c.disc != nil {
		for _, m := range c.disc.Peers() {
			members = append(members, serverless.MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
		}
	} else if c.netmapCli != nil {
		for _, m := range c.netmapCli.Current().Members {
			members = append(members, serverless.MemberRef{PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6})
		}
	}
	return serverless.ResolveTarget(members, target)
}

// Dial 按虚拟 IP 打开到对端的隧道流（直连优先，中继兜底）。
// 目标也支持虚拟域名（成员名称，见 resolveVirtualIP）。
// 返回流与是否经中继。用完必须 Close；发送完毕建议 CloseWrite。
func (c *Client) Dial(ctx context.Context, virtualIP string) (Stream, bool, error) {
	virtualIP, err := c.resolveVirtualIP(virtualIP)
	if err != nil {
		return nil, false, err
	}
	raw, viaRelay, err := c.tunnelSvc.OpenStreamToVirtualIP(ctx, virtualIP)
	if err != nil {
		return nil, false, err
	}
	return streamAdapter{Stream: raw, viaRelay: viaRelay}, viaRelay, nil
}

// DialProtocol 同 Dial，但指定应用层协议 ID（对端需已注册该协议处理器）。
// 用于自定义应用协议（如网关、端口转发之外的扩展场景）。目标支持虚拟域名。
func (c *Client) DialProtocol(ctx context.Context, virtualIP string, protoID string) (Stream, bool, error) {
	virtualIP, err := c.resolveVirtualIP(virtualIP)
	if err != nil {
		return nil, false, err
	}
	raw, viaRelay, err := c.tunnelSvc.OpenStreamToVirtualIPProtocol(ctx, virtualIP, libprotocol.ID(protoID))
	if err != nil {
		return nil, false, err
	}
	if raw == nil {
		return nil, false, fmt.Errorf("lanet: 拨号 %s 返回空流（内部错误）", virtualIP)
	}
	return streamAdapter{Stream: raw, viaRelay: viaRelay}, viaRelay, nil
}

// DialProtocols 同 DialProtocol，但一次提供多个候选协议 ID（按优先级）。
// multistream 会选中对端实际支持的第一个——用于「同群新老版本混跑」
// 过渡期（派生 ID 优先，历史固定 ID 兜底），省去协商失败后的重拨往返。
func (c *Client) DialProtocols(ctx context.Context, virtualIP string, protoIDs []string) (Stream, bool, error) {
	virtualIP, err := c.resolveVirtualIP(virtualIP)
	if err != nil {
		return nil, false, err
	}
	protos := make([]libprotocol.ID, 0, len(protoIDs))
	for _, p := range protoIDs {
		protos = append(protos, libprotocol.ID(p))
	}
	raw, viaRelay, err := c.tunnelSvc.OpenStreamToVirtualIPProtocols(ctx, virtualIP, protos)
	if err != nil {
		return nil, false, err
	}
	if raw == nil {
		return nil, false, fmt.Errorf("lanet: 拨号 %s 返回空流（内部错误）", virtualIP)
	}
	return streamAdapter{Stream: raw, viaRelay: viaRelay}, viaRelay, nil
}

// LastPathUsed 返回到对端最近一次链路类型：direct / relay / offline / unknown。
func (c *Client) LastPathUsed(peerID string) string { return c.tunnelSvc.LastPathUsed(peerID) }

// UpdateRelayLimits 运行期热更新中继总带宽与每小时流量上限（MaxConns 需重启生效）。
func (c *Client) UpdateRelayLimits(cfg p2pkit.RelayLimitsConfig) {
	if c.relayGuard == nil {
		return
	}
	c.relayGuard.UpdateLimits(cfg)
}

// RelayGuardSnapshot 返回当前中继防吸血配额与过去一小时已用中继字节数。
func (c *Client) RelayGuardSnapshot() p2pkit.RelayGuardSnapshot {
	if c.relayGuard == nil {
		cfg := c.cfg.RelayLimits.Normalize()
		return p2pkit.RelayGuardSnapshot{Limits: cfg, HourlyLimitByte: int64(cfg.HourlyMB) << 20}
	}
	return c.relayGuard.Snapshot()
}

// persistVerifiedMember 不把发现/手动占位当作成功通信；也不修改审批状态。
func (c *Client) persistVerifiedMember(m serverless.Member) {
	if m.PeerID != "" {
		c.protectFriendPeer(m.PeerID)
	}
	if c.peers == nil || m.LastSeen.IsZero() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.peers.UpsertPeer(ctx, peersdb.Peer{
		PeerID: m.PeerID, Name: m.Name, LastIP: m.VirtualIP, LastSeen: m.LastSeen,
	}, m.Addrs); err != nil {
		c.logf("保存已验证节点活跃时间失败 %s: %v", m.PeerID, err)
	}
}

// NetMap 当前群组成员目录快照。Standalone 模式返回本地发现的成员表。
func (c *Client) NetMap() netmapclient.Snapshot {
	if c.disc != nil {
		members := make([]netmapclient.Member, 0)
		for _, m := range c.disc.Peers() {
			members = append(members, netmapclient.Member{
				PeerID: m.PeerID, Name: m.Name, VirtualIP: m.VirtualIP, VirtualIPv6: m.VirtualIPv6, Addrs: m.Addrs,
				Hostname: m.Hostname, FirstSeen: m.FirstSeen, LastSeen: m.LastSeen,
				Version: m.Version, Platform: m.Platform,
				OSHostname: m.OSHostname, LocalIPs: m.LocalIPs,
			})
		}
		return netmapclient.Snapshot{
			GroupID: c.groupID, GroupName: c.group,
			CIDR: "10.7.0.0/16", Members: members,
		}
	}
	return c.netmapCli.Current()
}

// Host 暴露底层 libp2p Host（进阶用法：自定义协议等）。
func (c *Client) Host() host.Host { return c.node }

// GroupKey 本群群组密钥（Standalone 模式由渠道+网络密钥派生；
// 非 Standalone 或未入网返回 nil）。用于派生私有协议 ID 等场景
// （如 P2P 自更新的按群协议 ID），调用方不应将其外泄。
func (c *Client) GroupKey() []byte {
	if c.disc != nil {
		return c.disc.GroupKey()
	}
	return nil
}

// LegacyProtocols 是否启用历史固定协议 ID（迁移逃生开关）。
// 上层派生自有协议 ID（如探测回显、P2P 更新）时须与此保持一致，
// 否则会出现「本端注册派生 ID、对端只认固定 ID」的不对称。
func (c *Client) LegacyProtocols() bool { return c.cfg.LegacyProtocols }

// startTUN 创建 TUN 虚拟网卡并启动 IP 包路由（IP 层互通：ping / 任意 TCP/UDP 直达虚拟 IP）。
// 创建或配置失败时仅降级为应用层模式并记日志，不阻断入网（常见原因：
// Windows 非管理员运行、Linux 无 /dev/net/tun 或 CAP_NET_ADMIN）。
func (c *Client) startTUN(ctx context.Context) {
	name := c.cfg.TunName
	if name == "" {
		name = "lanet"
	}
	// 建卡分两条路：
	//   - Android（TunFD>0）：网卡由宿主 VpnService 建立，本进程只接管它交出的
	//     fd；地址与路由已由 VpnService.Builder 配好，绝不能重复调 ConfigureTUN
	//     （Android 会落到它的 default 分支，直接报 unsupported OS）。
	//   - 桌面端：本进程经 Wintun / /dev/net/tun 自行建卡并配地址与路由。
	var device tundevice.Device
	var err error
	if c.cfg.TunFD > 0 {
		device, err = tundevice.NewFromFD(c.cfg.TunFD)
		if err != nil {
			c.logf("接管宿主 TUN 网卡失败（自动降级为仅应用层，虚拟 IP 不支持 ping）: %v", err)
			return
		}
		// 以内核报告的真实网卡名为准，后续日志按它显示。
		if actual, nameErr := device.Name(); nameErr == nil && actual != "" {
			name = actual
		}
	} else {
		device, err = tundevice.NewNative(name, 1400)
		if err != nil {
			c.logf("TUN 网卡创建失败（自动降级为仅应用层，虚拟 IP 不支持 ping；Windows 需管理员权限运行）: %v", err)
			return
		}
		if err = tundevice.ConfigureTUN(name, c.myIP, 24); err != nil {
			_ = device.Close()
			c.logf("TUN 网卡地址配置失败（自动降级为仅应用层）: %v", err)
			return
		}
		if ipv6 := c.selfVirtualIPv6(); ipv6 != "" {
			if err = tundevice.ConfigureTUNIPv6(name, ipv6); err != nil {
				c.logf("TUN 网卡 IPv6 地址配置失败（IPv4 TUN 仍可用）: %v", err)
			} else {
				c.logf("TUN 网卡 IPv6 地址已配置：%s", ipv6)
			}
		}
	}
	c.tunMu.Lock()
	c.tunDevice = device
	router := tundevice.New(device, c.tunnelSvc)
	router.SetCompressionEnabled(c.cfg.TunCompression == nil || *c.cfg.TunCompression)
	router.SetFirewall(c.fw)
	router.SetLocalIP(func() netip.Addr {
		ip, _ := netip.ParseAddr(c.myIP)
		return ip
	})
	c.tunRouter = router
	c.tunMu.Unlock()
	// 设备生命周期与 ctx 绑定：退出时关闭设备，Router.Run 随 Read 错误退出。
	go func() {
		<-ctx.Done()
		_ = device.Close()
	}()
	// 所有 TUN 协议共用同一入向处理器：通过已认证的 libp2p PeerID 查成员地址，
	// 再交给 Router 执行入向检查并写回网卡。OnStream 不再接管旧版
	// Tunnel 协议（见 OnStream 注释），应用流请用 DialProtocol + 自定义协议。
	handleTUN := func(stream network.Stream) {
		virtualIP, virtualIPv6 := c.virtualIPAliasesByPeer(stream.Conn().RemotePeer().String())
		router.ServeInboundStreamAliases(virtualIP, virtualIPv6, stream)
	}
	for _, id := range router.InboundProtocols() {
		c.node.SetStreamHandler(id, handleTUN)
	}
	go router.Run(ctx)
	// Windows Wintun 按成员维护 /32 on-link 路由，与 WireGuard 的 AllowedIPs
	// 路由形态一致。L3 Wintun 没有二层 ARP，应同时写入永久邻居占位项；否则
	// Windows 会把对端项变成 Unreachable，IP 包根本不会进入 TUN。只增量添加，
	// 避免路由窗口，也避免每次刷新都重建邻居项。
	if runtime.GOOS == "windows" || c.disc != nil {
		go func() {
			knownRoutes := make(map[string]struct{})
			knownNeighbors := make(map[string]struct{})
			knownIPv6Routes := make(map[string]struct{})
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				for _, m := range c.NetMap().Members {
					if m.VirtualIPv6 != "" && m.VirtualIPv6 != c.selfVirtualIPv6() {
						if _, ok := knownIPv6Routes[m.VirtualIPv6]; !ok {
							if err := tundevice.EnsureRouteIPv6(name, m.VirtualIPv6); err != nil {
								c.logf("成员 IPv6 路由写入失败 %s: %v", m.VirtualIPv6, err)
							} else {
								knownIPv6Routes[m.VirtualIPv6] = struct{}{}
							}
						}
					}
					if m.VirtualIP == "" || m.VirtualIP == c.myIP {
						continue
					}
					if _, ok := knownRoutes[m.VirtualIP]; !ok {
						if err := tundevice.EnsureRoute(name, m.VirtualIP); err != nil {
							c.logf("成员路由写入失败 %s: %v", m.VirtualIP, err)
							continue
						}
						knownRoutes[m.VirtualIP] = struct{}{}
					}
					if _, ok := knownNeighbors[m.VirtualIP]; !ok {
						if err := tundevice.EnsureNeighbor(name, m.VirtualIP); err != nil {
							c.logf("成员邻居项写入失败 %s: %v", m.VirtualIP, err)
							continue
						}
						knownNeighbors[m.VirtualIP] = struct{}{}
					} else if err := tundevice.EnsureNeighbor(name, m.VirtualIP); err != nil {
						delete(knownNeighbors, m.VirtualIP)
						c.logf("成员邻居项刷新失败 %s: %v", m.VirtualIP, err)
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	c.logf("TUN 网卡 %s 已就绪（虚拟 IP=%s）：组内成员可通过虚拟 IP 直接访问本机（ping/任意端口，入向受防火墙约束）", name, c.myIP)
}

// Run 阻塞运行周期任务，直到 ctx 取消——或节点被 Close。
//   - Standalone：周期 DHT 广播与发现（mDNS 持续运行）。
//   - 常规：刷新 NetMap / 通告地址 / 补充中继预约。
func (c *Client) Run(ctx context.Context) {
	runCtx, stop := c.mergeCtx(ctx)
	defer stop()
	if runCtx.Err() != nil {
		return
	}
	if c.disc != nil {
		c.disc.Run(runCtx)
		return
	}
	// 入网后先完成一次通告 + 中继预约（兜底链路关键步骤）。
	c.announce(runCtx)
	if err := p2pkit.EnsureRelayReservation(runCtx, c.node, c.peerSource.AutoRelayPeerSource(), 2); err != nil {
		c.logf("relay 预约暂未成功（将周期重试）: %v", err)
	}

	ticker := time.NewTicker(c.cfg.NetMapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-runCtx.Done():
			c.logf("收到退出信号，正在关闭")
			return
		case <-ticker.C:
			if _, err := c.netmapCli.Refresh(runCtx); err != nil {
				c.logf("刷新 NetMap: %v", err)
				continue
			}
			c.announce(runCtx)
			// 预约有有效期，周期补充（已有时 Reserve 会刷新有效期）。
			if err := p2pkit.EnsureRelayReservation(runCtx, c.node, c.peerSource.AutoRelayPeerSource(), 2); err != nil {
				c.logf("relay 预约补充失败（下个周期重试）: %v", err)
			}
		}
	}
}

// mergeCtx 派生运行 ctx：传入 ctx 或节点 rootCtx 任一取消即取消。
// rootCtx 为 nil（理论不可达，防御）时退化为仅听传入 ctx。
// 返回 cancel 需由调用方 defer 调用以解注册 AfterFunc，避免 goroutine 泄漏。
func (c *Client) mergeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.rootCtx == nil {
		return context.WithCancel(ctx)
	}
	merged, cancel := context.WithCancel(ctx)
	// rootCtx 取消 → 连带取消运行 ctx；调用方 defer cancel 时 stop 解注册。
	stop := context.AfterFunc(c.rootCtx, cancel)
	if c.rootCtx.Err() != nil {
		cancel()
	}
	return merged, func() {
		stop()
		cancel()
	}
}

// Close 关闭节点与底层连接。幂等：重复调用安全，仅首次生效。
// 先取消自有 rootCtx（触发全部生命周期 goroutine 退出），再按序释放
// TUN / 控制台 / DNS / 端口转发监听（含全部活动连接）/ 地址簿 /
// 本地发现服务（Discovery.Close）/ libp2p Host。
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		// 1. 取消节点生命周期 context：所有派生 goroutine 收到信号后自退。
		if c.cancel != nil {
			c.cancel()
		}
		// 2. TUN 虚拟网卡。
		c.tunMu.Lock()
		if c.tunDevice != nil {
			_ = c.tunDevice.Close()
			c.tunDevice = nil
		}
		c.tunMu.Unlock()
		// 3. Web 控制台。
		if c.consoleSrv != nil {
			_ = c.consoleSrv.Close()
		}
		// 4. .lanet DNS 应答器。
		if c.dns != nil {
			c.dns.Close()
		}
		// 5. 端口转发本地监听：取消 accept 循环并关闭全部活动连接。
		c.lfMu.Lock()
		for _, fl := range c.lfListeners {
			fl.shutdown()
		}
		c.lfListeners = make(map[int]*fwdListener)
		c.lfMu.Unlock()
		// 6. 地址簿 + 审批记录。
		if c.peers != nil {
			if err := c.peers.Close(); err != nil {
				c.logf("地址簿关闭失败（忽略）: %v", err)
			}
		}
		// 7. 本地发现服务（Standalone）：释放 DHT/mDNS 长生命周期资源。
		if c.disc != nil {
			if err := c.disc.Close(); err != nil {
				c.logf("发现服务关闭失败（忽略）: %v", err)
			}
		}
		// 隧道专有中转连接不属于host连接池，必须显式回收。
		if c.tunnelSvc != nil {
			_ = c.tunnelSvc.Close()
		}
		// 8. libp2p Host（最后关，其余子资源都已先行释放）。
		if c.node != nil {
			_ = c.node.Close()
		}
	})
	return nil
}

// handleInbound 入向流分发到已注册的 Handler。
// 先过统一防火墙（协议维度：/pvn/tunnel/1.0.0，默认 deny-all 拒绝）。
func (c *Client) handleInbound(stream network.Stream) {
	srcIP := c.virtualIPByPeer(stream.Conn().RemotePeer().String())
	if !c.fw.AllowStream(srcIP, string(protocol.Tunnel)) {
		c.logf("onstream 拒绝：来源=%s（%s）协议=%s 不在放行规则内",
			srcIP, shortPeer(stream.Conn().RemotePeer().String()), protocol.Tunnel)
		_ = stream.Reset()
		return
	}
	viaRelay := hasCircuit(stream.Conn().RemoteMultiaddr())
	for _, h := range c.handlers {
		h(streamAdapter{Stream: stream, viaRelay: viaRelay})
	}
}

// announce 通告本节点可达地址。
func (c *Client) announce(ctx context.Context) {
	addrs := make([]string, 0, len(c.node.Addrs()))
	for _, addr := range c.node.Addrs() {
		addrs = append(addrs, addr.String())
	}
	if err := c.netmapCli.Announce(ctx, addrs); err != nil {
		c.logf("通告地址失败（不影响运行，将周期重试）: %v", err)
	}
}

// createGroup 创建群组（本节点成为群主）。
func (c *Client) createGroup(ctx context.Context) error {
	var resp struct {
		Group struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"group"`
		Creator struct {
			VirtualIP   string `json:"virtual_ip"`
			VirtualIPv6 string `json:"virtual_ipv6"`
		} `json:"creator"`
		InviteCode string `json:"invite_code"`
	}
	payload := map[string]any{
		"peer_id": c.peerID, "name": c.cfg.Name, "os": c.cfg.OS, "group_name": c.cfg.GroupName,
	}
	if err := c.post(ctx, "/v1/groups/create", payload, &resp); err != nil {
		return fmt.Errorf("lanet: 创建群组: %w", err)
	}
	c.groupID, c.group, c.myIP = resp.Group.ID, resp.Group.Name, resp.Creator.VirtualIP
	c.myIPv6 = resp.Creator.VirtualIPv6
	c.cfg.InviteCode = resp.InviteCode
	c.created = true
	c.logf("群组 %s 已创建，虚拟 IP=%s，虚拟 IPv6=%s，邀请码=%s",
		c.group, c.myIP, virtualIPv6Label(c.myIPv6), resp.InviteCode)
	return nil
}

// joinGroup 凭邀请码加入群组。
func (c *Client) joinGroup(ctx context.Context) error {
	var resp struct {
		Group struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"group"`
		Member struct {
			VirtualIP   string `json:"virtual_ip"`
			VirtualIPv6 string `json:"virtual_ipv6"`
		} `json:"member"`
	}
	payload := map[string]any{
		"invite_code": c.cfg.InviteCode, "peer_id": c.peerID, "name": c.cfg.Name, "os": c.cfg.OS,
	}
	if err := c.post(ctx, "/v1/groups/join", payload, &resp); err != nil {
		return fmt.Errorf("lanet: 加入群组: %w", err)
	}
	c.groupID, c.group, c.myIP = resp.Group.ID, resp.Group.Name, resp.Member.VirtualIP
	c.myIPv6 = resp.Member.VirtualIPv6
	c.logf("已加入群组 %s，虚拟 IP=%s，虚拟 IPv6=%s", c.group, c.myIP, virtualIPv6Label(c.myIPv6))
	return nil
}

// virtualIPv6Label 日志用的 IPv6 展示：未分配时明确写出来，避免日志里
// 出现空字段让人误判「配了但没生效」。
func virtualIPv6Label(v6 string) string {
	if v6 == "" {
		return "未分配（仅 IPv4）"
	}
	return v6
}

// post 调用控制面 JSON 接口（gf 标准响应包装）。
func (c *Client) post(ctx context.Context, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.cfg.CTLURL, "/")+path, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d: %s", resp.StatusCode, string(raw))
	}
	var envelope struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err = json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		return fmt.Errorf("code %d: %s", envelope.Code, envelope.Message)
	}
	if len(envelope.Data) > 0 {
		return json.Unmarshal(envelope.Data, out)
	}
	return nil
}

// hasCircuit 判断地址是否经过 /p2p-circuit（即中继链路）。
func hasCircuit(address interface{ ValueForProtocol(int) (string, error) }) bool {
	if address == nil {
		return false
	}
	_, err := address.ValueForProtocol(290) // P_CIRCUIT
	return err == nil
}

func (c *Client) logf(format string, args ...any) {
	if c.cfg.Quiet {
		return
	}
	log.Printf("[lanet-sdk] "+format, args...)
}
