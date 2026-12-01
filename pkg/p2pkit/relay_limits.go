package p2pkit

import (
	"context"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
	"golang.org/x/time/rate"
)

// RelayTier 中继准入分层：区分拒绝、本群成员协助、全域跨密钥/跨渠道打洞协助。
type RelayTier uint8

const (
	// RelayTierDeny 拒绝预约或中继转发。
	RelayTierDeny RelayTier = iota
	// RelayTierGroup 本群（同网络密钥且同渠道验组通过）中继主池。
	RelayTierGroup
	// RelayTierGlobalAssist 全域共享开启时的跨密钥/跨渠道轻量打洞跳板小池。
	RelayTierGlobalAssist
)

// RelayTierACL 可选的分层中继准入接口。
// 若 HostSpec.RelayACL 实现了本接口，准入器按分层走独立配额池；
// 未实现时回落到标准 relayv2.ACLFilter（允许者按 RelayTierGroup 处理）。
type RelayTierACL interface {
	relayv2.ACLFilter
	RelayReserveTier(p peer.ID, a ma.Multiaddr) RelayTier
	RelayConnectTier(src peer.ID, a ma.Multiaddr, dst peer.ID) RelayTier
}

const (
	// DefaultMaxConns 默认全机最大 P2P 总连接数。
	DefaultMaxConns = 256
	// MinMaxConns / MaxMaxConns 允许配置的总连接数边界。
	MinMaxConns = 32
	MaxMaxConns = 1024

	// DefaultRelayRateMB 默认中继总带宽上限（MB/s，约 16 Mbps）。
	DefaultRelayRateMB = 2
	// MaxRelayRateMB 允许配置的中继总带宽上限（MB/s）。
	MaxRelayRateMB = 100

	// DefaultRelayHourlyMB 默认每小时中继总流量上限（MB/小时 = 1 GiB/时）。
	DefaultRelayHourlyMB = 1024
	// MinRelayHourlyMB / MaxRelayHourlyMB 允许配置的小时流量上限边界（MB）。
	MinRelayHourlyMB = 64
	MaxRelayHourlyMB = 102400

	// DefaultRelayCircuitMB 默认本群单条中继电路单向流量上限（MB）。
	DefaultRelayCircuitMB = 32
	// MinRelayCircuitMB / MaxRelayCircuitMB 允许配置的单条电路流量边界（MB）。
	MinRelayCircuitMB = 4
	MaxRelayCircuitMB = 256

	// 全域协助打洞跳板单条电路硬封顶（不可调大，防止被异群/异渠道当免费文件传输中继）。
	// DCUtR 打洞握手仅需数 KB 与 1~3 秒，1 MiB / 30s 充裕且安全。
	relayGlobalAssistCircuitBytes    int64 = 1 << 20
	relayGlobalAssistCircuitDuration       = 30 * time.Second

	relayHourlyBuckets = 60 // 60 个 1 分钟桶，构成平滑滑动 1 小时流量窗口
)

// RelayLimitsConfig 节点连接与中继防吸血配额配置。
// 零值结构体自动使用安全默认值；需彻底关闭帮别人中继时置 DisableRelay=true。
type RelayLimitsConfig struct {
	MaxConns     int  `json:"max_conns"`
	DisableRelay bool `json:"disable_relay"`
	RateMBPerSec int  `json:"relay_rate_mb"`
	HourlyMB     int  `json:"relay_hourly_mb"`
	CircuitMB    int  `json:"relay_circuit_mb"`
}

// DefaultRelayLimitsConfig 返回开箱即安全的中继与连接默认配额。
func DefaultRelayLimitsConfig() RelayLimitsConfig {
	return RelayLimitsConfig{
		MaxConns:     DefaultMaxConns,
		DisableRelay: false,
		RateMBPerSec: DefaultRelayRateMB,
		HourlyMB:     DefaultRelayHourlyMB,
		CircuitMB:    DefaultRelayCircuitMB,
	}
}

