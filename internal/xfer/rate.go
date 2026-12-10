package xfer

import (
	"sync"
	"time"
)

// Limiter 会话级令牌桶：同一会话的所有传输共享一个速率上限（KB/s，0 表示不限）。
// 多路并发传输合计速率不超过设置值。
type Limiter struct {
	mu     sync.Mutex
	rate   int
	tokens float64
	last   time.Time
}

// NewLimiter 创建限速器，kbps <= 0 表示不限速。
func NewLimiter(kbps int) *Limiter {
	return &Limiter{rate: normalizeRate(kbps)}
}

func normalizeRate(kbps int) int {
	if kbps < 0 {
		return 0
	}
	return kbps
}

// SetRate 调整速率（KB/s），立即生效；0 表示不限。
func (l *Limiter) SetRate(kbps int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.rate = normalizeRate(kbps)
	l.mu.Unlock()
}

// Rate 返回当前速率（KB/s）。
func (l *Limiter) Rate() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

// Wait 按令牌桶等待 n 字节的发送配额；cancel 关闭时立即返回。
func (l *Limiter) Wait(n int, cancel <-chan struct{}) {
	if l == nil || n <= 0 {
		return
	}
	l.mu.Lock()
	rate := l.rate
	if rate <= 0 {
		l.mu.Unlock()
		return
	}
	perSec := float64(rate) * 1024
	now := time.Now()
	if l.last.IsZero() {
		l.last = now
	}
	l.tokens += now.Sub(l.last).Seconds() * perSec
	if l.tokens > perSec {
		l.tokens = perSec
	}
	l.last = now
	l.tokens -= float64(n)
	wait := time.Duration(0)
	if l.tokens < 0 {
		wait = time.Duration(-l.tokens / perSec * float64(time.Second))
		l.tokens = 0
	}
	l.mu.Unlock()
	for wait > 0 {
		step := wait
		if step > 100*time.Millisecond {
			step = 100 * time.Millisecond
		}
		select {
		case <-cancel:
			return
		case <-time.After(step):
		}
		wait -= step
	}
}
