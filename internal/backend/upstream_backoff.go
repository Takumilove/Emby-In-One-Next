package backend

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	authBackoffBaseDelay = 60 * time.Second
	authBackoffMaxDelay  = 30 * time.Minute
	retryAfterMinDelay   = 5 * time.Second
	retryAfterMaxDelay   = 60 * time.Minute
)

// recordAuthBackoff 在上游返回 401/403/429 时记录退避窗口，防止健康检查和并发请求反复撞锁账号。
func (c *UpstreamClient) recordAuthBackoff(statusCode int, retryAfterHeader string) {
	if c == nil {
		return
	}
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()

	c.BackoffFailures++
	delay := exponentialAuthBackoff(c.BackoffFailures)
	reason := "auth"

	if statusCode == http.StatusTooManyRequests {
		reason = "rate_limit"
		if parsed, ok := parseRetryAfter(retryAfterHeader, now); ok {
			delay = parsed
		}
	}

	c.BackoffReason = reason
	c.BackoffUntil = now.Add(delay)
}

// clearAuthBackoff 清空上游的登录退避状态。
func (c *UpstreamClient) clearAuthBackoff() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.BackoffFailures = 0
	c.BackoffUntil = time.Time{}
	c.BackoffReason = ""
}

// isInAuthBackoff 判断当前是否仍处于登录/限流退避窗口内。
func (c *UpstreamClient) isInAuthBackoff(now time.Time) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.BackoffUntil.IsZero() && now.Before(c.BackoffUntil)
}

// backoffState 返回当前生效的退避截止时间与原因；已过期则返回零值。
func (c *UpstreamClient) backoffState(now time.Time) (time.Time, string) {
	if c == nil {
		return time.Time{}, ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.BackoffUntil.IsZero() || !now.Before(c.BackoffUntil) {
		return time.Time{}, ""
	}
	return c.BackoffUntil, c.BackoffReason
}

// recordRequestLatency 记录最近一次常规 API 请求响应耗时（毫秒）。
func (c *UpstreamClient) recordRequestLatency(d time.Duration) {
	if c == nil {
		return
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	c.mu.Lock()
	c.LastLatencyMs = ms
	c.LastCheckedAt = time.Now()
	c.mu.Unlock()
}

func exponentialAuthBackoff(failures int) time.Duration {
	if failures <= 1 {
		return authBackoffBaseDelay
	}
	delay := authBackoffBaseDelay
	for i := 1; i < failures; i++ {
		if delay >= authBackoffMaxDelay {
			return authBackoffMaxDelay
		}
		delay *= 2
	}
	if delay > authBackoffMaxDelay {
		return authBackoffMaxDelay
	}
	return delay
}

// parseRetryAfter 解析 HTTP Retry-After（秒数或 HTTP-date），并将结果限制在安全区间内。
func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		d := time.Duration(secs) * time.Second
		return clampRetryAfter(d), true
	}
	if target, err := http.ParseTime(trimmed); err == nil {
		return clampRetryAfter(target.Sub(now)), true
	}
	return 0, false
}

func clampRetryAfter(d time.Duration) time.Duration {
	if d < retryAfterMinDelay {
		return retryAfterMinDelay
	}
	if d > retryAfterMaxDelay {
		return retryAfterMaxDelay
	}
	return d
}
