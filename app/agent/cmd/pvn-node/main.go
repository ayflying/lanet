// pvn-node（发行名 lanet）长驻的 Standalone（无服务器）节点：
//
//   - 客户端与服务端一体：DHT + mDNS 自动发现，节点即服务端，无需部署任何东西；
//   - 双击/零参数即可启动：读取 exe 同目录 lanet.json 配置文件（不存在则自动生成），
//     之后全部在 Web 控制台（默认 http://127.0.0.1:8900）配置，保存后重启生效；
//   - 对外提供 /lanet/echo/1.0.0 回显应用流，并周期探测成员连通性；
//   - 内置 Web 控制台（成员 / 防火墙 / 端口转发 / 节点配置）。
//
// 用法示例：
//
//	lanet                            # 双击或直接运行：按 lanet.json 配置入网
//	lanet -name edge-a -key net-x -bootstrap /ip4/1.2.3.4/tcp/4001/p2p/12D3Koo… -console :8900
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ayflying/pvn/pkg/netmapclient"
	"github.com/ayflying/pvn/pkg/p2pkit"
	lanetproto "github.com/ayflying/pvn/pkg/protocol"
	"github.com/ayflying/pvn/pkg/serverless"
	"github.com/ayflying/pvn/sdk/go/lanet"
	"github.com/libp2p/go-libp2p/core/network"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
)

// echoProto 节点间探测回显协议（历史固定 ID，0.5.34 起默认按群派生——
// 见 echoProtoFor；此常量保留作 LegacyProtocols 逃生与新老混跑兜底）。
const echoProto = libprotocol.ID("/lanet/echo/1.0.0")

// echoProtoFor 按本群密钥派生探测回显协议 ID（LegacyProtocols 时退回固定值）。
// 探测本质是成员间私有链路，固定 ID 会让任意公网扫描器都能触发回显消耗流量。
func echoProtoFor(groupKey []byte, legacy bool) libprotocol.ID {
	if legacy || len(groupKey) == 0 {
		return echoProto
	}
	return lanetproto.GroupProtoID(lanetproto.BaseEcho, groupKey)
}

// version 由 CI 经 -ldflags "-X main.version=<VERSION 文件内容>" 注入。
var version = "dev"

func main() {
	if runContainerSupervisor() {
		return
	}
	if runUpdateHelper() {
		return
	}
	// 服务重启辅助进程必须先于 SCM 入口处理。它由正在运行的服务派生，等待
	// HTTP 响应送达后通过服务管理器执行 stop/start，避免绕过 SCM 拉起孤儿进程。
	if handled, err := handleWindowsServiceCommand(); handled {
		if err != nil {
			log.Printf("[service] Windows 服务控制失败: %v", err)
		}
		return
	}
	// 托盘伴侣进程（-tray）：由「用户登录时」计划任务拉起，跑在用户会话里，
	// 只画图标 + 读控制台状态，不创建节点（见 tray_mode_windows.go）。必须挡在
	// 服务接管与节点初始化之前——它既不建 TUN、也不该去抢单实例锁。
	if handled, err := runTrayCompanion(); handled {
		if err != nil {
			log.Printf("[tray] 托盘启动失败: %v", err)
		}
		return
	}
	// Windows 服务模式必须在解析普通命令行参数之前接管进程：SCM 启动
	// lanet.exe -service 后，由服务控制管理器负责 Start/Stop 生命周期。
	// 普通双击/命令行启动则直接进入交互模式。
	if handled, err := runAsSystemService(func(ctx context.Context) {
		runNode(ctx, true)
	}); handled {
		if err != nil {
			log.Printf("[service] Windows 服务运行失败: %v", err)
		}
		return
	}
	runNode(context.Background(), false)
}

