//go:build windows

package capture

import (
	"log"
	"time"
)

// dxgiRetryInterval 锁屏/失效后重新尝试 DXGI 的最小间隔，避免每次采集都重建 COM。
const dxgiRetryInterval = 30 * time.Second

// Manager 采集源管理器：优先 DXGI（Windows 8+），不可用或处于锁屏/安全桌面时
// 自动回退 GDI，保证「锁屏、RDP 断开」等场景仍能取到画面。
type Manager struct {
	dxgi *dxgiCapturer
	gdi  *Capturer

	locked  bool
	lastTry time.Time
}

// NewBest 创建采集源：优先 DXGI，失败（Win7 / 远程会话 / 驱动不支持）回退 GDI。
func NewBest() (*Manager, error) {
	m := &Manager{}
	if c, err := newDXGI(); err == nil {
		m.dxgi = c
		log.Printf("采集源: DXGI Desktop Duplication")
	} else {
		log.Printf("DXGI 不可用，使用 GDI 采集: %v", err)
	}
	m.lastTry = time.Now()
	if m.dxgi == nil {
		if err := m.ensureGDI(); err != nil {
			return nil, err
		}
		log.Printf("采集源: GDI BitBlt")
	}
	return m, nil
}

// Mode 返回当前实际使用的采集方式（"dxgi" 或 "gdi"）。
func (m *Manager) Mode() string {
	if m.dxgi != nil {
		return "dxgi"
	}
	return "gdi"
}

// SetLocked 通知采集器当前是否处于锁屏 / 安全桌面。
// 锁屏时 DXGI 拿不到桌面图（Access Lost），必须切 GDI 采集 Winlogon 桌面；
// 解锁后按最小间隔尝试恢复 DXGI。
func (m *Manager) SetLocked(locked bool) {
	if locked == m.locked {
		return
	}
	m.locked = locked
	if locked {
		if m.dxgi != nil {
			_ = m.dxgi.Close()
			m.dxgi = nil
			log.Printf("检测到锁屏/安全桌面，采集源切换为 GDI")
		}
		return
	}
	if m.dxgi == nil && time.Since(m.lastTry) >= dxgiRetryInterval {
		m.lastTry = time.Now()
		if c, err := newDXGI(); err == nil {
			m.dxgi = c
			log.Printf("已解除锁屏，采集源恢复为 DXGI")
		}
	}
}

// Capture 取一帧；桌面无变化时返回 (nil, nil)。
func (m *Manager) Capture() (*Frame, error) {
	if m.dxgi != nil {
		f, err := m.dxgi.Capture()
		if err == nil {
			return f, nil
		}
		log.Printf("DXGI 采集中断，回退 GDI: %v", err)
		_ = m.dxgi.Close()
		m.dxgi = nil
		m.lastTry = time.Now()
	}
	if err := m.ensureGDI(); err != nil {
		return nil, err
	}
	return m.gdi.Capture()
}

func (m *Manager) ensureGDI() error {
	if m.gdi != nil {
		return nil
	}
	c, err := New()
	if err != nil {
		return err
	}
	m.gdi = c
	return nil
}

// Close 释放两种采集源的资源。
func (m *Manager) Close() error {
	if m.dxgi != nil {
		_ = m.dxgi.Close()
		m.dxgi = nil
	}
	if m.gdi != nil {
		_ = m.gdi.Close()
		m.gdi = nil
	}
	return nil
}
