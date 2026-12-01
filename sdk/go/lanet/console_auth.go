package lanet

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// loginMaxFailures 同一来源 IP 在统计窗口内允许的最大连续密码错误次数。
	loginMaxFailures = 5
	// loginFailureWindow 失败计数统计窗口；超过该时长未再出错则重新计数。
	loginFailureWindow = 10 * time.Minute
	// loginLockDuration 触发防爆破阈值后的锁定时长。
	loginLockDuration = 60 * time.Second
	// loginLimiterMaxEntries 内存状态表上限，防止公网大量随机 IP 请求导致内存无界增长。
	loginLimiterMaxEntries = 1024
)

type loginAttemptState struct {
	failures    int
	firstFailed time.Time
	lastSeen    time.Time
	lockedUntil time.Time
}

// loginRateLimiter 控制台登录防爆破限流器（零值可用，并发安全）。
//
// 设计边界：
//   - 按 TCP 对端 IP（r.RemoteAddr）计数，刻意不信任 X-Forwarded-For 等客户端可伪造请求头，
//     避免公网暴露控制台时攻击者通过轮换请求头绕过限流。
//   - 仅驻留内存且严格限制最大条目数，不落盘，重启节点后自动清空。
type loginRateLimiter struct {
	mu      sync.Mutex
	entries map[string]*loginAttemptState
}

// allow 检查指定来源 IP 当前是否允许尝试登录；被锁定时返回剩余等待时长。
func (l *loginRateLimiter) allow(ip string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	st, ok := l.entries[ip]
	if !ok {
		return true, 0
	}
	if !st.lockedUntil.IsZero() {
		if now.Before(st.lockedUntil) {
			return false, st.lockedUntil.Sub(now)
		}
		// 锁定期已过，清理旧记录恢复正常尝试。
		delete(l.entries, ip)
		return true, 0
	}
	if now.Sub(st.firstFailed) > loginFailureWindow {
		delete(l.entries, ip)
	}
	return true, 0
}

// recordFailure 记录一次登录密码错误；达到阈值时进入锁定期并返回剩余锁定时长。
func (l *loginRateLimiter) recordFailure(ip string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.entries == nil {
		l.entries = make(map[string]*loginAttemptState)
	}
	st, ok := l.entries[ip]
	if !ok {
		l.evictIfFullLocked(now)
		st = &loginAttemptState{firstFailed: now}
		l.entries[ip] = st
	} else if !st.lockedUntil.IsZero() && now.Before(st.lockedUntil) {
		st.lastSeen = now
		return true, st.lockedUntil.Sub(now)
	} else if (!st.lockedUntil.IsZero() && !now.Before(st.lockedUntil)) || now.Sub(st.firstFailed) > loginFailureWindow {
		// 锁定期刚过或超出旧窗口：重新开启计数窗口。
		st.failures = 0
		st.firstFailed = now
		st.lockedUntil = time.Time{}
	}

	st.failures++
	st.lastSeen = now
	if st.failures >= loginMaxFailures {
		st.lockedUntil = now.Add(loginLockDuration)
		return true, loginLockDuration
	}
	return false, 0
}

// reset 在密码校验通过后清空该 IP 的失败计数。
func (l *loginRateLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, ip)
}

// evictIfFullLocked 达到容量上限时先清理过期记录，仍满则淘汰最久未活跃的一条。
func (l *loginRateLimiter) evictIfFullLocked(now time.Time) {
	if len(l.entries) < loginLimiterMaxEntries {
		return
	}
	for k, st := range l.entries {
		expiredLock := !st.lockedUntil.IsZero() && !now.Before(st.lockedUntil)
		expiredWindow := st.lockedUntil.IsZero() && now.Sub(st.firstFailed) > loginFailureWindow
		if expiredLock || expiredWindow {
			delete(l.entries, k)
		}
	}
	if len(l.entries) < loginLimiterMaxEntries {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	for k, st := range l.entries {
		if oldestKey == "" || st.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = st.lastSeen
		}
	}
	if oldestKey != "" {
		delete(l.entries, oldestKey)
	}
}

// consoleClientIP 提取 HTTP 请求的真实来源 IP（不含端口）。
func consoleClientIP(r *http.Request) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	if addr == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
		return host
	}
	return addr
}
