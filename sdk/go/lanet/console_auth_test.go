package lanet

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLoginRateLimiterWindowAndLock(t *testing.T) {
	var limiter loginRateLimiter
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	for i := 1; i < loginMaxFailures; i++ {
		if locked, _ := limiter.recordFailure("1.2.3.4", base.Add(time.Duration(i)*time.Second)); locked {
			t.Fatalf("第 %d 次失败不应触发锁定", i)
		}
		if ok, _ := limiter.allow("1.2.3.4", base.Add(time.Duration(i)*time.Second)); !ok {
			t.Fatalf("第 %d 次失败后仍应允许重试", i)
		}
	}

	locked, wait := limiter.recordFailure("1.2.3.4", base.Add(10*time.Second))
	if !locked || wait != loginLockDuration {
		t.Fatalf("第 %d 次失败应锁定 %v，实际 locked=%v wait=%v", loginMaxFailures, loginLockDuration, locked, wait)
	}
	if ok, rem := limiter.allow("1.2.3.4", base.Add(30*time.Second)); ok || rem <= 0 {
		t.Fatalf("锁定期内应拒绝请求，实际 ok=%v rem=%v", ok, rem)
	}
	// 其他来源 IP 不受影响。
	if ok, _ := limiter.allow("5.6.7.8", base.Add(30*time.Second)); !ok {
		t.Fatalf("其他 IP 不应被连带锁定")
	}
	// 锁定期满后自动解锁。
	if ok, _ := limiter.allow("1.2.3.4", base.Add(10*time.Second+loginLockDuration)); !ok {
		t.Fatalf("锁定期过后应恢复允许登录")
	}
}

func TestLoginRateLimiterEvictionBound(t *testing.T) {
	var limiter loginRateLimiter
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	for i := 0; i < loginLimiterMaxEntries+50; i++ {
		limiter.recordFailure(fmt.Sprintf("10.0.%d.%d", i/256, i%256), base.Add(time.Duration(i)*time.Millisecond))
	}
	if got := len(limiter.entries); got > loginLimiterMaxEntries {
		t.Fatalf("限流表条目超过上限：got=%d max=%d", got, loginLimiterMaxEntries)
	}
}

func TestAPILoginSubmitRateLimit(t *testing.T) {
	c := &Client{
		cfg:          Config{ConsolePassword: "correct-password"},
		sessionToken: "valid-token",
	}

	submit := func(remoteAddr, password string) *httptest.ResponseRecorder {
		form := url.Values{"password": {password}}.Encode()
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = remoteAddr
		// 伪造转发头不应绕过基于 RemoteAddr 的限流。
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", len(password)+1))
		rec := httptest.NewRecorder()
		c.apiLoginSubmit(rec, req)
		return rec
	}

	for i := 1; i < loginMaxFailures; i++ {
		rec := submit("198.51.100.10:54321", fmt.Sprintf("wrong-%d", i))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误期望 401，实际 %d", i, rec.Code)
		}
	}

	// 第 5 次错误触发锁定，返回 429 与 Retry-After。
	rec := submit("198.51.100.10:54322", "wrong-final")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("达到阈值期望 429，实际 %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("429 响应缺少 Retry-After 头")
	}

	// 锁定期内即使填对密码也必须拒绝，防止暴力撞库后绕过锁定期。
	rec = submit("198.51.100.10:54323", "correct-password")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("锁定期内应持续返回 429，实际 %d", rec.Code)
	}

	// 另一来源 IP 正常登录成功，并清空自身计数。
	rec = submit("198.51.100.20:12345", "wrong-once")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("另一 IP 首次错密期望 401，实际 %d", rec.Code)
	}
	rec = submit("198.51.100.20:12346", "correct-password")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("另一 IP 正确密码期望 303，实际 %d", rec.Code)
	}
}
