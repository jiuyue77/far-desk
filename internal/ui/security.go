//go:build windows

package ui

import (
	"sync"
	"time"
)

const (
	// authMaxFailures 同一来源 IP 在窗口内允许的认证失败次数
	authMaxFailures = 5
	// authWindow 失败计数窗口
	authWindow = 5 * time.Minute
	// authLock 达到上限后的锁定时长
	authLock = 5 * time.Minute
)

type authState struct {
	failures int
	first    time.Time
	locked   time.Time
}

// authLimiter 按来源 IP 限制会话密码暴力破解：5 次失败锁定 5 分钟。
type authLimiter struct {
	mu   sync.Mutex
	last map[string]*authState
}

// blocked 判断来源 IP 当前是否处于锁定状态。
func (l *authLimiter) blocked(ip string) bool {
	if ip == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.last[ip]
	if st == nil {
		return false
	}
	now := time.Now()
	if !st.locked.IsZero() && now.Before(st.locked) {
		return true
	}
	if !st.locked.IsZero() || now.Sub(st.first) > authWindow {
		delete(l.last, ip)
	}
	return false
}

// fail 记录一次认证失败；达到上限后锁定来源 IP。
func (l *authLimiter) fail(ip string) {
	if ip == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = make(map[string]*authState)
	}
	now := time.Now()
	st := l.last[ip]
	if st == nil || (!st.locked.IsZero() && now.After(st.locked)) || now.Sub(st.first) > authWindow {
		st = &authState{first: now}
		l.last[ip] = st
	}
	st.failures++
	if st.failures >= authMaxFailures {
		st.locked = now.Add(authLock)
	}
	// 顺带清理过期条目，避免长期运行后无限增长。
	for key, item := range l.last {
		if now.Sub(item.first) > authWindow*2 && (item.locked.IsZero() || now.After(item.locked)) {
			delete(l.last, key)
		}
	}
}

// reset 认证成功后清除该来源的失败记录。
func (l *authLimiter) reset(ip string) {
	if ip == "" {
		return
	}
	l.mu.Lock()
	delete(l.last, ip)
	l.mu.Unlock()
}
