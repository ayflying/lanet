package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/ayflying/pvn/sdk/go/lanet"
)

func TestResolveRelayLimitsPriorityAndDisable(t *testing.T) {
	nc := defaultNodeConfig()
	nc.MaxConns = intPtr(128)
	nc.RelayRateMB = intPtr(5)
	nc.RelayHourlyMB = intPtr(2048)
	nc.RelayCircuitMB = intPtr(16)

	// 命令行/环境变量未传：采用配置文件值。
	got := resolveRelayLimits(nc, "@@unset@@", "@@unset@@", "@@unset@@", "@@unset@@")
	if got.MaxConns != 128 || got.RateMBPerSec != 5 || got.DisableRelay || got.HourlyMB != 2048 || got.CircuitMB != 16 {
		t.Fatalf("未对齐配置文件值: %+v", got)
	}

	// 命令行/环境变量传 0：显式禁用中继转发，覆盖配置文件。
	got = resolveRelayLimits(nc, "64", "0", "512", "8")
	if got.MaxConns != 64 || !got.DisableRelay || got.RateMBPerSec != 0 || got.HourlyMB != 512 || got.CircuitMB != 8 {
		t.Fatalf("命令行/环境变量覆盖异常: %+v", got)
	}
}

func TestNodeConfigPutRelayLimitsValidationAndPreserve(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lanet.json")
	base := defaultNodeConfig()
	base.Name = "relay-guard"
	if err := base.save(path); err != nil {
		t.Fatal(err)
	}

	routes := nodeConfigRoutes(path, nodeRuntime{RelayLimits: p2pkit.DefaultRelayLimitsConfig()}, func() *lanet.Client { return nil })
	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		routes["PUT /api/node-config"](rec, httptest.NewRequest(http.MethodPut, "/api/node-config", strings.NewReader(body)))
		return rec
	}

	// ① 越界数值必须拒绝。
	if rec := put(`{"name":"relay-guard","console":"127.0.0.1:8900","max_conns":5}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("max_conns 过小期望 400，实际 %d", rec.Code)
	}
	if rec := put(`{"name":"relay-guard","console":"127.0.0.1:8900","relay_hourly_mb":10}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("relay_hourly_mb 过小期望 400，实际 %d", rec.Code)
	}

	// ② 合法保存（含 relay_rate_mb=0 显式禁止中继）。
	if rec := put(`{"name":"relay-guard","console":"127.0.0.1:8900","max_conns":192,"relay_rate_mb":0,"relay_hourly_mb":512,"relay_circuit_mb":16}`); rec.Code != http.StatusOK {
		t.Fatalf("合法保存失败 code=%d body=%s", rec.Code, rec.Body.String())
	}

	// ③ 下一次保存未携带这 4 个字段，原值必须完整保留（不能被重置）。
	if rec := put(`{"name":"relay-guard","console":"127.0.0.1:8900"}`); rec.Code != http.StatusOK {
		t.Fatalf("局部保存失败 code=%d body=%s", rec.Code, rec.Body.String())
	}

	// ④ GET 读回校验。
	getRec := httptest.NewRecorder()
	routes["GET /api/node-config"](getRec, httptest.NewRequest(http.MethodGet, "/api/node-config", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET 失败 code=%d", getRec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(getRec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["max_conns"] != float64(192) || payload["relay_rate_mb"] != float64(0) ||
		payload["relay_hourly_mb"] != float64(512) || payload["relay_circuit_mb"] != float64(16) {
		t.Fatalf("GET 回传防吸血配额不符: %+v", payload)
	}
}
