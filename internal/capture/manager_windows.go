//go:build windows

package capture

import (
	"bytes"
	"fmt"
	"log"
	"time"
)

const (
	// dxgiRetryInterval 锁屏/失效后重新尝试 DXGI 的最小间隔，避免每次采集都重建 COM。
	dxgiRetryInterval      = 30 * time.Second
	dxgiStallAfter         = time.Second
	dxgiStallProbeInterval = time.Second
)

// Manager 采集源管理器：优先 DXGI（Windows 8+），不可用或处于锁屏/安全桌面时
// 自动回退 GDI，保证「锁屏、RDP 断开」等场景仍能取到画面。
type Manager struct {
	dxgi   *dxgiCapturer
	gdi    *Capturer
	target Display

	locked    bool
	lastFrame time.Time // DXGI 最近一次成功出帧的时间
	lastProbe time.Time // 最近一次用 GDI 核验 DXGI 静默的时间
	retryAt   time.Time // 允许再次尝试创建 DXGI 的时间
}

// NewBest 创建采集源：优先 DXGI，失败（Win7 / 远程会话 / 驱动不支持）回退 GDI。
// target 为要采集的显示器。
func NewBest(target Display) (*Manager, error) {
	m := &Manager{target: target}
	m.openDXGI()
	if m.dxgi == nil {
		if err := m.ensureGDI(); err != nil {
			return nil, err
		}
		log.Printf("采集源: GDI BitBlt")
	}
	return m, nil
}

// openDXGI 尝试使用 DXGI 采集当前目标显示器，失败时记录重试时间。
func (m *Manager) openDXGI() {
	c, err := newDXGI(m.target)
	if err != nil {
		log.Printf("DXGI 不可用，使用 GDI 采集: %v", err)
		m.retryAt = time.Now().Add(dxgiRetryInterval)
		return
	}
	m.dxgi = c
	m.lastFrame = time.Now()
	m.lastProbe = time.Time{}
	log.Printf("采集源: DXGI Desktop Duplication")
}

// Display 返回当前采集的显示器。
func (m *Manager) Display() Display { return m.target }

// SetDisplay 切换采集显示器：重建采集器并清空脏块依据。
// 切换失败时保持原采集源不变，返回错误由调用方决定是否回退主显示器。
func (m *Manager) SetDisplay(target Display) error {
	if target.Width <= 0 || target.Height <= 0 {
		return fmt.Errorf("显示器尺寸非法: %dx%d", target.Width, target.Height)
	}
	if SameRect(target, m.target) && (m.dxgi != nil || m.gdi != nil) {
		return nil
	}
	old := m.target
	m.target = target
	if m.dxgi != nil {
		_ = m.dxgi.Close()
		m.dxgi = nil
	}
	if m.gdi != nil {
		_ = m.gdi.Close()
		m.gdi = nil
	}
	m.retryAt = time.Time{}
	m.openDXGI()
	if m.dxgi == nil {
		if err := m.ensureGDI(); err != nil {
			m.target = old
			m.openDXGI()
			_ = m.ensureGDI()
			return err
		}
	}
	return nil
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
// 解锁后由 Capture 按 retryAt 自动恢复 DXGI。
func (m *Manager) SetLocked(locked bool) {
	if locked == m.locked {
		return
	}
	m.locked = locked
	if !locked {
		return
	}
	if m.dxgi != nil {
		_ = m.dxgi.Close()
		m.dxgi = nil
		log.Printf("检测到锁屏/安全桌面，采集源切换为 GDI")
	}
	m.retryAt = time.Now().Add(dxgiRetryInterval)
}

// Capture 取一帧；桌面无变化时返回 (nil, nil)。
func (m *Manager) Capture() (*Frame, error) {
	if m.dxgi != nil {
		f, err := m.dxgi.Capture()
		switch {
		case err == nil && f != nil:
			m.lastFrame = time.Now()
			return f, nil
		case err == nil:
			if !m.locked && time.Since(m.lastFrame) >= dxgiStallAfter &&
				time.Since(m.lastProbe) >= dxgiStallProbeInterval {
				m.lastProbe = time.Now()
				if err := m.ensureGDI(); err != nil {
					return nil, err
				}
				gdiFrame, err := m.gdi.Capture()
				if err != nil {
					return nil, err
				}
				if !sameFramePixels(&m.dxgi.frame, gdiFrame) {
					log.Printf("DXGI 长时间无帧但 GDI 检测到画面变化，切换到 GDI")
					m.dropDXGI(dxgiRetryInterval)
					return gdiFrame, nil
				}
			}
			return nil, nil
		default:
			log.Printf("DXGI 采集中断，回退 GDI: %v", err)
			m.dropDXGI(dxgiRetryInterval)
		}
	} else if !m.locked && !m.retryAt.IsZero() && time.Now().After(m.retryAt) {
		// 回退期间定期重试 DXGI：它能直接拿到合成后的桌面，旋转屏不需要软件旋转。
		m.retryAt = time.Time{}
		if c, err := newDXGI(m.target); err == nil {
			m.dxgi = c
			m.lastFrame = time.Now()
			log.Printf("采集源恢复为 DXGI Desktop Duplication")
		} else {
			m.retryAt = time.Now().Add(dxgiRetryInterval)
		}
	}
	if err := m.ensureGDI(); err != nil {
		return nil, err
	}
	return m.gdi.Capture()
}

// CaptureFull 强制取一帧完整画面。用于分辨率/画质切换后立即刷新，
// 即使桌面静止也能通过 GDI 出帧；下一次 Capture 会继续走 DXGI。
func (m *Manager) CaptureFull() (*Frame, error) {
	if err := m.ensureGDI(); err != nil {
		return nil, err
	}
	return m.gdi.Capture()
}

// dropDXGI 关闭并释放 DXGI，after 之后再尝试重建。
func (m *Manager) dropDXGI(after time.Duration) {
	if m.dxgi != nil {
		_ = m.dxgi.Close()
		m.dxgi = nil
	}
	m.lastProbe = time.Time{}
	m.retryAt = time.Now().Add(after)
}

func sameFramePixels(a, b *Frame) bool {
	if a == nil || b == nil || a.Width != b.Width || a.Height != b.Height ||
		a.Width <= 0 || a.Height <= 0 || a.Stride < a.Width*4 || b.Stride < b.Width*4 ||
		len(a.Pix) < a.Stride*a.Height || len(b.Pix) < b.Stride*b.Height {
		return false
	}
	rowBytes := a.Width * 4
	for y := 0; y < a.Height; y++ {
		aStart, bStart := y*a.Stride, y*b.Stride
		if !bytes.Equal(a.Pix[aStart:aStart+rowBytes], b.Pix[bStart:bStart+rowBytes]) {
			return false
		}
	}
	return true
}

func (m *Manager) ensureGDI() error {
	if m.gdi != nil {
		return nil
	}
	c, err := New(m.target)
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
