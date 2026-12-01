package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ayflying/pvn/pkg/p2pkit"
)

func intPtr(v int) *int { return &v }

// parseOptionalInt 解析命令行或环境变量中的三态整型：
//   - "@@unset@@" 或空串：未传入（ok=false），回落到配置文件或默认值；
//   - 合法整数：显式覆盖（ok=true，支持 0 表示禁止帮别人中继）。
func parseOptionalInt(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "@@unset@@" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

// relayLimitsFromNodeConfig 将配置文件中的防吸血配额转换为 p2pkit.RelayLimitsConfig。
func relayLimitsFromNodeConfig(nc *nodeConfig) p2pkit.RelayLimitsConfig {
	cfg := p2pkit.DefaultRelayLimitsConfig()
	if nc == nil {
		return cfg
	}
	if nc.MaxConns != nil {
		cfg.MaxConns = *nc.MaxConns
	}
	if nc.RelayRateMB != nil {
		if *nc.RelayRateMB <= 0 {
			cfg.DisableRelay = true
			cfg.RateMBPerSec = 0
		} else {
			cfg.DisableRelay = false
			cfg.RateMBPerSec = *nc.RelayRateMB
		}
	}
	if nc.RelayHourlyMB != nil {
		cfg.HourlyMB = *nc.RelayHourlyMB
	}
	if nc.RelayCircuitMB != nil {
		cfg.CircuitMB = *nc.RelayCircuitMB
	}
	return cfg.Normalize()
}

// resolveRelayLimits 按「命令行/环境变量 > 配置文件 > 默认值」合并最终生效配额。
func resolveRelayLimits(nc *nodeConfig, rawMaxConns, rawRateMB, rawHourlyMB, rawCircuitMB string) p2pkit.RelayLimitsConfig {
	cfg := relayLimitsFromNodeConfig(nc)
	if v, ok := parseOptionalInt(rawMaxConns); ok {
		cfg.MaxConns = v
	}
	if v, ok := parseOptionalInt(rawRateMB); ok {
		if v <= 0 {
			cfg.DisableRelay = true
			cfg.RateMBPerSec = 0
		} else {
			cfg.DisableRelay = false
			cfg.RateMBPerSec = v
		}
	}
	if v, ok := parseOptionalInt(rawHourlyMB); ok {
		cfg.HourlyMB = v
	}
	if v, ok := parseOptionalInt(rawCircuitMB); ok {
		cfg.CircuitMB = v
	}
	return cfg.Normalize()
}

// validateRelayLimitFields 校验控制台提交的防吸血配额范围，非法值直接拒绝并返回中文提示。
func validateRelayLimitFields(req *nodeConfig) error {
	if req.MaxConns != nil {
		if *req.MaxConns < p2pkit.MinMaxConns || *req.MaxConns > p2pkit.MaxMaxConns {
			return fmt.Errorf("最大总连接数必须在 %d~%d 之间", p2pkit.MinMaxConns, p2pkit.MaxMaxConns)
		}
	}
	if req.RelayRateMB != nil {
		if *req.RelayRateMB < 0 || *req.RelayRateMB > p2pkit.MaxRelayRateMB {
			return fmt.Errorf("中继总带宽上限必须在 0~%d MB/s 之间（0 表示禁止帮他人中继）", p2pkit.MaxRelayRateMB)
		}
	}
	if req.RelayHourlyMB != nil {
		if *req.RelayHourlyMB < p2pkit.MinRelayHourlyMB || *req.RelayHourlyMB > p2pkit.MaxRelayHourlyMB {
			return fmt.Errorf("每小时中继总流量上限必须在 %d~%d MB 之间", p2pkit.MinRelayHourlyMB, p2pkit.MaxRelayHourlyMB)
		}
	}
	if req.RelayCircuitMB != nil {
		if *req.RelayCircuitMB < p2pkit.MinRelayCircuitMB || *req.RelayCircuitMB > p2pkit.MaxRelayCircuitMB {
			return fmt.Errorf("单条中继连接流量上限必须在 %d~%d MB 之间", p2pkit.MinRelayCircuitMB, p2pkit.MaxRelayCircuitMB)
		}
	}
	return nil
}

// preserveRelayLimitFields 在 PUT /api/node-config 整份保存时保留未传入的旧字段。
func preserveRelayLimitFields(req, prev *nodeConfig) {
	if req.MaxConns == nil {
		req.MaxConns = prev.MaxConns
	}
	if req.RelayRateMB == nil {
		req.RelayRateMB = prev.RelayRateMB
	}
	if req.RelayHourlyMB == nil {
		req.RelayHourlyMB = prev.RelayHourlyMB
	}
	if req.RelayCircuitMB == nil {
		req.RelayCircuitMB = prev.RelayCircuitMB
	}
}

// relayLimitFieldsOrDefault 返回适合 GET /api/node-config 展示的 4 个配置数值。
func relayLimitFieldsOrDefault(nc *nodeConfig) (maxConns, rateMB, hourlyMB, circuitMB int) {
	cfg := relayLimitsFromNodeConfig(nc)
	return cfg.MaxConns, cfg.RateMBPerSec, cfg.HourlyMB, cfg.CircuitMB
}
