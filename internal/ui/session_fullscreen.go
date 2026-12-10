//go:build windows

package ui

import (
	"log"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"fardesk/internal/i18n"
)

// 全屏唤醒热区：鼠标移到画面顶部多少像素内唤出工具条。
const fullscreenHotZone = 4

// toggleSessionFullscreen 由工具条按钮、F11 与 Esc 触发。
func (a *App) toggleSessionFullscreen() {
	if a.activeSession() == nil {
		return
	}
	a.setSessionFullscreen(!a.fullscreen)
}

// setSessionFullscreen 切换会话窗口的全屏状态。
//
// 全屏采用「去掉标题栏/边框 + 铺满当前显示器」而不是 ShowWindow(SW_MAXIMIZE)：
// 后者仍保留标题栏与任务栏区域，和远程桌面的沉浸感不一致。进入前保存窗口
// 样式与位置，退出时原样还原（含原最大化状态）。
func (a *App) setSessionFullscreen(on bool) {
	if a.sessWin == nil || a.fullscreen == on {
		return
	}
	hwnd := a.sessWin.Handle()
	a.fullscreen = on
	if on {
		a.fsStyle = win.GetWindowLongPtr(hwnd, win.GWL_STYLE)
		a.fsExStyle = win.GetWindowLongPtr(hwnd, win.GWL_EXSTYLE)
		a.fsMaximized = win.IsZoomed(hwnd)
		a.fsPlace = win.WINDOWPLACEMENT{Length: uint32(unsafe.Sizeof(win.WINDOWPLACEMENT{}))}
		if !win.GetWindowPlacement(hwnd, &a.fsPlace) {
			a.fsPlace = win.WINDOWPLACEMENT{}
		}
		if a.fsMaximized || win.IsIconic(hwnd) {
			win.ShowWindow(hwnd, win.SW_RESTORE)
		}
		a.fsBarWasHidden = a.barHidden
		style := uint32(a.fsStyle) &^ uint32(win.WS_CAPTION|win.WS_THICKFRAME|
			win.WS_MINIMIZEBOX|win.WS_MAXIMIZEBOX|win.WS_SYSMENU)
		win.SetWindowLongPtr(hwnd, win.GWL_STYLE, uintptr(style|uint32(win.WS_POPUP)))
		rc := a.sessionMonitorRect(hwnd)
		win.SetWindowPos(hwnd, win.HWND_TOP, rc.Left, rc.Top,
			rc.Right-rc.Left, rc.Bottom-rc.Top,
			win.SWP_FRAMECHANGED|win.SWP_SHOWWINDOW)
		log.Printf("进入全屏：显示器 %dx%d", rc.Right-rc.Left, rc.Bottom-rc.Top)
		// 标签条与会话信息栏让位给画面；工具条由顶部热区唤出，并回到顶部居中。
		if a.tabStrip != nil {
			a.tabStrip.SetVisible(false)
		}
		if a.sessFoot != nil {
			a.sessFoot.SetVisible(false)
		}
		a.barPlaced = false
		a.setSessionBarVisible(false)
	} else {
		a.stopFullscreenBarTimer()
		win.SetWindowLongPtr(hwnd, win.GWL_STYLE, a.fsStyle)
		win.SetWindowLongPtr(hwnd, win.GWL_EXSTYLE, a.fsExStyle)
		win.SetWindowPos(hwnd, win.HWND_TOP, 0, 0, 0, 0,
			win.SWP_FRAMECHANGED|win.SWP_NOMOVE|win.SWP_NOSIZE)
		if a.fsPlace.Length != 0 {
			win.SetWindowPlacement(hwnd, &a.fsPlace)
		}
		if a.fsMaximized {
			win.ShowWindow(hwnd, win.SW_MAXIMIZE)
		}
		if a.tabStrip != nil {
			a.tabStrip.SetVisible(true)
		}
		if a.sessFoot != nil {
			a.sessFoot.SetVisible(true)
		}
		if a.btnToolbarShow != nil {
			a.btnToolbarShow.SetVisible(true)
		}
		// 还原进入全屏前的工具条显隐，而不是一律显示。
		a.setSessionBarVisible(!a.fsBarWasHidden)
	}
	a.refreshSessionBar()
	a.layoutTabs()
	a.layoutSessionVideo()
	if s := a.activeSession(); s != nil && s.remote != nil {
		_ = s.remote.SetFocus()
	}
	a.scheduleFullscreenSettle()
}

// scheduleFullscreenSettle 在全屏切换后延时校准一次布局与重绘。
//
// Walk 的布局是异步应用的：切换样式与尺寸的当次调用里 stage 往往还是旧尺寸，
// 若之后 SizeChanged 没有再次触发，画面会停在旧位置或被父容器裁掉，表现为黑屏。
// 延时一帧后按窗口客户区重新对齐 stage/video/画面控件，并强制整窗重绘。
func (a *App) scheduleFullscreenSettle() {
	a.stopFullscreenSettleTimer()
	a.fsSettleTimer = time.AfterFunc(120*time.Millisecond, func() {
		a.ui(a.settleFullscreenLayout)
	})
}

