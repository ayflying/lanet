package lanet

import (
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ayflying/pvn/pkg/netmapclient"
)

// 回归：/api/member-info 曾在循环里反复调用 NetMap()，而 NetMap() 每次都从
// 发现层重建切片（顺序随机），导致「查 A 返回 B」甚至误报 404。修复后查找
// 必须基于调用方传入的同一份快照，任意顺序、任意次数结果都一致。
func TestFindNetMapMemberSameSnapshotAlwaysConsistent(t *testing.T) {
	members := []netmapclient.Member{
		{PeerID: "peer-a", Name: "node-a", VirtualIP: "10.7.1.1"},
		{PeerID: "peer-b", Name: "node-b", VirtualIP: "10.7.1.2"},
		{PeerID: "peer-c", Name: "node-c", VirtualIP: "10.7.1.3"},
		{PeerID: "peer-d", Name: "node-d", VirtualIP: "10.7.1.4"},
	}
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 200; round++ {
		shuffled := append([]netmapclient.Member(nil), members...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		for _, want := range members {
			got := findNetMapMember(shuffled, want.PeerID)
			if got == nil {
				t.Fatalf("第 %d 轮查 %s 未找到", round, want.PeerID)
			}
			if got.PeerID != want.PeerID || got.Name != want.Name || got.VirtualIP != want.VirtualIP {
				t.Fatalf("第 %d 轮查 %s 却返回 %+v", round, want.PeerID, got)
			}
		}
	}
	if got := findNetMapMember(members, "peer-not-exist"); got != nil {
		t.Fatalf("不存在的成员应返回 nil，实际 %+v", got)
	}
}

// 回归：/api/local-info 须同时返回 os_hostname（与 /api/member-info 对齐）和 hostname，
// 避免控制台「本机信息」弹窗主机名恒显示「—」。
func TestAPILocalInfoIncludesOSHostname(t *testing.T) {
	c := &Client{
		cfg:    Config{Name: "local-node", OS: "linux", Version: "0.6.9"},
		myIP:   "10.7.1.10",
		peerID: "peer-local",
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/local-info", nil)
	c.apiLocalInfo(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body struct {
		Hostname   string `json:"hostname"`
		OSHostname string `json:"os_hostname"`
		IPs        []struct {
			Iface string `json:"iface"`
			IP    string `json:"ip"`
		} `json:"ips"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Hostname == "" || body.OSHostname != body.Hostname {
		t.Fatalf("os_hostname 应与 hostname 一致且非空: hostname=%q os_hostname=%q", body.Hostname, body.OSHostname)
	}
	for _, item := range body.IPs {
		if len(item.IP) >= 5 && item.IP[:5] == "10.7." {
			t.Fatalf("/api/local-info 不应暴露 Lanet 虚拟网段: %+v", item)
		}
	}
}