func runNode(parent context.Context, serviceMode bool) {
	exeDir := exeDir()
	var (
		config = flag.String("config", envOr("LANET_CONFIG", filepath.Join(exeDir, "lanet.json")),
			"配置文件路径（默认 exe 同目录 lanet.json，双击启动即靠它）")
		name = flag.String("name", envOr("LANET_NAME", ""),
			"节点名称（成员表中的虚拟域名）；不传则读配置文件，再退回主机名")
		key = flag.String("key", envOr("LANET_NETWORK_KEY", "@@unset@@"),
			"网络密钥：留空 = 按本机身份派生的专属默认网络（开箱即用但默认不与他人同网）；"+
				"填相同值才能与对方互通；不传则读配置文件")
		bootstrap = flag.String("bootstrap", envOr("LANET_BOOTSTRAP", ""),
			"连接种子：逗号分隔的成员 multiaddr（须带 /p2p/<节点ID>）；留空 = 使用内置入口种子"+
				"（跨网零配置入网）；不传则读配置文件")
		noDefaultSeed = flag.String("no-default-seed", envOr("LANET_NO_DEFAULT_SEED", "@@unset@@"),
			"关闭内置默认入口种子（true/false，默认 false）：连接种子留空时不再使用内置入口，"+
				"回到「只走私有 DHT + mDNS」（仅同局域网可自动发现，跨网需手动填种子）")
		console = flag.String("console", envOr("LANET_CONSOLE", ""),
			"控制台监听地址；不传则读配置文件（默认 127.0.0.1:8900 仅本机，0.0.0.0:8900 = 允许远程）")
		consolePW = flag.String("console-password", envOr("LANET_CONSOLE_PASSWORD", ""),
			"控制台访问密码（远程访问时务必设置）；不传则读配置文件")
		fw = flag.String("fw", envOr("LANET_FW", ""),
			"防火墙模式：deny-all / allow-list / allow-all；不传则读配置文件")
		listen = flag.String("listen", envOr("LANET_LISTEN", ""),
			"覆盖监听地址（逗号分隔）；默认 tcp/ws/quic 全部随机端口")
		advertise = flag.String("advertise", envOr("LANET_ADVERTISE", ""),
			"自定义对外地址（逗号分隔 IP:端口 或完整 multiaddr）：设置后连接码/连接种子/对外通告"+
				"只使用这批地址，自动枚举的网卡地址不再对外出现。端口须与实际监听一致"+
				"（默认随机端口时需配合 -listen 固定端口）；不传则读配置文件 advertise 字段")
		tun = flag.String("tun", envOr("LANET_TUN", "@@unset@@"),
			"虚拟网卡 TUN（true/false，可经 LANET_TUN 设置）；缺省读配置文件（默认 true）")
		// 三态哨兵：未传 = 读配置文件；显式传 true/false = 覆盖配置文件。
		// 不能用 flag.Bool——它的零值 false 无法区分「用户显式传了 false」
		// 与「用户根本没传」，会让配置文件里的 true 被无声忽略。
		publicDHT = flag.String("public-dht", envOr("LANET_PUBLIC_DHT", "@@unset@@"),
			"启用公共 DHT 临时引导（true/false）；不传则读配置文件（默认关闭：省流量，跨网冷启动需成员引导种子）")
		publicDHTMin = flag.Int("public-dht-minutes", atoiOr(envOr("LANET_PUBLIC_DHT_MINUTES", ""), 0),
			"公共 DHT 临时引导最长运行分钟数（默认 10；连上同群成员立即退出，超时未连上也退出）")
		autoAccept = flag.String("auto-accept", envOr("LANET_AUTO_ACCEPT", "@@unset@@"),
			"自动同意所有连接申请（true/false，默认 false）：无人值守中央服务器用；"+
				"开启后陌生节点无需人工审批即可互连（等于放弃加好友这道安全边界）")
		requireApproval = flag.String("require-approval", envOr("LANET_REQUIRE_APPROVAL", "@@unset@@"),
			"是否要求连接审批（true/false，默认 true）：开启后陌生节点需在控制台同意后才能互连")
		dbPath = flag.String("db", envOr("LANET_DB", ""),
			"地址簿数据库路径（默认 exe 同目录 lanet.db；设为 - 关闭持久化，仅内存运行）")
		legacyProto = flag.String("legacy-protocols", envOr("LANET_LEGACY_PROTOCOLS", "@@unset@@"),
			"退回历史固定协议 ID（true/false，默认 false）：仅在与未升级到 0.5.34 的老版本对端互通受阻时临时开启；"+
				"开启后重新暴露于跨群噪音，问题解决后应关闭")
		probe = flag.Duration("probe", envDurationOr("LANET_PROBE"),
			"成员探测间隔（可经 LANET_PROBE 设置，Go duration 如 20s/1m）；不传则读配置文件（默认 20s）")
		maxProcs = flag.Int("maxprocs", atoiOr(envOr("LANET_MAX_PROCS", ""), 0),
			"调度线程上限 GOMAXPROCS（LANET_MAX_PROCS）；0 = 自动：容器 CPU 配额优先（Go 1.25 起"+
				"原生读取 cgroup，配额 2 核即用 2 线程），无配额时默认 min(核数, 4)。"+
				"限制 CPU/线程占用，网络数据面走 epoll 不受影响")
		maxConnsFlag = flag.String("max-conns", envOr("LANET_MAX_CONNS", "@@unset@@"),
			"防吸血：全机最大 P2P 总连接数（LANET_MAX_CONNS，默认 256，范围 32~1024）")
		relayRateMBFlag = flag.String("relay-rate-mb", envOr("LANET_RELAY_RATE_MB", "@@unset@@"),
			"防吸血：中继转发总带宽上限 MB/s（LANET_RELAY_RATE_MB，默认 2；设为 0 表示禁止帮他人中继）")
		relayHourlyMBFlag = flag.String("relay-hourly-mb", envOr("LANET_RELAY_HOURLY_MB", "@@unset@@"),
			"防吸血：滑动 1 小时中继总流量上限 MB（LANET_RELAY_HOURLY_MB，默认 1024 = 1GB/时）")
		relayCircuitMBFlag = flag.String("relay-circuit-mb", envOr("LANET_RELAY_CIRCUIT_MB", "@@unset@@"),
			"防吸血：本群单条中继连接单向流量上限 MB（LANET_RELAY_CIRCUIT_MB，默认 32，范围 4~256）")
	)
	// ---- 开机自启路径识别：注册表 Run 键带 -autorun 参数拉起 ----
	// 必须在 flag.Parse 之前剔除 -autorun（flag 包对未定义 flag 会报错退出），
	// 再用环境变量向后续逻辑传递「本次是自启」。环境变量会被子进程继承，
	// 控制台重启（spawnSelf）后标记保留，语义正确。
	args := make([]string, 0, len(os.Args))
	for _, a := range os.Args {
		if a == "-autorun" || a == "--autorun" {
			_ = os.Setenv(autorunEnv, "1")
			continue
		}
		args = append(args, a)
	}
	os.Args = args

	flag.Parse()

	// ---- 调度线程上限：限制 CPU/线程数，不影响网络数据面 ----
	// Go 的网络 IO 走 epoll/kqueue（goroutine 阻塞在 poller 上，不占线程），
	// GOMAXPROCS 只约束「同时执行 Go 代码」的 OS 线程数——收紧它不会降低
	// 转发/隧道吞吐，却能避免「容器未配 CPU 限额时按宿主核数开满」的失控占用。
	// Go 1.25 起 GOMAXPROCS 默认已感知 cgroup CPU 配额：配置了 cpus 的容器
	// 自动生效；这里兜底处理「无配额」场景（默认 min(核数,4)）与显式覆盖。
	applyMaxProcs(*maxProcs)

	// ---- 日志：stderr + exe 同目录 lanet.log 双写（windowsgui 无黑框时靠文件看日志）----
	// 注意：不能用 io.MultiWriter(os.Stderr, lf)——windowsgui 下 stderr 是无效句柄，
	// 写入报错后 MultiWriter 提前返回，文件永远写不进。这里逐个写、忽略单点错误。
	// 日志文件按大小轮转（10MB × 保留 3 份），避免长期运行无限增长。
	if lf, err := newRotatingFile(filepath.Join(filepath.Dir(*config), "lanet.log"),
		logMaxSize, logMaxBackups); err == nil {
		log.SetOutput(tolerantWriter{[]io.Writer{os.Stderr, lf}})
	}
	lanet.CaptureConsoleLogs()

	// ---- 单实例：同一配置目录只允许一个节点进程（见 singleton.go）----
	// 必须放在开库、建 TUN、抢控制台端口之前：双开的两个进程会共用同一份
	// node.key / lanet.db / state.json / TUN 网卡，并在 8900 被占时静默回退到
	// 8901，表现为「控制台上凭空多出一个端口」而毫无报错。
	instLock, holder, lockErr := acquireSingleton(*config)
	switch {
	case lockErr == nil:
		defer instLock.release()
	case errors.Is(lockErr, errSingletonBusy):
		refuseSecondInstance(holder, serviceMode)
		return
	default:
		// 锁文件不可用（目录只读等）只降级警告，不阻断启动：单实例是保护性
		// 措施，不该因为权限/文件系统异常把节点彻底挡死。
		log.Printf("[node] 单实例锁不可用（继续启动，存在双开风险）: %v", lockErr)
	}

	// ---- 配置文件：不存在则生成默认模板（双击启动的场景），存在则加载 ----
	nc, cfgCreated := loadNodeConfig(*config)
	if cfgCreated {
		log.Printf("[node] 已生成默认配置文件 %s（可在 Web 控制台修改，重启生效）", *config)
	}

	// ---- 参数解析优先级：显式命令行 > 环境变量 > 配置文件 > 内置默认 ----
	flagSet := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { flagSet[f.Name] = true })

	effName := nc.Name
	if *name != "" {
		effName = *name
	}
	if effName == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			effName = h
		} else {
			effName = "node"
		}
	}
	effKey, effLegacyKey := resolveNetworkKey(*key, nc.NetworkKey)
	// 连接种子（bootstrap）：自定义种子 > 内置默认入口 > 无种子。
	// 留空不再等于「没有入口」——留空时用 p2pkit.DefaultEntrySeed 做首次接触，
	// 否则私有 DHT 路由表为空，节点只能广播自己、无法查找他人，跨网冷启动
	// 必然「看不到设备」。历史字面量 none / public 被归一为未填写，老配置因此
	// 平滑落到内置入口；确实不想连任何入口时用 -no-default-seed 关闭。
	effBootstrap := strings.TrimSpace(firstNonEmpty(*bootstrap, derefStr(nc.Bootstrap)))
	effNoDefaultSeed := resolveTriBool(*noDefaultSeed, nc.DisableDefaultSeed, false)
	effSeedSpec, effSeedSource := p2pkit.ResolveSeedSpec(effBootstrap, effNoDefaultSeed)
	// 身份文件路径固定：配置文件同目录 node.key（Windows）/ /data/node.key
	// （其他平台），不读配置、不暴露到控制台；文件不存在即新用户，SDK 自动
	// 创建新身份。锚点必须是配置目录的绝对路径：服务/计划任务的 CWD 不是
	// 程序目录，相对路径会让节点在 CWD 下新建身份（详见 defaultIdentityPath）。
	effIdentity := defaultIdentityPath(*config)
	effConsole := firstNonEmpty(*console, nc.Console, "127.0.0.1:8900")
	effConsolePW := firstNonEmpty(*consolePW, nc.ConsolePassword)
	effFW := firstNonEmpty(*fw, nc.Firewall, "allow-all")
	effListen := firstNonEmpty(*listen, nc.Listen)
	// 自定义对外地址（0.5.66，替换语义）：命令行/环境变量 > 配置文件 > 留空
	// （自动枚举）。传给 SDK 后在 NewHost 之前生效，首批对外通告即用新值。
	effAdvertise := firstNonEmpty(*advertise, nc.Advertise)
	// TUN 默认开启：配置文件缺省字段（nil）视为 true，命令行显式 true/false 优先。
	effTun := nc.Tun == nil || *nc.Tun
	if *tun != "@@unset@@" {
		effTun = parseBoolLike(*tun)
	}
	effTunCompression := nc.tunCompressionEnabled()
	// 公共 DHT 开关优先级：显式命令行/环境变量 > 配置文件 > 默认关闭。
	// 环境变量与命令行共用 "@@unset@@" 哨兵：只有真正传了值才覆盖配置，
	// 避免「配置文件写 false、命令行没传」时被误判为开启（或反之）。
	effPublic := resolvePublicDHT(*publicDHT, nc.EnablePublicDHT)
	// 公共 DHT 临时引导时长（分钟）：命令行/环境变量 > 配置文件 > 默认 10。
	// 未显式开启公共 DHT 时该值仍保存，下次开启即用。
	effPublicMin := *publicDHTMin
	if effPublicMin <= 0 {
		effPublicMin = nc.PublicDHTMinutes
	}
	if effPublicMin <= 0 {
		effPublicMin = 10
	}
	// .lanet DNS 强制开启（无开关）：内置 DNS + Windows NRPT 是基础能力，
	// 关闭只会造成「同版本下有的机器能 ping .lanet 有的不能」的困惑。
	// 连接审批：默认开启（需要用户同意才互连），可用配置文件 / 环境变量关闭。
	// AutoAccept 为「自动同意」，供无人值守中央服务器使用，默认关闭。
	effRequireApproval := resolveTriBool(*requireApproval, nc.RequireApproval, true)
	effAutoAccept := resolveTriBool(*autoAccept, nc.AutoAccept, false)
	// 私有协议加固逃生开关（0.5.34）：默认 false = 派生协议 ID；置 true 退回固定 ID。
	effLegacyProto := resolveTriBool(*legacyProto, nc.LegacyProtocols, false)
	// 地址簿路径：命令行/环境变量 > 配置文件 > 默认（exe 同目录 lanet.db）。
	effDBPath := firstNonEmpty(*dbPath, nc.DBPath)
	if effDBPath == "" {
		effDBPath = filepath.Join(filepath.Dir(*config), "lanet.db")
	}
	effProbe := *probe
	if effProbe <= 0 {
		if nc.ProbeSec > 0 {
			effProbe = time.Duration(nc.ProbeSec) * time.Second
		} else {
			// 20s -> 5s：探测是 P2P 连接的保温机制，间隔过长时 libp2p 连接
			// 进入空闲回收，TUN 数据面 streamTo 每包都要重拨（经历 backoff
			// 长达数秒），表现为 ping 偶发全丢或超高延迟。
			effProbe = 5 * time.Second
		}
	}
	// P2P 自动更新强制开启：签名信任锚保证安全，无需用户决策。
	// 仅 dev 构建与容器环境自动禁用（见 StartP2PUpdate 返回值）。
	effRelayLimits := resolveRelayLimits(nc, *maxConnsFlag, *relayRateMBFlag, *relayHourlyMBFlag, *relayCircuitMBFlag)
	eff := nodeRuntime{
		Name:               effName,
		NetworkKey:         effKey,
		Console:            effConsole,
		Listen:             effListen,
		Advertise:          effAdvertise,
		Firewall:           effFW,
		EnablePublicDHT:    effPublic,
		PublicDHTMinutes:   effPublicMin,
		Tun:                effTun,
		TunCompression:     effTunCompression,
		AutoAccept:         effAutoAccept,
		RequireApproval:    effRequireApproval,
		DBPath:             effDBPath,
		LegacyProtocols:    effLegacyProto,
		DisableDefaultSeed: effNoDefaultSeed,
		RelayLimits:        effRelayLimits,
	}

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("[node] 启动 name=%s key=%q fw=%s console=%s publicDHT=%v(%dm) tun=%v version=%s config=%s identity=%s",
		effName, effKey, effFW, effConsole, effPublic, effPublicMin, effTun, version, *config, effIdentity)
	log.Printf("[node] 连接审批：require=%v autoAccept=%v db=%s",
		effRequireApproval, effAutoAccept, effDBPath)
	log.Printf("[node] 防吸血配额：最大连接=%d 中继速率=%dMB/s(禁用=%v) 小时总流量=%dMB 单条电路=%dMB",
		effRelayLimits.MaxConns, effRelayLimits.RateMBPerSec, effRelayLimits.DisableRelay, effRelayLimits.HourlyMB, effRelayLimits.CircuitMB)

	var legacySeeds []string
	nc.bootstrapAddrs, legacySeeds = parseBootstrapSeeds(effSeedSpec)
	if len(legacySeeds) > 0 {
		log.Printf("[node] 连接种子里的 %s 不是地址，已忽略：留空即可（留空会使用内置入口种子）",
			strings.Join(legacySeeds, "、"))
	}
	// 种子来源写进日志：内置入口是隐式行为，出问题时必须一眼看出到底连了哪个入口。
	switch effSeedSource {
	case p2pkit.SeedSourceDefault:
		log.Printf("[node] 未填写连接种子，使用内置入口种子 %s（如需只走私有 DHT + mDNS，用 -no-default-seed 关闭）",
			p2pkit.DefaultEntrySeed)
	case p2pkit.SeedSourceNone:
		log.Printf("[node] 未填写连接种子且已关闭内置入口：只走私有 DHT + mDNS（仅同局域网可自动发现，跨网需手填种子）")
	}
	// 更新 / 重启 / 退出 控制台接口（与节点配置同一组扩展路由）。
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// node 声明在前：node-config 路由经闭包延迟取运行中的 Client（GET
	// system_addrs 需要），入网完成前闭包返回 nil，前端自行兜底。
	var node *lanet.Client
	extra := nodeConfigRoutes(*config, eff, func() *lanet.Client { return node })
	for pattern, handler := range updateRoutes(cancel) {
		extra[pattern] = handler
	}
	cfg := lanet.Config{
		Name:             effName,
		NetworkKey:       effKey,
		LegacyDefaultKey: effLegacyKey,
		LegacyProtocols:  effLegacyProto,
		Standalone:       true,
		Channel:          lanet.ChannelOfficial, // 官方发行渠道：与第三方 SDK 构建网络隔离
		Bootstrap:        nc.bootstrapAddrs,
		EnablePublicDHT:  effPublic,
		PublicDHTTimeout: time.Duration(effPublicMin) * time.Minute,
		IdentityFile:     effIdentity,
		ConsoleAddr:      effConsole,
		ConsolePassword:  effConsolePW,
		StateFile:        filepath.Join(filepath.Dir(*config), "state.json"),
		ConsoleExtra:     extra,
		Tun:              effTun,
		TunCompression:   &effTunCompression,
		Version:          version,
		Platform:         runtime.GOOS + "/" + runtime.GOARCH,
		// 连接审批（加好友式）：陌生节点需用户同意后才能互连；
		// auto_accept 供无人值守中央服务器使用；地址簿落 lanet.db。
		AutoAccept:      effAutoAccept,
		RequireApproval: &effRequireApproval,
		DBPath:          effDBPath,
		Advertise:       effAdvertise,
		RelayLimits:     effRelayLimits,
	}
	switch effFW {
	case "allow-list":
		cfg.FirewallMode = lanet.FirewallModeAllowList
		// 探测与 echo 依赖应用流入向：放行全部来源的全部协议（测试语义）。
		cfg.FirewallRules = []lanet.FirewallRule{{Source: "*", Proto: lanet.FirewallProtoAny}}
	case "deny-all":
		cfg.FirewallMode = lanet.FirewallModeDenyAll
	default:
		cfg.FirewallMode = lanet.FirewallModeAllowAll
	}
	if effListen != "" {
		cfg.ListenAddrs = strings.Split(effListen, ",")
	}

	n, err := lanet.New(ctx, cfg)
	if err != nil {
		log.Fatalf("[node] 入网失败: %v", err)
	}
	node = n
	defer node.Close()
	info := node.Info()
	log.Printf("[node] 已入网 name=%s peerID=%s virtualIP=%s network=%s",
		effName, info.PeerID, info.VirtualIP, networkLabel(effKey))
	// 控制台端口可能向后回退，把**实际**地址补写进锁文件：后面被拒绝启动的
	// 实例靠它把用户直接送到正在跑的那份控制台上。
	instLock.refresh(effName, node.ConsoleURL())
	// 仅通知持有本次启动随机路径的父监督器；不依赖外网在线人数。
	signalContainerReady()

	// ---- .lanet DNS 的系统路由（Windows NRPT 规则）----
	// 节点以管理员运行，把 *.lanet 查询定向到内置 DNS（127.0.0.1:53）。
	// 退出时移除规则，不留系统残留；注册失败仅降级（虚拟 IP 直连不受影响）。
	if err := ensureNRPTRule("127.0.0.1"); err != nil {
		log.Printf("[node] NRPT 规则注册失败（ping <成员名>.lanet 不可用，虚拟 IP 直连不受影响）: %v", err)
	} else {
		log.Printf("[node] NRPT 规则已就绪：*.lanet → 127.0.0.1（ping <成员名>.lanet 直达虚拟 IP）")
	}
	defer func() {
		if err := removeNRPTRule(); err != nil {
			log.Printf("[node] NRPT 规则移除失败（可用 PowerShell Get-DnsClientNrptRule 查看）: %v", err)
		}
	}()

	// 每次启动后台检查一次更新（预拉发行说明，控制台弹框即点即显）。
	StartUpdateCheck(firstNonEmpty(os.Getenv("GITHUB_TOKEN"), readConfigToken(*config)))

	// P2P 自动更新强制开启；Docker 由持久化运行槽与父监督器安全切换。
	if reason := StartP2PUpdate(ctx, node, version, filepath.Dir(*config)); reason != "" {
		log.Printf("[p2p-update] 已禁用：%s", reason)
	}

	// ---- 托盘 + 自动打开控制台（Windows 图形界面模式）----
	// 配置文件仅在首次启动时创建；升级或重启时文件已存在，不再自动开新页签。
	// 开机自启（-autorun / 注册表 Run 键拉起）永远不自动开页签——开机场景
	// 用户没有交互预期，弹浏览器只会打扰；托盘照常启动，随时可手动打开。
	autorunLaunch := isAutorunLaunch()
	if consoleURL := node.ConsoleURL(); consoleURL != "" && runtime.GOOS == "windows" && !serviceMode {
		startTray(func() string { return consoleURL }, cancel)
		if !autorunLaunch && shouldAutoOpenConsole(cfgCreated) && shouldOpenConsole(consoleURL) {
			openBrowser(consoleURL)
		} else {
			log.Printf("[node] 跳过自动打开控制台页签 (autorun=%v): %s", autorunLaunch, consoleURL)
		}
	}
	if serviceMode {
		log.Printf("[service] 正以 Windows 系统服务运行（LocalSystem，无需用户登录；不启动托盘和浏览器）")
		// 托盘任务兜底：若「Lanet Tray」计划任务缺失（如经 services.msc 手动装/启服务、
		// 任务被清理），登录后永远没有图标且无任何报错。这里在后台补注册并立即拉起；
		// 任务已在则只立即拉起一次。异常自愈，不阻塞节点启动。
		go ensureTrayAutostartFromService(ctx)
	} else if autorunLaunch {
		log.Printf("[node] 本次为用户登录后自启启动")
	}

	// 回显服务：收到什么回什么（供其他节点探测）。
	// 注意：不再向 OnStream 注册 Tunnel 协议 echo——TUN 开启时该协议是
	// IP 数据面（ping/任意端口直达虚拟 IP 的承载），应用层 echo 会与之
	// 抢流、吞掉入向 IP 包导致 ping 不通。探测统一走独立 echoProto。
	// 0.5.34：协议 ID 按群派生，异群/扫描器协商不上，不再浪费回显流量。
	// 混版本过渡：派生 ID 为主 handler；同群老版本（≤0.5.33）只认固定 ID，
	// 故固定 ID 也注册一个「仅已信任好友」的门禁版本，老→新探测不断。
	echoP := echoProtoFor(node.GroupKey(), cfg.LegacyProtocols)
	echoHandler := func(s network.Stream) {
		_ = serveEcho(ctx, s, s.Conn().RemotePeer().String(), &echoAdmission)
	}
	node.Host().SetStreamHandler(echoP, echoHandler)
	if string(echoP) != string(echoProto) {
		node.Host().SetStreamHandler(echoProto, func(s network.Stream) {
			if !node.IsPeerTrusted(s.Conn().RemotePeer().String()) {
				_ = s.Reset()
				return
			}
			echoHandler(s)
		})
	}
	// （原 Tunnel 协议 OnStream echo 已删除：与 TUN 数据面冲突，见上）

	go node.Run(ctx)

	// 周期探测：向成员表内所有其他成员发起 echo 往返。
	//
	// probe 同时承担两个职责：① 连通性可见（控制台在线状态与 RTT）；
	// ② P2P 连接保温——间隔过长时 libp2p 连接会被空闲回收，TUN 数据面
	// 每包都要重拨。因此**成功路径不引入任何延迟**，只有连续失败的成员
	// 才退避（它们本来就没有连接需要保温）。
	//
	// 退避的必要性：地址簿被污染时，每个失败的成员每轮都要在几十条不可达
	// 地址上并发拨号，稳态下数千个拨号 goroutine 挂着，内存被撑到 1G。
	lastMembers := ""
	// 冷启动细粒度轮询：成员表首次同步（约 15s）一到就立即开探，不等稳态
	// tick；首轮全网探测全部成功或 60s 超时后回落到 effProbe 稳态节奏。
	ticker := time.NewTicker(coldProbeTick)
	defer ticker.Stop()
	cold := true
	coldStart := time.Now()
	backoff := newProbeBackoff()
	probeLog := newProbeLogThrottle()
	for {
		select {
		case <-ctx.Done():
			log.Printf("[node] 收到退出信号")
			return
		case <-ticker.C:
		}
		members := node.NetMap().Members
		sig := membersSignature(members)
		if sig != lastMembers {
			log.Printf("[node] 成员表更新（%d 人）: %s", len(members), sig)
			lastMembers = sig
		}
		self := node.Info().VirtualIP
		now := time.Now()
		type probeTarget struct{ name, virtualIP string }
		var targets []probeTarget
		for _, m := range members {
			if !shouldProbe(self, m) {
				continue
			}
			if !backoff.due(m.VirtualIP, now) {
				continue
			}
			targets = append(targets, probeTarget{m.Name, m.VirtualIP})
		}
		results := make([]bool, len(targets))
		// 有界并发探测：串行时每个离线成员的拨号超时（8s）会把排在后面的
		// 在线成员拖住，10 成员 5 离线的首轮要 40s+。并发后坏成员只阻塞
		// 自己；同一对端不会重复探测（targets 唯一），跨对端拨号由 libp2p
		// swarm 的并发限制与 backoff 兜底，probeBackoff 自带锁可并发 record。
		var wg sync.WaitGroup
		sem := make(chan struct{}, probeWorkers)
		for i, t := range targets {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, t probeTarget) {
				defer wg.Done()
				defer func() { <-sem }()
				results[i] = probeOnce(ctx, node, probeLog, t.name, t.virtualIP)
				backoff.record(t.virtualIP, results[i], effProbe)
			}(i, t)
		}
		wg.Wait()
		if cold {
			allOK := len(targets) > 0
			for _, ok := range results {
				if !ok {
					allOK = false
				}
			}
			if allOK || time.Since(coldStart) > time.Minute {
				cold = false
				ticker.Reset(effProbe)
				log.Printf("[node] 冷启动探测完成，进入稳态节奏（%s）", effProbe)
			}
		}
		// 成员表里已消失的目标不再保留退避状态，避免 map 随成员更替增长。
		backoff.retain(members)
		probeLog.retain(members)
	}
}

