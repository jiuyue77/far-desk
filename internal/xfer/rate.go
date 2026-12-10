package xfer

import (
	"sync"
	"time"
)

// Limiter 会话级限速器：同一会话的所有传输共享一个速率上限（KB/s，0 表示不限）。
// 采用「按字节预约时间片」的方式串行排队，多路并发时合计速率不超过设置值，
// 不会出现多个调用方各自并行等待、合计速率翻倍的问题。
type Limiter struct {
	mu   sync.Mutex
	rate int
	next time.Time // 下一个可用的发送时间点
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
	l.next = time.Time{}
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

// Wait 预约 n 字节的发送时间片；cancel 关闭时立即返回。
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
	start := l.next
	if start.Before(now) {
		start = now
	}
	dur := time.Duration(float64(n) / perSec * float64(time.Second))
	l.next = start.Add(dur)
	// 等满自己这批字节的发送时间，短传输也不会靠首块突发突破合计上限。
	wait := start.Sub(now) + dur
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
