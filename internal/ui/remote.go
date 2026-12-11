//go:build windows

package ui

import (
	"image"
	"sync"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/view"
)

const wsTabStop = 0x00010000
const remoteMouseMoveInterval = 8 * time.Millisecond
const cursorPredictionGrace = 100 * time.Millisecond

// remoteView 远程画面自绘控件：绘制视频帧、本地光标，并把键鼠事件转发给受控端。
type remoteView struct {
	*walk.CustomWidget
	sess *sessionView

	mu          sync.Mutex
	img         *image.RGBA
	geom        view.Geom
	cx, cy      int
	visible     bool
	placeholder string

	lastMove    time.Time // 上次上报受控端的时间
	lastPredict time.Time // 上次本地预测光标的时间
	lastPaint   time.Time // 上次因预测触发重绘的时间
	pendingX    int
	pendingY    int
	pending     bool
	flushTimer  *time.Timer
}

func newRemoteView(parent walk.Container, sess *sessionView) (*remoteView, error) {
	rv := &remoteView{sess: sess}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, rv.paint)
	if err != nil {
		return nil, err
	}
	rv.CustomWidget = cw
	// 双缓冲：光标移动会触发重绘，单缓冲重绘会先填背景再贴图，肉眼可见闪烁。
	cw.SetPaintMode(walk.PaintBuffered)
	cw.SetInvalidatesOnResize(true)
	installFocusLostHandler(cw.Handle(), rv.sess.sendReleaseAll)

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		// 全屏时鼠标移到画面顶部唤出工具条（mstsc 的连接栏交互）；
		// 这一段属于本机界面，不再把光标送到受控端顶部。
		if rv.sess.app.sessionHotZone(cw, y) {
			rv.sess.app.revealFullscreenBar()
			return
		}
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
			rv.sess.sendMouseWheel(mx, my, delta)
		}
	})
	cw.KeyDown().Attach(func(key walk.Key) {
		// F11 切换全屏、全屏下 Esc 退出，其余按键转发给受控端。
		if rv.sess.app.handleSessionShortcut(key) {
			return
		}
		rv.sess.sendKey(uint32(key), true)
	})
	cw.KeyUp().Attach(func(key walk.Key) {
		rv.sess.sendKey(uint32(key), false)
	})
	// 拖入窗口即上传到目标机桌面，复用文件传输通道与任务队列。
	cw.DropFiles().Attach(func(paths []string) {
		rv.sess.dropUpload(paths)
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
	// 系统箭头落在视频上时就是指针本身；再叠加绘制的远程光标会因帧率低于
	// 系统光标刷新率而在移动时出现「两个鼠标」的拖影，此时只保留系统箭头。
	if !rv.localPointerOnVideo() {
		g.DrawCursor(hdc, cx, cy, vis)
	}

	rv.mu.Lock()
	rv.geom = g
	rv.mu.Unlock()
	return nil
}

// localPointerOnVideo 判断系统鼠标指针当前是否落在视频控件上。
func (rv *remoteView) localPointerOnVideo() bool {
	var pt win.POINT
	if !win.GetCursorPos(&pt) {
		return false
	}
	return win.WindowFromPoint(pt) == rv.Handle()
}

// setImage 更新待绘制帧（会话协程调用，线程安全）。
func (rv *remoteView) setImage(img *image.RGBA) {
	rv.mu.Lock()
	rv.img = img
	rv.mu.Unlock()
	rv.Invalidate()
}

// setCursor 更新远程光标位置与可见性（会话协程调用）。
// 本地刚移动过鼠标时忽略远端回传：那条消息携带的是 RTT 之前的位置，
// 以本地预测为准，否则箭头会被旧位置拉回去，产生「慢半拍」的观感。
func (rv *remoteView) setCursor(x, y int, visible bool) {
	rv.mu.Lock()
	if time.Since(rv.lastPredict) < cursorPredictionGrace {
		rv.mu.Unlock()
		return
	}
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
	rv.lastPredict = time.Time{}
	rv.mu.Unlock()
	rv.Invalidate()
}

func (rv *remoteView) toImage(x, y int) (int, int, bool) {
	rv.mu.Lock()
	g := rv.geom
	rv.mu.Unlock()
	return g.ClientToImage(x, y)
}

// onMove 处理鼠标移动：本地先按当前位置预测绘制光标（不等受控端回传），
// 再以 8ms 节流上报。节流窗口内的最后一个位置会定时补发，
// 否则快速甩动后受控端指针会停在旧位置，点击前的画面显得「跟不上」。
func (rv *remoteView) onMove(x, y int) {
	if !rv.sess.viewer.IsActive() {
		return
	}
	mx, my, ok := rv.toImage(x, y)
	if !ok {
		return
	}
	now := time.Now()
	rv.mu.Lock()
	rv.cx, rv.cy, rv.visible = mx, my, true
	rv.lastPredict = now
	paint := now.Sub(rv.lastPaint) >= 10*time.Millisecond
	if paint {
		rv.lastPaint = now
	}
	send := now.Sub(rv.lastMove) >= remoteMouseMoveInterval
	if send {
		rv.lastMove = now
		rv.pending = false
	} else {
		rv.pendingX, rv.pendingY, rv.pending = mx, my, true
		if rv.flushTimer == nil {
			rv.flushTimer = time.AfterFunc(remoteMouseMoveInterval, rv.flushPending)
		}
	}
	rv.mu.Unlock()
	if paint {
		rv.Invalidate()
	}
	if send {
		rv.sess.sendMouseMove(mx, my)
	}
}

// flushPending 补发节流窗口内最后一个鼠标位置。
func (rv *remoteView) flushPending() {
	rv.mu.Lock()
	rv.flushTimer = nil
	if !rv.pending {
		rv.mu.Unlock()
		return
	}
	x, y := rv.pendingX, rv.pendingY
	rv.pending = false
	rv.lastMove = time.Now()
	rv.mu.Unlock()
	rv.sess.sendMouseMove(x, y)
}

func (rv *remoteView) onButton(x, y int, button walk.MouseButton, down bool) {
	if !rv.sess.viewer.IsActive() {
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
		rv.sess.sendMouseButton(mx, my, b, down)
	}
}