// probeBackoffMax 连续失败成员的探测间隔上限。
//
// 取 60s 而非更长：probe 兼作连接保温，上限过高会让「其实已恢复、只是
// 探测连续失败」的成员久久不被重新纳入探测。
const probeBackoffMax = 60 * time.Second

// probeWorkers 单轮探测的并发上限。probeOnce 的拨号超时 8s，串行时一个
// 离线成员就把同一轮里排在后面的在线成员全拖住，冷启动首轮全网探测被
// 拖到几十秒。6 路并发下几十个成员 2~3 个拨号窗口内完成；同一对端仍由
// libp2p swarm 的拨号并发限制与 backoff 兜底，不会形成拨号风暴。
const probeWorkers = 6

// coldProbeTick 冷启动阶段的探测轮询间隔。成员表首次同步约在入网后 15s，
// 1s tick 让新成员到位后立即被探测，而不是再等一个稳态周期。首轮全网
// 探测全部成功或 60s 超时后 ticker.Reset(effProbe) 回落稳态节奏。
const coldProbeTick = time.Second

// probeBackoff 记录每个成员的探测退避状态（按虚拟 IP 归档——它是成员在
// 本网络里的稳定身份，换连接也不变）。
//
// 规则：连续失败 n 次的成员，下次探测延迟为 base × 2^(n-1)，上限
// probeBackoffMax。**第 1 次失败不延迟**：单次失败常是瞬时抖动，而 probe
// 还承担保温职责，不该因一次抖动就打乱已连通成员的探测节奏。
type probeBackoff struct {
	mu     sync.Mutex
	fails  map[string]int
	nextAt map[string]time.Time
}

