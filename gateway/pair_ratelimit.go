package gateway

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// /v1/pair/* 全局限速：每网关、每 IP、固定窗口。窗口与上限是包级常量，
// 测试可临时改；生产值写进报告。限速在任何落库之前生效。
const (
	pairRateLimitMaxDefault    = 60
	pairRateLimitWindowDefault = time.Minute
)

var (
	pairRateLimitMax    = pairRateLimitMaxDefault
	pairRateLimitWindow = pairRateLimitWindowDefault
	pairLimiters        sync.Map // *Gateway -> *pairRateLimiter
)

type pairRateLimiter struct {
	mu     sync.Mutex
	window time.Time
	counts map[string]int
}

func limiterFor(g *Gateway) *pairRateLimiter {
	if v, ok := pairLimiters.Load(g); ok {
		return v.(*pairRateLimiter)
	}
	lim := &pairRateLimiter{counts: make(map[string]int)}
	actual, _ := pairLimiters.LoadOrStore(g, lim)
	return actual.(*pairRateLimiter)
}

func (l *pairRateLimiter) allow(now time.Time, ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	win := now.Truncate(pairRateLimitWindow)
	if !win.Equal(l.window) {
		l.window = win
		l.counts = make(map[string]int)
	}
	if l.counts[ip] >= pairRateLimitMax {
		return false
	}
	l.counts[ip]++
	return true
}

func (g *Gateway) pairRateAllow(r *http.Request) bool {
	return limiterFor(g).allow(g.clock.Now(), pairClientIP(r))
}

func pairClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