// Normalize 归一化并钳制越界参数，零值补全默认值。
func (c RelayLimitsConfig) Normalize() RelayLimitsConfig {
	if c.MaxConns <= 0 {
		c.MaxConns = DefaultMaxConns
	}
	if c.MaxConns < MinMaxConns {
		c.MaxConns = MinMaxConns
	}
	if c.MaxConns > MaxMaxConns {
		c.MaxConns = MaxMaxConns
	}

	if c.DisableRelay {
		c.RateMBPerSec = 0
	} else {
		if c.RateMBPerSec <= 0 {
			c.RateMBPerSec = DefaultRelayRateMB
		}
		if c.RateMBPerSec > MaxRelayRateMB {
			c.RateMBPerSec = MaxRelayRateMB
		}
	}

	if c.HourlyMB <= 0 {
		c.HourlyMB = DefaultRelayHourlyMB
	}
	if c.HourlyMB < MinRelayHourlyMB {
		c.HourlyMB = MinRelayHourlyMB
	}
	if c.HourlyMB > MaxRelayHourlyMB {
		c.HourlyMB = MaxRelayHourlyMB
	}

	if c.CircuitMB <= 0 {
		c.CircuitMB = DefaultRelayCircuitMB
	}
	if c.CircuitMB < MinRelayCircuitMB {
		c.CircuitMB = MinRelayCircuitMB
	}
	if c.CircuitMB > MaxRelayCircuitMB {
		c.CircuitMB = MaxRelayCircuitMB
	}
	return c
}

// ConnWatermarks 按最大连接数推导 ConnManager 低/高水位（40% / 65%）。
func (c RelayLimitsConfig) ConnWatermarks() (low, high int) {
	n := c.Normalize().MaxConns
	low = n * 40 / 100
	high = n * 65 / 100
	if low < 16 {
		low = 16
	}
	if high <= low {
		high = low + 8
	}
	if high >= n {
		high = n - 4
	}
	return low, high
}

// RelayGuardSnapshot 供监控与测试读取的防吸血状态快照。
type RelayGuardSnapshot struct {
	Limits          RelayLimitsConfig
	HourlyUsedBytes int64
	HourlyLimitByte int64
	HourlyExceeded  bool
}

type relayMinuteBucket struct {
	minute int64
	bytes  int64
}

type pendingCircuitTier struct {
	tier      RelayTier
	expiresAt time.Time
}

// RelayGuard 全机共享的中继防吸血守卫：
//   - 真实字节速率限流（令牌桶 MB/s，运行期可热更新）
//   - 滑动 1 小时全机中继总流量硬闸（MB/小时，运行期可热更新）
//   - 区分本群与全域协助的单流流量/时长封顶（全域硬锁 1 MiB / 30s）
type RelayGuard struct {
	mu      sync.Mutex
	cfg     RelayLimitsConfig
	limiter *rate.Limiter
	buckets [relayHourlyBuckets]relayMinuteBucket
	now     func() time.Time

	// 允许测试注入更短的全域单流上限（生产始终用常量 1 MiB / 30s）。
	assistMaxBytes    int64
	assistMaxDuration time.Duration

	// AllowConnect 与随后的 NewStream(dest, ProtoIDv2Stop) 之间的短时层级传递队列。
	pending map[peer.ID][]pendingCircuitTier
}

// NewRelayGuard 创建中继防吸血守卫。
func NewRelayGuard(cfg RelayLimitsConfig) *RelayGuard {
	norm := cfg.Normalize()
	g := &RelayGuard{
		cfg:               norm,
		now:               time.Now,
		assistMaxBytes:    relayGlobalAssistCircuitBytes,
		assistMaxDuration: relayGlobalAssistCircuitDuration,
		pending:           make(map[peer.ID][]pendingCircuitTier),
	}
	g.limiter = buildRelayLimiter(norm)
	return g
}

func buildRelayLimiter(cfg RelayLimitsConfig) *rate.Limiter {
	if cfg.DisableRelay || cfg.RateMBPerSec <= 0 {
		return nil
	}
	bytesPerSec := float64(cfg.RateMBPerSec) * 1024 * 1024
	burst := cfg.RateMBPerSec * 1024 * 1024 / 4
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	if burst > 256*1024 {
		burst = 256 * 1024
	}
	return rate.NewLimiter(rate.Limit(bytesPerSec), burst)
}

// UpdateLimits 运行期热更新中继速率、禁用开关、小时流量与单流上限。
// 注：MaxConns 绑定在底层 ResourceManager/ConnManager，需重启节点生效。
func (g *RelayGuard) UpdateLimits(cfg RelayLimitsConfig) {
	if g == nil {
		return
	}
	norm := cfg.Normalize()
	g.mu.Lock()
	norm.MaxConns = g.cfg.MaxConns // 保持启动期连接数不变，避免快照误导
	g.cfg = norm
	g.limiter = buildRelayLimiter(norm)
	g.mu.Unlock()
}

