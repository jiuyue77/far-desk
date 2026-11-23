//go:build windows

package ui

import (
	"image"
	"sync"
	"time"

	"github.com/lxn/walk"
	"golang.org/x/sys/windows"

	"fardesk/internal/view"
)

const wsTabStop = 0x00010000

// remoteView 远程画面自绘控件：绘制视频帧、本地光标，并把键鼠事件转发给受控端。
type remoteView struct {
	*walk.CustomWidget
	app *App

	mu          sync.Mutex
	img         *image.RGBA
	geom        view.Geom
	cx, cy      int
	visible     bool
	placeholder string

	lastMove time.Time
}

func newRemoteView(parent walk.Container, app *App) (*remoteView, error) {
	rv := &remoteView{app: app}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, rv.paint)
	if err != nil {
		return nil, err
	}
	rv.CustomWidget = cw
	// 双缓冲：光标移动会触发重绘，单缓冲重绘会先填背景再贴图，肉眼可见闪烁。
	cw.SetPaintMode(walk.PaintBuffered)
	cw.SetInvalidatesOnResize(true)

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		rv.onMove(x, y)
	})
	cw.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		_ = cw.SetFocus()
		rv.onButton(x, y, button, true)
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		rv.onButton(x, y, button, false)
	})
	cw.MouseWheel().Attach(func(x, y int, button walk.MouseButton) {
		delta := walk.MouseWheelEventDelta(button)
		if delta == 0 {
			return
		}
		if mx, my, ok := rv.toImage(x, y); ok {
			app.sendMouseWheel(mx, my, delta)
		}
	})
	cw.KeyDown().Attach(func(key walk.Key) {
		app.sendKey(uint32(key), true)
	})
	cw.KeyUp().Attach(func(key walk.Key) {
		app.sendKey(uint32(key), false)
	})
	return rv, nil
}

func (rv *remoteView) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	hdc := windows.Handle(canvas.HDC())
	cb := rv.ClientBoundsPixels()

	rv.mu.Lock()
	img := rv.img
	cx, cy, vis := rv.cx, rv.cy, rv.visible
	placeholder := rv.placeholder
	rv.mu.Unlock()

	p := activePalette
	view.FillRect(hdc, 0, 0, int(cb.Width), int(cb.Height), uint32(p.VideoBg))
	if img == nil || img.Rect.Dx() <= 0 || img.Rect.Dy() <= 0 {
		size := 16 * canvas.DPI() / 96
		view.DrawTextCentered(hdc, 0, 0, int(cb.Width), int(cb.Height), size, placeholder, uint32(p.Placeholder))
		return nil
	}
	g := view.FitGeom(int(cb.Width), int(cb.Height), img.Rect.Dx(), img.Rect.Dy())
	g.DrawImage(hdc, img)
	g.DrawCursor(hdc, cx, cy, vis)

	rv.mu.Lock()
	rv.geom = g
	rv.mu.Unlock()
	return nil
}

// setImage 更新待绘制帧（会话协程调用，线程安全）。
func (rv *remoteView) setImage(img *image.RGBA) {
	rv.mu.Lock()
	rv.img = img
	rv.mu.Unlock()
	rv.Invalidate()
}

// setCursor 更新远程光标位置与可见性（会话协程调用）。
func (rv *remoteView) setCursor(x, y int, visible bool) {
	rv.mu.Lock()
	if rv.cx == x && rv.cy == y && rv.visible == visible {
		rv.mu.Unlock()
		return
	}
	rv.cx, rv.cy, rv.visible = x, y, visible
	rv.mu.Unlock()
	rv.Invalidate()
}

// setPlaceholder 设置无画面时居中的提示文字。
func (rv *remoteView) setPlaceholder(text string) {
	rv.mu.Lock()
	if rv.placeholder == text {
		rv.mu.Unlock()
		return
	}
	rv.placeholder = text
	rv.mu.Unlock()
	rv.Invalidate()
}

func (rv *remoteView) reset() {
	rv.mu.Lock()
	rv.img = nil
	rv.visible = false
	rv.mu.Unlock()
	rv.Invalidate()
}

func (rv *remoteView) toImage(x, y int) (int, int, bool) {
	rv.mu.Lock()
	g := rv.geom
	rv.mu.Unlock()
	return g.ClientToImage(x, y)
}

func (rv *remoteView) onMove(x, y int) {
	if !rv.app.sess.IsActive() {
		return
	}
	now := time.Now()
	if now.Sub(rv.lastMove) < 8*time.Millisecond {
		return
	}
	rv.lastMove = now
	if mx, my, ok := rv.toImage(x, y); ok {
		rv.app.sendMouseMove(mx, my)
	}
}

func (rv *remoteView) onButton(x, y int, button walk.MouseButton, down bool) {
	if !rv.app.sess.IsActive() {
		return
	}
	var b int
	switch button {
	case walk.RightButton:
		b = btnRight
	case walk.MiddleButton:
		b = btnMiddle
	default:
		b = btnLeft
	}
	if mx, my, ok := rv.toImage(x, y); ok {
		rv.app.sendMouseButton(mx, my, b, down)
	}
}
