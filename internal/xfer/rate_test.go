package xfer

import (
	"testing"
	"time"
)

// TestLimiterRate 设置与归一化：负数按不限速处理。
func TestLimiterRate(t *testing.T) {
	l := NewLimiter(128)
	if got := l.Rate(); got != 128 {
		t.Fatalf("Rate() = %d，期望 128", got)
	}
	l.SetRate(-1)
	if got := l.Rate(); got != 0 {
		t.Fatalf("负速率应归一化为 0，实际 %d", got)
	}
}

// TestLimiterCancel 取消后等待立即返回，不阻塞传输退出。
func TestLimiterCancel(t *testing.T) {
	l := NewLimiter(1) // 1KB/s，64KB 配额理论上要等很久
	cancel := make(chan struct{})
	close(cancel)
	start := time.Now()
	l.Wait(64<<10, cancel)
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("取消后仍等待了 %v", d)
	}
}

// TestLimiterUnlimited 0 表示不限速，直接返回。
func TestLimiterUnlimited(t *testing.T) {
	l := NewLimiter(0)
	start := time.Now()
	l.Wait(64<<20, make(chan struct{}))
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("不限速时不应等待，实际 %v", d)
	}
}