// CanAcceptRelay 报告当前是否允许新的中继预约或电路（检查禁用开关与小时总流量红线）。
func (g *RelayGuard) CanAcceptRelay(now time.Time) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cfg.DisableRelay {
		return false
	}
	return g.hourlyUsedLocked(now) < int64(g.cfg.HourlyMB)<<20
}

// Snapshot 返回当前配额和滑动 1 小时已用中继字节数。
func (g *RelayGuard) Snapshot() RelayGuardSnapshot {
	if g == nil {
		cfg := DefaultRelayLimitsConfig()
		return RelayGuardSnapshot{Limits: cfg, HourlyLimitByte: int64(cfg.HourlyMB) << 20}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	used := g.hourlyUsedLocked(g.now())
	limit := int64(g.cfg.HourlyMB) << 20
	return RelayGuardSnapshot{
		Limits:          g.cfg,
		HourlyUsedBytes: used,
		HourlyLimitByte: limit,
		HourlyExceeded:  g.cfg.DisableRelay || used >= limit,
	}
}

func (g *RelayGuard) hourlyUsedLocked(now time.Time) int64 {
	curMin := now.Unix() / 60
	var total int64
	for i := range g.buckets {
		b := &g.buckets[i]
		if curMin-b.minute >= 0 && curMin-b.minute < relayHourlyBuckets {
			total += b.bytes
		}
	}
	return total
}

// recordBytes 记录中继转发字节数，并返回是否已触发禁用或小时总流量超额。
func (g *RelayGuard) recordBytes(n int, now time.Time) bool {
	if g == nil || n <= 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cfg.DisableRelay {
		return true
	}
	curMin := now.Unix() / 60
	idx := int(((curMin % relayHourlyBuckets) + relayHourlyBuckets) % relayHourlyBuckets)
	b := &g.buckets[idx]
	if b.minute != curMin {
		b.minute = curMin
		b.bytes = 0
	}
	b.bytes += int64(n)
	return g.hourlyUsedLocked(now) > int64(g.cfg.HourlyMB)<<20
}

// waitBandwidth 按全机中继速率限流；若已禁用或 context/截止时间超时则返回错误。
func (g *RelayGuard) waitBandwidth(ctx context.Context, n int) error {
	if g == nil || n <= 0 {
		return nil
	}
	g.mu.Lock()
	disabled := g.cfg.DisableRelay
	lim := g.limiter
	g.mu.Unlock()
	if disabled {
		return errRelayDisabled
	}
	if lim == nil {
		return nil
	}
	burst := lim.Burst()
	for remain := n; remain > 0; {
		step := remain
		if step > burst {
			step = burst
		}
		if err := lim.WaitN(ctx, step); err != nil {
			return err
		}
		remain -= step
	}
	return nil
}

// noteConnectTier 在 AllowConnect 放行后登记目标端即将建立的中继流层级。
func (g *RelayGuard) noteConnectTier(dest peer.ID, tier RelayTier, now time.Time) {
	if g == nil || dest == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending == nil {
		g.pending = make(map[peer.ID][]pendingCircuitTier)
	}
	// 清理超时未消费的条目，防止 map 累积。
	for k, list := range g.pending {
		kept := list[:0]
		for _, item := range list {
			if now.Before(item.expiresAt) {
				kept = append(kept, item)
			}
		}
		if len(kept) == 0 {
			delete(g.pending, k)
		} else {
			g.pending[k] = kept
		}
	}
	// 同目标保留最近最多 16 条待建记录。
	list := g.pending[dest]
	if len(list) >= 16 {
		list = list[1:]
	}
	g.pending[dest] = append(list, pendingCircuitTier{
		tier:      tier,
		expiresAt: now.Add(30 * time.Second),
	})
}

// consumeConnectTier 取出目标端最早一条未过期层级；未找到时按最严格的全域小额兜底。
func (g *RelayGuard) consumeConnectTier(dest peer.ID, now time.Time) RelayTier {
	if g == nil {
		return RelayTierGroup
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	list := g.pending[dest]
	for len(list) > 0 {
		head := list[0]
		list = list[1:]
		if now.Before(head.expiresAt) {
			if len(list) == 0 {
				delete(g.pending, dest)
			} else {
				g.pending[dest] = list
			}
			return head.tier
		}
	}
	delete(g.pending, dest)
	return RelayTierGlobalAssist
}

func (g *RelayGuard) streamBudget(tier RelayTier) (maxBytes int64, maxDuration time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if tier == RelayTierGlobalAssist {
		return g.assistMaxBytes, g.assistMaxDuration
	}
	return int64(g.cfg.CircuitMB) << 20, relayCircuitDuration
}