func newProbeBackoff() *probeBackoff {
	return &probeBackoff{fails: make(map[string]int), nextAt: make(map[string]time.Time)}
}

// due 报告目标当前是否到达可探测时间（无记录即视为到期）。
func (b *probeBackoff) due(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	at, ok := b.nextAt[key]
	return !ok || !now.Before(at)
}

// record 记录一次探测结果：成功立即清零，失败推进退避窗口。
func (b *probeBackoff) record(key string, ok bool, base time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		delete(b.fails, key)
		delete(b.nextAt, key)
		return
	}
	n := b.fails[key] + 1
	b.fails[key] = n
	if n < 2 {
		return // 首次失败不延迟，下一轮照常探测
	}
	delay := base << (n - 1)
	if delay <= 0 || delay > probeBackoffMax {
		delay = probeBackoffMax
	}
	b.nextAt[key] = time.Now().Add(delay)
}

// retain 丢弃已不在成员表里的目标的退避状态。
func (b *probeBackoff) retain(members []netmapclient.Member) {
	alive := make(map[string]bool, len(members))
	for _, m := range members {
		if m.VirtualIP != "" {
			alive[m.VirtualIP] = true
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.fails {
		if !alive[k] {
			delete(b.fails, k)
		}
	}
	for k := range b.nextAt {
		if !alive[k] {
			delete(b.nextAt, k)
		}
	}
}

// shouldProbe 判断某个成员是否值得做 echo 探测。
//
// 跳过两类无意义目标，避免每轮对必然失败的成员反复拨号（刷日志 + 白耗流量）：
//   - 自己（虚拟 IP 相同）或虚拟 IP 缺失；
//   - 「幽灵成员」：从未通过 info 协议握手成功（Version 为空）且没有任何
//     可用 underlay 地址。它们通常只是 DHT/mDNS 里的陈旧记录，对端早已下线。
//
// 一旦对端真正上线并完成握手（Version 被填上），会被自动纳入探测。
func shouldProbe(selfIP string, m netmapclient.Member) bool {
	if m.VirtualIP == "" || m.VirtualIP == selfIP {
		return false
	}
	if m.Version == "" && len(m.Addrs) == 0 {
		return false
	}
	return true
}

// probeOnce 对单个成员做一次 echo 往返探测，返回是否成功（失败驱动退避）。
// 日志输出经 probeLogThrottle 降噪：只记状态变化与周期心跳。
func probeOnce(ctx context.Context, node *lanet.Client, plog *probeLogThrottle, name, virtualIP string) bool {
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// 出向候选：派生 ID 优先（与新版对端匹配）；同群老版本只认固定 ID，
	// 因此追加固定 ID 兜底（与 serverless/selfupdate 的迁移策略一致）。
	protos := []string{string(echoProtoFor(node.GroupKey(), node.LegacyProtocols()))}
	if p := string(echoProto); p != protos[0] {
		protos = append(protos, p)
	}
	stream, viaRelay, err := node.DialProtocols(pctx, virtualIP, protos)
	if err != nil {
		plog.report(name, virtualIP, "", false, 0, err)
		return false
	}
	payload := fmt.Sprintf("probe-%d", start.UnixMilli())
	// 建连预算不挤占echo测量窗口，否则慢拨号后的短超时会误判路径。
	echoCtx, echoCancel := context.WithTimeout(ctx, probeTimeout)
	defer echoCancel()
	echoStart := time.Now()
	err = probeExchange(echoCtx, stream, []byte(payload))
	if ctx.Err() == nil {
		node.ReportProbeResult(stream, time.Since(echoStart), err)
	}
	via := "direct"
	if viaRelay {
		via = "relay"
	}
	if err != nil {
		plog.report(name, virtualIP, via, false, 0, err)
		return false
	}
	plog.report(name, virtualIP, via, true, time.Since(start), nil)
	return true
}

// probeHeartbeatInterval 成员状态持续不变时 probe 日志的最低输出间隔。
// 期间用户仍可在控制台成员页看到实时在线/rtt，日志不必每轮复述。
const probeHeartbeatInterval = 10 * time.Minute

// probeLogThrottle probe 日志降噪。稳态探测 5s 一轮，每个可达成员都打一条
// OK 会把运行日志刷满（10 成员 ≈ 120 行/分钟）且几乎全是重复信息。规则：
//   - 状态变化（OK↔FAIL、direct↔relay）：立即输出——这才是需要看见的事件；
//   - 状态不变：每 probeHeartbeatInterval 输出一条心跳并附已持续时长，
//     证明成员仍被持续探测且可达；
//   - FAIL 与 OK 同规则：持续失败由 probeBackoff 限频（最坏 1 次/分钟），
//     进入持续失败后降为心跳节奏。
//
// 探测与保温节奏不受影响，只影响日志输出。
type probeLogThrottle struct {
	mu    sync.Mutex
	state map[string]*probeLogState
}

type probeLogState struct {
	ok      bool
	via     string
	since   time.Time // 当前状态开始时刻
	lastLog time.Time // 上次实际输出时刻
}

func newProbeLogThrottle() *probeLogThrottle {
	return &probeLogThrottle{state: make(map[string]*probeLogState)}
}

// report 按状态变化/心跳规则决定是否输出一条 probe 日志。
func (p *probeLogThrottle) report(name, virtualIP, via string, ok bool, rtt time.Duration, err error) {
	now := time.Now()
	p.mu.Lock()
	st, exists := p.state[virtualIP]
	if !exists || st.ok != ok || (ok && st.via != via) {
		p.state[virtualIP] = &probeLogState{ok: ok, via: via, since: now, lastLog: now}
		p.mu.Unlock()
		if ok {
			log.Printf("[probe] OK %s(%s) via=%s rtt=%s", name, virtualIP, via, rtt.Round(time.Millisecond))
		} else {
			log.Printf("[probe] FAIL %s(%s): %v", name, virtualIP, err)
		}
		return
	}
	heartbeat := now.Sub(st.lastLog) >= probeHeartbeatInterval
	if heartbeat {
		st.lastLog = now
	}
	dur := now.Sub(st.since).Round(time.Second)
	p.mu.Unlock()
	if !heartbeat {
		return
	}
	if ok {
		log.Printf("[probe] OK %s(%s) via=%s rtt=%s（已持续 %s）", name, virtualIP, via, rtt.Round(time.Millisecond), dur)
	} else {
		log.Printf("[probe] FAIL %s(%s): %v（已持续 %s）", name, virtualIP, err, dur)
	}
}

// retain 丢弃已不在成员表里的目标的日志状态。
func (p *probeLogThrottle) retain(members []netmapclient.Member) {
	alive := make(map[string]bool, len(members))
	for _, m := range members {
		if m.VirtualIP != "" {
			alive[m.VirtualIP] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.state {
		if !alive[k] {
			delete(p.state, k)
		}
	}
}

// membersSignature 成员表摘要（稳定顺序）。
func membersSignature(members []netmapclient.Member) string {
	type row struct{ ip, name string }
	rows := make([]row, 0, len(members))
	for _, m := range members {
		rows = append(rows, row{m.VirtualIP, m.Name})
	}
	for i := 0; i < len(rows); i++ {
		for j := i + 1; j < len(rows); j++ {
			if rows[j].ip < rows[i].ip {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
	}
	parts := make([]string, len(rows))
	for i, r := range rows {
		parts[i] = r.name + "@" + r.ip
	}
	return strings.Join(parts, ", ")
}

func networkLabel(key string) string {
	if key == "" {
		return "public(公共网络)"
	}
	return "private(" + key + ")"
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// atoiOr 解析十进制整数，失败或空串时返回 def。
func atoiOr(s string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return def
	}
	return n
}

// envDurationOr 读取环境变量并按 Go duration 解析（如 20s/1m）；
// 未设置或解析失败返回 0（视为「未显式指定」，回落配置文件/内置默认）。
func envDurationOr(k string) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("[node] 环境变量 %s=%q 无法解析为时长，忽略", k, v)
		return 0
	}
	return d
}

// parseBoolLike 宽松布尔解析：true/1/yes/on 为真，false/0/no/off 为假，
// 其余按真处理前已由调用方哨兵值拦截，这里兜底返回原字符串非空的真值语义。
func parseBoolLike(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "false", "0", "no", "off":
		return false
	default:
		return true
	}
}

// publicDHTMinutesOr 公共 DHT 时长归一化：≤0（旧配置未设置）一律回落到默认 10 分钟。
func publicDHTMinutesOr(v int) int {
	if v <= 0 {
		return 10
	}
	return v
}

// resolvePublicDHT 解析公共 DHT 开关的最终生效值。
//
// flagVal 为命令行/环境变量的原始字符串，约定 "@@unset@@" 表示「本次未传」：
//   - 未传 → 采用配置文件的值（cfgVal）；
//   - 传了 → 用显式值覆盖配置（"1"/"true"（忽略大小写）为真，其余为假）。
//
// 这一点必须用哨兵而非 flag.Bool：flag.Bool 的零值 false 无法区分
// 「用户显式传了 false」与「用户根本没传」，会让配置文件里的 true
// 被无声忽略（历史 bug：`-public-dht` 曾是无条件 OR，传什么都会开启）。
func resolvePublicDHT(flagVal string, cfgVal bool) bool {
	if flagVal == "@@unset@@" {
		return cfgVal
	}
	return flagVal == "1" || strings.EqualFold(flagVal, "true")
}

// resolveNetworkKey 解析网络密钥，返回 (生效密钥, 是否历史公共网络)。
//
// 优先级：命令行/环境变量 > 配置文件 > 按身份派生默认网络。
// 迁移规则（为什么要区分「未设置」与「显式留空」）：
//   - 老版本留空 = 固定公共网络密钥 lanet/public，所有零配置节点同网。
//     若升级后直接改成「按身份派生」，老节点会静默脱离原网络，互相失联。
//   - 因此：配置文件从未写过 network_key（nil）→ 判定为老部署，保持
//     历史公共网络（legacy=true），升级后网络关系不变，零迁移。
//   - 而显式留空（""）视为新语义：使用按身份派生的本机专属默认网络，
//     避免所有零配置用户挤在一张超大网里。
//   - 非空值一律照用（自定义密钥不受影响）。
func resolveNetworkKey(flagVal string, cfgVal *string) (string, bool) {
	// 命令行/环境变量显式给了值（含显式空串）→ 按新语义处理：
	// 空串 = 本机专属默认网络（非 legacy）。
	if flagVal != "@@unset@@" {
		return flagVal, false
	}
	if cfgVal == nil {
		// 老配置文件没有该字段：保持历史公共网络，避免升级后失联。
		return "", true
	}
	return *cfgVal, false
}

// tolerantWriter 逐个写出、忽略单个目标错误（io.MultiWriter 遇错即返回，
// windowsgui 下 stderr 无效会把整个日志写挂）。
type tolerantWriter struct{ ws []io.Writer }

func (w tolerantWriter) Write(p []byte) (int, error) {
	for _, wr := range w.ws {
		_, _ = wr.Write(p)
	}
	return len(p), nil
}

// firstNonEmpty 返回第一个非空值（全部为空则返回空串）。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// derefStr 读取 *string 配置值：nil（老配置未写该字段 / 页面未提供）按空串处理。
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// parseBootstrapSeeds 把「连接种子」输入解析成引导地址列表。
//
// 只认地址：逗号分隔，逐项去空白，空项跳过。历史字面量 none / public 不是地址，
// 单独收集返回，由调用方决定提示文案——不静默丢弃，也不当成地址塞给 SDK
// （塞进去只会在 serverless 里被跳过并打一行「引导地址被忽略」）。
func parseBootstrapSeeds(raw string) (addrs, legacy []string) {
	for _, a := range strings.Split(raw, ",") {
		switch a = strings.TrimSpace(a); a {
		case "":
		case "none", "public":
			legacy = append(legacy, a)
		default:
			addrs = append(addrs, a)
		}
	}
	return addrs, legacy
}

// hasFlag 判断命令行是否包含指定 flag（不解析值，仅检测 -flag / --flag 形式）。
// osArgs 为可注入变量，便于单元测试。
var osArgs = os.Args

func hasFlag(name string) bool {
	prefix := "-" + name
	for _, arg := range osArgs[1:] {
		if arg == prefix || arg == "-"+prefix {
			return true
		}
	}
	return false
}

// exeDir 可执行文件所在目录（双击启动时配置/身份/状态文件都落在这里）。
func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

// defaultIdentityPath 身份密钥固定路径：Windows 放**配置文件同目录**的
// node.key（与 lanet.db / lanet.log 同锚点，整个文件夹移动/改名都不断链），
// 其他平台维持容器约定 /data/node.key。路径不写入配置、不对外展示，
// 文件不存在即视为新用户，由 SDK 自动创建新身份。
//
// 必须返回**绝对路径**：Windows 服务（SCM 拉起，CWD=System32）、计划任务、
// 以及一切从别的目录启动 exe 的场景，进程 CWD 都不是程序目录。返回裸相对名
// "node.key" 会让节点在 CWD 下新建一个全新身份——PeerID 与虚拟 IP 双双漂移，
// 成员表 / 防火墙 / 转发规则 / 已审批信任全部对不上。0.5.39 及以前的服务模式
// 实测如此：身份落到了 C:\Windows\System32\node.key。
func defaultIdentityPath(configPath string) string {
	if runtime.GOOS != "windows" {
		return "/data/node.key"
	}
	dir := filepath.Dir(configPath)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Join(dir, "node.key")
}

// nodeConfig lanet.json 配置文件结构。
// 双击/零参数启动时全靠它；Web 控制台「节点配置」编辑的就是这个文件，
// 保存后重启程序生效（防火墙与转发映射在控制台里是热生效的，不在此列）。
type nodeConfig struct {
	Name string `json:"name"`
	// NetworkKey 网络密钥（*string 以便区分「未设置」与「显式留空」）：
	//   - nil   = 老配置文件从未写过该字段 → 视为历史公共网络（迁移兼容）；
	//   - ""     = 用户显式留空 → 使用按身份派生的本机专属默认网络；
	//   - 非空   = 用户指定的网络密钥。
	// 详见 resolveNetworkKey 的迁移规则。
	NetworkKey *string `json:"network_key,omitempty"`
	// Bootstrap 连接种子（*string 以便区分「未提供」与「显式留空」）：
	//   - nil = 老配置/页面未提供 → 沿用原值（或按未配置种子处理）；
	//   - ""  = 用户显式留空 → 使用内置入口种子（DisableDefaultSeed 为 true
	//     时才真的是「无种子」，只走私有 DHT + mDNS）；
	//   - 非空 = 逗号分隔的成员 multiaddr（须带 /p2p/<节点ID>，见 p2pkit.ValidateSeedSpec）。
	// 历史字面量 none / public 不再是合法值，且被归一为「未填写」（见
	// p2pkit.StripLegacySeedLiterals）：公共引导由「公共 DHT 临时引导」开关
	// （EnablePublicDHT）单独决定，与种子字段无关。
	Bootstrap *string `json:"bootstrap,omitempty"`
	// DisableDefaultSeed 关闭内置默认入口种子（默认 false = 使用内置入口）：
	// 留空连接种子时是否仍用 p2pkit.DefaultEntrySeed 做首次接触。仅在同局域网
	// 自发现、或需要完全离线运行时才需要关闭。nil = 未设置（按默认 false）。
	// 解析规则见 p2pkit.ResolveSeedSpec。
	DisableDefaultSeed *bool  `json:"disable_default_seed,omitempty"`
	Console            string `json:"console"`
	ConsolePassword    string `json:"console_password,omitempty"`
	Firewall           string `json:"firewall"`
	Listen             string `json:"listen"`
	// Advertise 自定义对外地址（0.5.66，替换语义）：逗号分隔 "IP:端口" 或
	// 完整 multiaddr。设置后连接码 / 连接种子 / 对外通告只使用这批地址，
	// 自动枚举的网卡地址不再对外出现；留空 = 系统自动获取（默认）。
	// 典型场景：NAT/EIP（云主机公网 IP 不在网卡上）、容器端口映射、
	// 多网卡噪音。端口必须与实际监听一致——默认随机端口时需先固定 -listen。
	// 填错的代价：新节点拿不到本机真实地址（已在网好友不受影响，地址簿有
	// 历史真实地址），控制台 UI 提示了这一点。
	Advertise       string `json:"advertise,omitempty"`
	EnablePublicDHT bool   `json:"enable_public_dht"` // 公共 DHT 兜底开关（默认关闭，v0.5.16 起语义反转）
	// PublicDHTMinutes 公共 DHT 临时引导的最长运行分钟数（默认 10）。
	// 开启公共 DHT 后：连上第一个同群成员立即退出；超时仍未连上也退出。
	// 控制台可改，重启生效。
	PublicDHTMinutes int   `json:"public_dht_minutes,omitempty"`
	ProbeSec         int   `json:"probe_seconds"`
	Tun              *bool `json:"tun,omitempty"` // 虚拟网卡 TUN；nil = 默认开启（兼容旧配置文件）
	// TunCompression 控制 TUN 智能压缩；nil = 默认开启，重启生效。
	TunCompression *bool `json:"tun_compression,omitempty"`
	// dns 字段已移除：.lanet DNS 强制开启（无开关），旧配置遗留 dns 键被忽略。
	// self_update 字段已移除：P2P 自动更新强制开启（签名信任锚保证安全）。
	// 旧配置文件里遗留的 self_update 键会被 json 忽略，无副作用。
	GitHubToken string `json:"github_token,omitempty"` // 私有仓库检查更新用（contents:read）
	// Autorun 开机自启（仅控制台 PUT 请求体使用，GET 走注册表实时查询）。
	// 不落 lanet.json：真实状态在注册表 Run 键，避免两处状态不一致。
	Autorun *bool `json:"autorun,omitempty"`
	// RequireApproval 是否要求连接审批（默认 true）：开启后陌生节点必须经
	// 用户同意（类似加好友）才能互连；关闭则同网络密钥的节点可直接互连。
	// nil = 未设置（按默认 true）。
	RequireApproval *bool `json:"require_approval,omitempty"`
	// AutoAccept 自动同意连接申请（默认 false）：无人值守中央服务器用。
	// 开启后陌生节点无需人工审批即自动信任——会放弃「加好友」这道边界。
	AutoAccept *bool `json:"auto_accept,omitempty"`
	// DBPath 地址簿数据库路径（默认 exe 同目录 lanet.db，"-" = 仅内存）。
	DBPath string `json:"db_path,omitempty"`
	// LegacyProtocols 迁移逃生开关（0.5.34 起）：置 true 退回历史固定协议 ID
	// （/lanet/info、/lanet/unfriend、/lanet/kad 等），用于与未升级的老版本
	// 对端互通。默认 false = 启用按群派生的私有协议（跨群噪音在协商层归零）。
	// nil = 未设置（按默认 false）。
	LegacyProtocols *bool `json:"legacy_protocols,omitempty"`
	// 防吸血连接与中继限额（*int 以便未提供时保留原值，0 可显式表示禁止中继）。
	MaxConns       *int `json:"max_conns,omitempty"`
	RelayRateMB    *int `json:"relay_rate_mb,omitempty"`
	RelayHourlyMB  *int `json:"relay_hourly_mb,omitempty"`
	RelayCircuitMB *int `json:"relay_circuit_mb,omitempty"`

	bootstrapAddrs []string `json:"-"` // 运行时由 Bootstrap 解析而来
}

// defaultNodeConfig 开箱即用默认值：节点名、连接种子留空（= 使用内置入口种子做
// 首次接触，见 p2pkit.ResolveSeedSpec）、不接触公共 DHT、控制台全开。
//
// 节点名优先取环境变量 LANET_NAME（容器编排里显式指定的名字），否则退回主机名。
// 容器里 os.Hostname() 通常是容器短 ID（12 位十六进制，如 52b57e329f43），既没
// 可读性，又会与运行时生效名（被 LANET_NAME / -name 覆盖）不一致——表现为控制台
// 页眉显示 fnos、节点配置页却显示 52b57e329f43。有 LANET_NAME 时直接以它落盘，
// 文件值与生效值从第一次启动就一致。
func defaultNodeConfig() *nodeConfig {
	name := strings.TrimSpace(os.Getenv("LANET_NAME"))
	if name == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			name = h
		} else {
			name = "node"
		}
	}
	return &nodeConfig{
		Name: name,
		// 显式写空串（而非省略字段）：新生成的配置文件明确表达「使用按身份
		// 派生的本机专属默认网络」，避免日后被迁移逻辑误判为老配置。
		// 要与他人互通，把这里改成双方约定的相同密钥即可。
		NetworkKey: strPtr(""),
		// 连接种子留空（nil = 不写该键）：私有 DHT + mDNS 发现，不接触公共设施。
		Console:          "127.0.0.1:8900",
		Firewall:         "allow-all",
		PublicDHTMinutes: 10,
		ProbeSec:         20,
		Tun:              boolPtr(true),
		TunCompression:   boolPtr(true),
		// 连接审批默认开启：陌生节点需用户同意后才互连（类似加好友）。
		// 无人值守的中央服务器可把 auto_accept 置 true 免除人工审批。
		RequireApproval: boolPtr(true),
		AutoAccept:      boolPtr(false),
	}
}

func (nc *nodeConfig) tunCompressionEnabled() bool {
	return nc.TunCompression == nil || *nc.TunCompression
}

// resolveTriBool 三态布尔解析：显式传值（"true"/"false"/"1"/"0"）优先，
// 其次配置文件（nil = 未设置），最后默认值。用于审批这类「默认开启、
// 允许关闭」的开关——不能用 flag.Bool，其零值 false 无法区分未传与显式 false。
func resolveTriBool(flagVal string, cfgVal *bool, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(flagVal)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	if flagVal != "@@unset@@" && strings.TrimSpace(flagVal) != "" {
		// 传了非法值：按默认处理，但明确提示，避免静默误配。
		log.Printf("[node] 布尔参数取值无法识别（%q），按默认 %v 处理", flagVal, def)
	}
	if cfgVal != nil {
		return *cfgVal
	}
	return def
}

// boolPtr 返回布尔指针（配置文件可选字段用）。
func boolPtr(v bool) *bool { return &v }

// strPtr 返回字符串指针（配置文件可选字段用）。
func strPtr(v string) *string { return &v }

// save 原子写入配置文件。
func (nc *nodeConfig) save(path string) error {
	data, err := json.MarshalIndent(nc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// nodeRuntime 当前进程实际生效的运行参数。可能来自命令行/环境变量，
// 与 lanet.json 保存值不一致（配置页据此提示「重启后才切换」）。
type nodeRuntime struct {
	Name       string
	NetworkKey string
	Console    string
	Listen     string
	// Advertise 自定义对外地址（0.5.66，替换语义；空 = 自动枚举）。
	Advertise        string
	Firewall         string
	EnablePublicDHT  bool
	PublicDHTMinutes int
	Tun              bool
	TunCompression   bool
	// 连接审批（加好友式）：RequireApproval 是否需要用户同意；
	// AutoAccept 自动同意（无人值守中央服务器）；DBPath 地址簿路径。
	RequireApproval bool
	AutoAccept      bool
	DBPath          string
	// LegacyProtocols 迁移逃生开关（0.5.34）：true = 退回历史固定协议 ID。
	LegacyProtocols bool
	// DisableDefaultSeed 关闭内置默认入口种子（留空连接种子时不再连内置入口）。
	DisableDefaultSeed bool
	// RelayLimits 启动期生效的连接数与中继防吸血配额。
	RelayLimits p2pkit.RelayLimitsConfig
}

// networkID 运行时网络标识（与 SDK/控制台页眉一致）：standalone- + 群组指纹。
// 官方程序固定使用官方渠道派生（与 GroupKey 历史结果一致，老网络不变）。
func networkID(networkKey string) string {
	return "standalone-" + serverless.GroupFingerprint(serverless.GroupKey(serverless.ChannelOfficial, networkKey))
}

// nodeConfigRoutes 节点配置 API：GET 读取 / PUT 保存（写回 lanet.json，重启生效）。
// GET 同时返回 runtime（当前进程实际生效值），前端据此提示与文件保存值的差异。
//
// nodeRef 延迟取运行中的 SDK Client（调用时 node 可能尚未入网，返回 nil 即
// 跳过运行期字段）：GET 用它输出 system_addrs——系统自动枚举的分享地址，
// 作为「对外地址」输入框的默认填充与「恢复默认」的数据源。自定义地址生效时
// 它仍返回自动枚举结果（SDK 侧刻意绕开替换），保证用户始终能看到系统默认。
func nodeConfigRoutes(path string, eff nodeRuntime, nodeRef func() *lanet.Client) map[string]http.HandlerFunc {
	read := func() nodeConfig {
		nc, err := readNodeConfigFile(path)
		if err != nil {
			return nodeConfig{}
		}
		return *nc
	}
	return map[string]http.HandlerFunc{
		"GET /api/node-config": func(w http.ResponseWriter, r *http.Request) {
			nc := read()
			tunOn := nc.Tun == nil || *nc.Tun
			requireApprovalOn := nc.RequireApproval == nil || *nc.RequireApproval
			autoAcceptOn := nc.AutoAccept != nil && *nc.AutoAccept
			maxConnsSaved, relayRateSaved, relayHourlySaved, relayCircuitSaved := relayLimitFieldsOrDefault(&nc)
			liveRelayLimits := eff.RelayLimits.Normalize()
			liveRelayUsedMB := 0.0
			if c := nodeRef(); c != nil {
				snap := c.RelayGuardSnapshot()
				liveRelayLimits = snap.Limits
				liveRelayUsedMB = float64(snap.HourlyUsedBytes) / (1024 * 1024)
			}
			resp := map[string]any{
				"config_path": path,
				"name":        nc.Name,
				// name_env 标记当前进程的节点名来自环境变量 LANET_NAME（容器编排
				// 常见，优先级高于配置文件）：此时文件里的 name 往往是首次启动
				// 写入的容器主机名（容器短 ID），与生效名不一致。前端据此把名称
				// 输入框回填为实际生效值并说明来源，避免页眉与配置页各显示一个名字。
				"name_env":    os.Getenv("LANET_NAME") != "",
				"network_key": nc.NetworkKey,
				// network_key_env 标记当前进程的网络密钥来自环境变量
				// LANET_NETWORK_KEY（容器编排常见）：lanet.json 里可能没有该值，
				// 前端据此把输入框回填为实际生效值，避免「容器里填了密钥、页面上是空的」。
				"network_key_env": os.Getenv("LANET_NETWORK_KEY") != "",
				"bootstrap":       derefStr(nc.Bootstrap),
				// default_entry_seed 内置入口种子（只读）：连接种子留空时实际
				// 使用的入口。前端在留空提示里展示它，让用户知道留空会连哪里。
				"default_entry_seed": p2pkit.DefaultEntrySeed,
				// disable_default_seed 是否关闭内置入口（留空 = 只走私有 DHT + mDNS）。
				"disable_default_seed": nc.DisableDefaultSeed != nil && *nc.DisableDefaultSeed,
				"console":              nc.Console,
				"has_password":         nc.ConsolePassword != "",
				"firewall":             nc.Firewall,
				"listen":               nc.Listen,
				// advertise 自定义对外地址（替换语义）：文件保存值；空 = 自动枚举。
				// system_addrs 系统自动枚举的分享地址（IP:端口），供输入框默认
				// 填充与「恢复默认」；runtime.advertise 当前进程实际生效值。
				"advertise":          nc.Advertise,
				"no_public_dht":      true, // 兼容旧前端字段，恒 true（v0.5.16 起默认关闭公共 DHT）
				"enable_public_dht":  nc.EnablePublicDHT,
				"public_dht_minutes": publicDHTMinutesOr(nc.PublicDHTMinutes),
				"probe_seconds":      nc.ProbeSec,
				"tun":                tunOn,
				"tun_compression":    nc.tunCompressionEnabled(),
				"autorun":            isAutorunEnabled(),
				"autorun_supported":  autorunSupported(),
				"autorun_kind":       autorunKind(),
				"require_approval":   requireApprovalOn,
				"auto_accept":        autoAcceptOn,
				"db_path":            nc.DBPath,
				// 私有协议逃生开关（0.5.34）：true = 历史固定协议 ID（老版本互通），
				// 默认 false = 按群派生（跨群噪音协商层归零）。控制台不展示开关，
				// 仅编辑 lanet.json / 环境变量 LANET_LEGACY_PROTOCOLS 可改。
				"legacy_protocols": nc.LegacyProtocols != nil && *nc.LegacyProtocols,
				"max_conns":        maxConnsSaved,
				"relay_rate_mb":    relayRateSaved,
				"relay_hourly_mb":  relayHourlySaved,
				"relay_circuit_mb": relayCircuitSaved,
				"runtime": map[string]any{
					"name":                 eff.Name,
					"network_key":          eff.NetworkKey,
					"network_id":           networkID(eff.NetworkKey),
					"network_text":         networkLabel(eff.NetworkKey),
					"console":              eff.Console,
					"listen":               eff.Listen,
					"advertise":            eff.Advertise,
					"firewall":             eff.Firewall,
					"enable_public_dht":    eff.EnablePublicDHT,
					"public_dht_minutes":   eff.PublicDHTMinutes,
					"tun":                  eff.Tun,
					"tun_compression":      eff.TunCompression,
					"require_approval":     eff.RequireApproval,
					"auto_accept":          eff.AutoAccept,
					"db_path":              eff.DBPath,
					"disable_default_seed": eff.DisableDefaultSeed,
					"max_conns":            liveRelayLimits.MaxConns,
					"relay_rate_mb":        liveRelayLimits.RateMBPerSec,
					"relay_hourly_mb":      liveRelayLimits.HourlyMB,
					"relay_circuit_mb":     liveRelayLimits.CircuitMB,
					"relay_hourly_used_mb": liveRelayUsedMB,
				},
			}
			// 系统自动枚举的分享地址（IP:端口）：入网成功后才有——启动早期
			// 请求（node 尚未就绪）跳过，前端对空值有兜底。
			if c := nodeRef(); c != nil {
				resp["system_addrs"] = c.SystemShareHostPorts()
			}
			writeJSONLocal(w, http.StatusOK, resp)
		},
		"PUT /api/node-config": func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				nodeConfig
				// PartialPublicDHT 标记「仅更新公共 DHT 开关及时长」的轻量请求
				// （控制台开关点击时调用：运行时已即时生效，这里只持久化配置意图）。
				PartialPublicDHT *bool `json:"partial_public_dht"`
				// PartialApproval 标记「仅更新连接审批开关」的轻量请求
				// （控制台复选框点击时调用：无需重启即可持久化，重启后生效）。
				PartialApproval *bool `json:"partial_approval"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": "请求体非法: " + err.Error()})
				return
			}
			// 仅连接审批开关的轻量持久化（不改动其它字段）。
			if req.PartialApproval != nil && req.Name == "" && req.Console == "" {
				cur := read()
				if req.RequireApproval != nil {
					cur.RequireApproval = req.RequireApproval
				}
				if req.AutoAccept != nil {
					cur.AutoAccept = req.AutoAccept
				}
				if err := cur.save(path); err != nil {
					writeJSONLocal(w, http.StatusInternalServerError, map[string]string{"error": "保存失败: " + err.Error()})
					return
				}
				writeJSONLocal(w, http.StatusOK, map[string]any{"saved": true, "restart_required": true})
				return
			}
			// 仅公共 DHT 开关的轻量持久化（不改动其它字段，不触发重启校验）。
			if req.PartialPublicDHT != nil && req.Name == "" && req.Console == "" {
				cur := read()
				cur.EnablePublicDHT = *req.PartialPublicDHT
				if req.PublicDHTMinutes > 0 {
					cur.PublicDHTMinutes = req.PublicDHTMinutes
				}
				if err := cur.save(path); err != nil {
					writeJSONLocal(w, http.StatusInternalServerError, map[string]string{"error": "保存失败: " + err.Error()})
					return
				}
				writeJSONLocal(w, http.StatusOK, map[string]any{"saved": true, "restart_required": false})
				return
			}
			// autorun-only 请求（Windows 服务自启复选框即时切换）：只带
			// autorun 字段，不走完整表单校验，改完即返回。
			if req.Autorun != nil && req.Name == "" && req.Console == "" {
				if !autorunSupported() {
					writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": "当前平台不支持开机自启"})
					return
				}
				if err := setAutorunEnabled(*req.Autorun); err != nil {
					writeJSONLocal(w, http.StatusInternalServerError, map[string]string{"error": "开机自启设置失败: " + err.Error()})
					return
				}
				writeJSONLocal(w, http.StatusOK, map[string]any{"saved": true, "restart_required": false})
				return
			}
			switch req.Firewall {
			case "deny-all", "allow-list", "allow-all", "":
				// 空 = 页面未提供（防火墙已移入独立页签配置），保留原值
			default:
				writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": "firewall 必须是 deny-all / allow-list / allow-all"})
				return
			}
			if req.Firewall == "" {
				req.Firewall = read().Firewall
			}
			if req.Console == "" || req.Name == "" {
				writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": "name 与 console 不能为空"})
				return
			}
			if req.ProbeSec < 0 {
				req.ProbeSec = 20
			}
			// 公共 DHT 时长：≤0 视为页面未提供（旧版控制台），保留原值/默认 10。
			if req.PublicDHTMinutes <= 0 {
				prev := read()
				req.PublicDHTMinutes = publicDHTMinutesOr(prev.PublicDHTMinutes)
			}
			prev := read()
			// 网络密钥：nil = 请求体没带该字段 → 保留原值。整份保存会把未提供
			// 的字段按零值落盘，而 network_key 一旦丢了节点就会切到「按身份
			// 派生的本机专属网络」（虚拟 IP 变、成员表清空），代价极大；
			// 显式空串才是用户意图（清空 = 回到专属默认网络）。
			if req.NetworkKey == nil {
				req.NetworkKey = prev.NetworkKey
			}
			// 私有仓库更新令牌：控制台不提供该输入框，空串一律保留原值
			// （否则每次「保存节点配置」都会把令牌抹掉）。
			if req.GitHubToken == "" {
				req.GitHubToken = prev.GitHubToken
			}
			// 连接种子：nil = 页面未提供（保留原值）；显式空串 = 清空（用户把
			// 输入框删空就是「不配自定义种子」，必须能落盘）；非空必须过校验，
			// 误填（如 public / 裸节点 ID / 缺 /p2p 组件）在保存那一刻报错，
			// 而不是等到重启后日志里出现「引导地址被忽略」。
			if req.Bootstrap == nil {
				req.Bootstrap = prev.Bootstrap
			} else if spec := strings.TrimSpace(*req.Bootstrap); spec == "" {
				req.Bootstrap = nil
			} else if err := p2pkit.ValidateSeedSpec(spec); err != nil {
				writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": "连接种子： " + err.Error()})
				return
			} else {
				req.Bootstrap = strPtr(spec)
			}
			// 内置入口开关：页面未提供（旧版控制台）时保留原值。显式 true 表示
			// 「留空就真的不连任何入口」，因此它和「清空连接种子」是两件事：
			// 清空 = 用内置入口，清空 + 勾选 = 只走私有 DHT + mDNS。
			if req.DisableDefaultSeed == nil {
				req.DisableDefaultSeed = prev.DisableDefaultSeed
			}
			if req.Tun == nil {
				req.Tun = prev.Tun // 页面未提供（旧版控制台）时保留原值
			}
			if req.TunCompression == nil {
				req.TunCompression = prev.TunCompression
			}
			// 连接审批：页面未提供（旧版控制台）时保留原值。
			if req.RequireApproval == nil {
				req.RequireApproval = prev.RequireApproval
			}
			if req.AutoAccept == nil {
				req.AutoAccept = prev.AutoAccept
			}
			if req.DBPath == "" {
				req.DBPath = prev.DBPath
			}
			// 私有协议逃生开关：页面未提供（无该控件）时保留原值。
			if req.LegacyProtocols == nil {
				req.LegacyProtocols = prev.LegacyProtocols
			}
			// 防吸血配额：校验合法范围，未提供字段保留原值。
			if err := validateRelayLimitFields(&req.nodeConfig); err != nil {
				writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			preserveRelayLimitFields(&req.nodeConfig, &prev)
			// 自定义对外地址（0.5.66）：**无条件采用**请求值（含空串 = 恢复
			// 自动枚举）。与 Bootstrap「空串保留原值」不同：这里空串是合法的
			// 显式意图（用户清空输入框 = 关闭自定义），不能与「旧版前端未提供」
			// 混淆——控制台页面随二进制内嵌升级，不存在持久化的旧前端。
			// 非法项直接拒绝而不静默跳过：这里写的是配置意图，错了该让用户
			// 看到报错，而不是保存后无声回退自动枚举。
			// 0.5.72 起控制台用多行文本框（一行一个地址）：换行在这里归一化
			// 成逗号，配置文件/环境变量仍保持逗号分隔格式；校验与解析逻辑不变。
			req.Advertise = normalizeAdvertiseInput(req.Advertise)
			if req.Advertise != "" {
				if err := p2pkit.ValidateAdvertiseSpec(req.Advertise); err != nil {
					writeJSONLocal(w, http.StatusBadRequest, map[string]string{"error": "对外地址： " + err.Error()})
					return
				}
			}
			// 开机自启：平台支持时按请求值切换（立即生效，无需重启）。
			if req.Autorun != nil && autorunSupported() {
				if err := setAutorunEnabled(*req.Autorun); err != nil {
					writeJSONLocal(w, http.StatusInternalServerError, map[string]string{"error": "开机自启设置失败: " + err.Error()})
					return
				}
			}
			// 密码语义：传了非空密码 → 覆盖；留空 → 保持不变（空密码 = 未设置）。
			// GET 不回传密码明文，所以 req.ConsolePassword 为空时不能当作"删除"。
			if req.ConsolePassword == "" {
				req.ConsolePassword = prev.ConsolePassword
			}
			if err := req.save(path); err != nil {
				writeJSONLocal(w, http.StatusInternalServerError, map[string]string{"error": "保存失败: " + err.Error()})
				return
			}
			// 中继速率与每小时总流量上限立即热生效（最大连接数与单条电路上限重启生效）。
			if c := nodeRef(); c != nil {
				c.UpdateRelayLimits(relayLimitsFromNodeConfig(&req.nodeConfig))
			}
			log.Printf("[node] 节点配置已保存到 %s（中继带宽/小时流量已即时生效，其余改动重启程序后生效）", path)
			writeJSONLocal(w, http.StatusOK, map[string]any{"saved": true, "restart_required": true})
		},
	}
}

// writeJSONLocal 统一 JSON 响应（节点配置 API 用）。
func writeJSONLocal(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