func (a *App) stopFullscreenSettleTimer() {
	if a.fsSettleTimer != nil {
		a.fsSettleTimer.Stop()
		a.fsSettleTimer = nil
	}
}

func (a *App) settleFullscreenLayout() {
	a.fsSettleTimer = nil
	if a.sessWin == nil || !a.sessWin.Visible() {
		return
	}
	hwnd := a.sessWin.Handle()
	cb := a.sessWin.ClientBoundsPixels()
	stage := walk.Rectangle{}
	video := walk.Rectangle{}
	if a.stage != nil {
		stage = a.stage.BoundsPixels()
		// 网格布局还没应用时 stage 仍是旧尺寸：全屏下直接对齐到窗口客户区。
		if a.fullscreen && cb.Width > 0 && cb.Height > 0 &&
			(stage.Width != cb.Width || stage.Height != cb.Height) {
			_ = a.stage.SetBoundsPixels(walk.Rectangle{Width: cb.Width, Height: cb.Height})
			stage = a.stage.BoundsPixels()
		}
	}
	a.layoutSessionVideo()
	s := a.activeSession()
	if s != nil && s.remote != nil {
		video = s.remote.BoundsPixels()
		s.remote.Invalidate()
	}
	win.RedrawWindow(hwnd, nil, 0, win.RDW_INVALIDATE|win.RDW_ALLCHILDREN|
		win.RDW_FRAME|win.RDW_UPDATENOW)
	log.Printf("全屏校准 fullscreen=%v 客户区=%dx%d stage=%dx%d 画面=%dx%d",
		a.fullscreen, cb.Width, cb.Height, stage.Width, stage.Height, video.Width, video.Height)
}

// handleSessionShortcut 处理会话画面上的全局快捷键，返回 true 表示已消费。
func (a *App) handleSessionShortcut(key walk.Key) bool {
	switch key {
	case walk.KeyF11:
		a.toggleSessionFullscreen()
		return true
	case walk.KeyEscape:
		if a.fullscreen {
			a.setSessionFullscreen(false)
			a.setStatus(i18n.T("session.fullscreen.exited"))
			return true
		}
	}
	return false
}

// sessionHotZone 判断画面内的鼠标位置是否落在顶部唤醒热区。
func (a *App) sessionHotZone(w walk.Widget, y int) bool {
	if !a.fullscreen || a.sessBar == nil || a.sessBar.Visible() {
		return false
	}
	dpi := 96
	if w != nil {
		dpi = w.DPI()
	}
	return y <= walk.IntFrom96DPI(fullscreenHotZone, dpi)
}

// revealFullscreenBar 在全屏下短暂显示工具条，鼠标离开后 2 秒自动隐藏。
func (a *App) revealFullscreenBar() {
	if !a.fullscreen || a.sessBar == nil || a.sessBar.Visible() {
		return
	}
	a.setSessionBarVisible(true)
	a.stopFullscreenBarTimer()
	a.fsBarTimer = time.AfterFunc(2*time.Second, func() {
		a.ui(a.hideFullscreenBarIfIdle)
	})
}

// hideFullscreenBarIfIdle 鼠标不在工具条上时隐藏它；仍在上面则顺延 2 秒。
func (a *App) hideFullscreenBarIfIdle() {
	if !a.fullscreen || a.sessBar == nil || !a.sessBar.Visible() {
		return
	}
	if a.cursorOnSessionBar() {
		a.stopFullscreenBarTimer()
		a.fsBarTimer = time.AfterFunc(2*time.Second, func() {
			a.ui(a.hideFullscreenBarIfIdle)
		})
		return
	}
	a.setSessionBarVisible(false)
}

func (a *App) stopFullscreenBarTimer() {
	if a.fsBarTimer != nil {
		a.fsBarTimer.Stop()
		a.fsBarTimer = nil
	}
}

// cursorOnSessionBar 判断当前鼠标位置是否在工具条或其子控件上。
func (a *App) cursorOnSessionBar() bool {
	var pt win.POINT
	if !win.GetCursorPos(&pt) {
		return false
	}
	bar := a.sessBar.Handle()
	for h := win.WindowFromPoint(pt); h != 0; h = win.GetParent(h) {
		if h == bar {
			return true
		}
	}
	return false
}

// sessionMonitorRect 返回会话窗口所在显示器的物理像素矩形。
func (a *App) sessionMonitorRect(hwnd win.HWND) win.RECT {
	mon := win.MonitorFromWindow(hwnd, win.MONITOR_DEFAULTTONEAREST)
	mi := win.MONITORINFO{CbSize: uint32(unsafe.Sizeof(win.MONITORINFO{}))}
	if mon != 0 && win.GetMonitorInfo(mon, &mi) {
		return mi.RcMonitor
	}
	return win.RECT{
		Right:  win.GetSystemMetrics(win.SM_CXSCREEN),
		Bottom: win.GetSystemMetrics(win.SM_CYSCREEN),
	}
}
