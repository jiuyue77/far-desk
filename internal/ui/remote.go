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

	lastMove  time.Time // 上次上报受控端的时间
	lastPaint time.Time // 上次因预测触发重绘的时间
	pendingX  int
	pendingY  int
	pending   bool
	// physX/physY 上次实际观察到的本地指针位置（图像坐标）。
	// 只有本地指针真的移动了才下发：位置没变的重复鼠标消息会把目标机光标反复拽回。
	physX      int
	physY      int
	physValid  bool
	flushTimer *time.Timer

	// cache 保存按客户区尺寸缩放后的画面：光标移动会高频重绘，
	// 每次重绘都重新缩放整幅画面会把 UI 线程占满，视频帧反而被挤掉。
	cache view.FrameCache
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
	// 隐藏系统箭头：画面上只保留目标机的真实光标（本地预测 + 回传校正），
	// 否则系统箭头永远停在控制端鼠标位置，看起来像「目标机鼠标不动」。
	installHiddenCursor(cw.Handle())
	installFocusLostHandler(cw.Handle(), rv.sess.sendReleaseAll)

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		// 滚轮与键盘消息只投递给焦点窗口：焦点落在会话窗口其他控件上时
		// 先把焦点交回画面，否则滚轮会滚到别的控件上，画面毫无反应。
		if f := win.GetFocus(); f != 0 && f != cw.Handle() {
			_ = cw.SetFocus()
		}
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
		// Walk 把 WM_MOUSEWHEEL 的 lParam 原样交给事件，而该坐标是屏幕坐标；
		// 不换算成客户区坐标会被 toImage 判为画面外，滚轮事件整条丢失。
		pt := win.POINT{X: int32(x), Y: int32(y)}
		if !win.ScreenToClient(cw.Handle(), &pt) {
			return
		}
		if mx, my, ok := rv.toImage(int(pt.X), int(pt.Y)); ok {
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
	cw, ch := int(cb.Width), int(cb.Height)

	rv.mu.Lock()
	img := rv.img
	cx, cy, vis := rv.cx, rv.cy, rv.visible
	placeholder := rv.placeholder
	rv.mu.Unlock()

	p := activePalette
	if img == nil || img.Rect.Dx() <= 0 || img.Rect.Dy() <= 0 {
		view.FillRect(hdc, 0, 0, cw, ch, uint32(p.VideoBg))
		size := 16 * canvas.DPI() / 96
		view.DrawTextCentered(hdc, 0, 0, cw, ch, size, placeholder, uint32(p.Placeholder))
		return nil
	}
	g := view.FitGeom(cw, ch, img.Rect.Dx(), img.Rect.Dy())
	// 只有在帧或客户区尺寸变化时才重新缩放；光标移动引起的重绘只做位块拷贝。
	rv.cache.Draw(hdc, img, g, cw, ch, uint32(p.VideoBg))
	g.DrawCursor(hdc, cx, cy, vis)

	rv.mu.Lock()
	rv.geom = g
	rv.mu.Unlock()
	return nil
}

// releaseCache 释放缩放帧缓存，由关闭会话时的 UI 线程调用。
func (rv *remoteView) releaseCache() {
	rv.cache.Release()
}

// setImage 更新待绘制帧（会话协程调用，线程安全）。
func (rv *remoteView) setImage(img *image.RGBA) {
	rv.mu.Lock()
	rv.img = img
	rv.mu.Unlock()
	rv.Invalidate()
}

// setCursor 更新远程光标位置与可见性（会话协程调用）。
// echo 表示这次位置变化就是本机刚下发的鼠标注入在目标机上的回显，
// 本地预测已经在同一处，只同步可见性；否则说明目标机本地有人动了鼠标，
// 位置立即跟随，避免控制端把目标机光标反复拽回。
func (rv *remoteView) setCursor(x, y int, visible, echo bool) {
	rv.mu.Lock()
	if echo {
		changed := visible != rv.visible
		rv.visible = visible
		rv.mu.Unlock()
		if changed {
			rv.Invalidate()
		}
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
	rv.physValid = false
	rv.pending = false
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
	moved := rv.cx != mx || rv.cy != my
	rv.cx, rv.cy, rv.visible = mx, my, true
	// 指针位置没变就不下发（窗口重绘、焦点变化等场合也会收到相同坐标的移动消息，
	// 重复下发会把目标机本地鼠标反复拉回控制端位置）。
	localMove := !rv.physValid || rv.physX != mx || rv.physY != my
	rv.physX, rv.physY, rv.physValid = mx, my, true
	paint := moved && now.Sub(rv.lastPaint) >= 10*time.Millisecond
	if paint {
		rv.lastPaint = now
	}
	send := false
	switch {
	case !localMove:
		// 目标机光标可能被本地用户移到别处，但控制端指针没动就不要再下发。
	case now.Sub(rv.lastMove) >= remoteMouseMoveInterval:
		send = true
		rv.lastMove = now
		rv.pending = false
	default:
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
