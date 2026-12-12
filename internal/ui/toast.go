//go:build windows

package ui

import (
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/clipboard"
	"fardesk/internal/i18n"
	"fardesk/internal/view"
)

// notifyKind 通知类型，决定 Toast 左侧色条与任务中心类型文字。
type notifyKind int

const (
	notifyInfo notifyKind = iota
	notifySuccess
	notifyWarning
	notifyError
)

const (
	toastWidth       = 320
	maxToasts        = 3
	maxNotifications = 200

	toastLifetime = 4 * time.Second
	// toastHoverLifetime 悬停时的存活上限：鼠标停在提示上只延后消失，
	// 不能一直挂着等用户手动关闭。
	toastHoverLifetime = 8 * time.Second
	toastHoverStep     = 2 * time.Second
)

// notification 一条任务中心记录；Toast 与历史共用同一份内容。
type notification struct {
	At     time.Time
	Kind   notifyKind
	Title  string
	Detail string
}

// notify 追加一条通知并弹出 Toast，可从任意协程调用。
func (a *App) notify(kind notifyKind, title, detail string) {
	if a.closing.Load() {
		return
	}
	n := notification{At: time.Now(), Kind: kind, Title: title, Detail: detail}
	a.notifyMu.Lock()
	a.notifications = append(a.notifications, n)
	if len(a.notifications) > maxNotifications {
		a.notifications = a.notifications[len(a.notifications)-maxNotifications:]
	}
	a.notifyMu.Unlock()
	a.ui(func() { a.showToast(n) })
}

// notifyT 用 i18n key 生成通知文字。
func (a *App) notifyT(kind notifyKind, titleKey, detailKey string, kv ...string) {
	a.notify(kind, i18n.T(titleKey), i18n.T(detailKey, kv...))
}

func (a *App) notificationSnapshot() []notification {
	a.notifyMu.Lock()
	defer a.notifyMu.Unlock()
	list := make([]notification, len(a.notifications))
	copy(list, a.notifications)
	return list
}

// ---- Toast 浮层 ----

type toastWindow struct {
	hwnd       win.HWND
	app        *App
	msg        notification
	width      int
	height     int
	hover      bool
	closeHover bool
	// shownAt 首次显示时间，用于悬停时的存活上限。
	shownAt time.Time

	timer      *time.Timer
	leaveTimer *time.Timer
}

const toastClassName = "FarDeskToast"

var (
	toastClassOnce sync.Once
	toastClassErr  error
	toastProc      = windows.NewCallback(toastWndProc)
	user32Proc     = windows.NewLazySystemDLL("user32.dll")
	procSetLayered = user32Proc.NewProc("SetLayeredWindowAttributes")
)

const (
	lwaAlpha  = 0x00000002
	wsExTool  = 0x00000080
	wsExTop   = 0x00000008
	wsExNoAct = 0x08000000
	wsPopup   = 0x80000000
)

func ensureToastClass() error {
	toastClassOnce.Do(func() {
		inst := win.GetModuleHandle(nil)
		name, err := windows.UTF16PtrFromString(toastClassName)
		if err != nil {
			toastClassErr = err
			return
		}
		wc := win.WNDCLASSEX{
			CbSize:        uint32(unsafe.Sizeof(win.WNDCLASSEX{})),
			LpfnWndProc:   toastProc,
			HInstance:     inst,
			HCursor:       win.LoadCursor(0, win.MAKEINTRESOURCE(win.IDC_ARROW)),
			LpszClassName: name,
		}
		if win.RegisterClassEx(&wc) == 0 {
			toastClassErr = fmt.Errorf("注册 Toast 窗口类失败")
		}
		runtime.KeepAlive(name)
	})
	return toastClassErr
}

func (a *App) toastOwner() win.HWND {
	if a.sessWin != nil && a.sessWin.Visible() {
		return a.sessWin.Handle()
	}
	if a.mw != nil {
		return a.mw.Handle()
	}
	return 0
}

// showToast 创建并显示一条 Toast，最多同时堆叠 3 条。
func (a *App) showToast(n notification) {
	if a.closing.Load() || a.mw == nil {
		return
	}
	if err := ensureToastClass(); err != nil {
		return
	}
	dpi := a.mw.DPI()
	t := &toastWindow{app: a, msg: n, shownAt: time.Now()}
	t.width = walk.IntFrom96DPI(toastWidth, dpi)
	t.height = walk.IntFrom96DPI(52, dpi)
	if n.Detail != "" {
		t.height = walk.IntFrom96DPI(64, dpi)
	}
	inst := win.GetModuleHandle(nil)
	class, _ := windows.UTF16PtrFromString(toastClassName)
	ex := uint32(wsExTool | wsExTop | wsExNoAct | win.WS_EX_LAYERED)
	hwnd := win.CreateWindowEx(ex, class, nil, wsPopup,
		0, 0, int32(t.width), int32(t.height), a.toastOwner(), 0, inst, nil)
	if hwnd == 0 {
		return
	}
	t.hwnd = hwnd
	win.SetWindowLongPtr(hwnd, win.GWLP_USERDATA, uintptr(unsafe.Pointer(t)))
	t.setAlpha(255)
	win.ShowWindow(hwnd, win.SW_SHOWNOACTIVATE)
	a.toasts = append(a.toasts, t)
	// 超出上限时立即移除最旧的一条，避免通知堆满屏幕。
	for len(a.toasts) > maxToasts {
		a.dismissToast(a.toasts[0])
	}
	a.layoutToasts()
	t.arm(toastLifetime)
}

func (t *toastWindow) setAlpha(alpha byte) {
	if t.hwnd == 0 {
		return
	}
	_, _, _ = procSetLayered.Call(uintptr(t.hwnd), 0, uintptr(alpha), lwaAlpha)
}

// dismissToast 关闭指定 Toast 并重排剩余项。
func (a *App) dismissToast(t *toastWindow) {
	if t == nil {
		return
	}
	for i, item := range a.toasts {
		if item == t {
			a.toasts = append(a.toasts[:i], a.toasts[i+1:]...)
			break
		}
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	if t.leaveTimer != nil {
		t.leaveTimer.Stop()
	}
	if t.hwnd != 0 {
		hwnd := t.hwnd
		t.hwnd = 0
		// 置顶分层窗口直接销毁时，下方窗口偶尔收不到重绘消息，屏幕上会留下
		// 提示的残影；先隐藏再销毁，让被遮住的区域强制重绘。
		win.ShowWindow(hwnd, win.SW_HIDE)
		win.DestroyWindow(hwnd)
	}
	a.layoutToasts()
}

// layoutToasts 把 Toast 从右下角向上堆叠，跟随当前活动窗口。
func (a *App) layoutToasts() {
	if len(a.toasts) == 0 {
		return
	}
	owner := a.toastOwner()
	if owner == 0 {
		return
	}
	var r win.RECT
	if !win.GetWindowRect(owner, &r) {
		return
	}
	dpi := a.mw.DPI()
	margin := int32(walk.IntFrom96DPI(16, dpi))
	gap := int32(walk.IntFrom96DPI(8, dpi))
	x := r.Right - int32(a.toasts[len(a.toasts)-1].width) - margin
	y := r.Bottom - margin
	for i := len(a.toasts) - 1; i >= 0; i-- {
		t := a.toasts[i]
		y -= int32(t.height)
		win.SetWindowPos(t.hwnd, win.HWND_TOPMOST, x, y, int32(t.width), int32(t.height),
			win.SWP_NOACTIVATE|win.SWP_SHOWWINDOW)
		y -= gap
	}
}

func toastFromHandle(hwnd win.HWND) *toastWindow {
	p := win.GetWindowLongPtr(hwnd, win.GWLP_USERDATA)
	if p == 0 {
		return nil
	}
	return (*toastWindow)(unsafe.Pointer(p))
}

// arm 安排自动消失；悬停时延后，移开后重新计时，但整个存活时间不超过上限。
func (t *toastWindow) arm(d time.Duration) {
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(d, func() {
		t.app.ui(func() {
			if t.hwnd == 0 {
				return
			}
			if t.hover && time.Since(t.shownAt) < toastHoverLifetime {
				t.arm(toastHoverStep)
				return
			}
			t.app.dismissToast(t)
		})
	})
}

func (t *toastWindow) hoverPulse() {
	if t.leaveTimer != nil {
		return
	}
	var check func()
	check = func() {
		t.leaveTimer = nil
		if t.hwnd == 0 {
			return
		}
		var pt win.POINT
		var r win.RECT
		inside := win.GetCursorPos(&pt) && win.GetWindowRect(t.hwnd, &r) &&
			pt.X >= r.Left && pt.X < r.Right && pt.Y >= r.Top && pt.Y < r.Bottom
		if inside {
			t.leaveTimer = time.AfterFunc(400*time.Millisecond, func() { t.app.ui(check) })
			return
		}
		t.hover = false
		t.arm(toastHoverStep)
	}
	t.leaveTimer = time.AfterFunc(400*time.Millisecond, func() { t.app.ui(check) })
}

func toastWndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	t := toastFromHandle(hwnd)
	switch msg {
	case win.WM_ERASEBKGND:
		return 1
	case win.WM_PAINT:
		if t != nil {
			t.paint(hwnd)
		}
		return 0
	case win.WM_MOUSEMOVE:
		if t != nil && !t.hover {
			t.hover = true
			t.hoverPulse()
		}
		if t != nil {
			x := int(win.GET_X_LPARAM(lParam))
			_, width := t.clientSize()
			inClose := x >= width-walk.IntFrom96DPI(36, t.app.mw.DPI())
			if inClose != t.closeHover {
				t.closeHover = inClose
				win.InvalidateRect(hwnd, nil, false)
			}
		}
	case win.WM_LBUTTONUP:
		if t != nil {
			x := int(win.GET_X_LPARAM(lParam))
			_, width := t.clientSize()
			if x >= width-walk.IntFrom96DPI(36, t.app.mw.DPI()) {
				t.app.dismissToast(t)
				return 0
			}
			time.AfterFunc(time.Millisecond, func() { t.app.ui(func() { t.app.showTaskCenter() }) })
		}
	}
	return win.DefWindowProc(hwnd, msg, wParam, lParam)
}

func (t *toastWindow) clientSize() (int, int) {
	var r win.RECT
	if t.hwnd == 0 || !win.GetClientRect(t.hwnd, &r) {
		return 0, 0
	}
	return int(r.Right - r.Left), int(r.Bottom - r.Top)
}

func (t *toastWindow) paint(hwnd win.HWND) {
	var ps win.PAINTSTRUCT
	hdc := win.BeginPaint(hwnd, &ps)
	if hdc == 0 {
		return
	}
	defer win.EndPaint(hwnd, &ps)

	p := activePalette
	dpi := t.app.mw.DPI()
	w, h := t.clientSize()
	accent := p.Accent
	icon := "info"
	switch t.msg.Kind {
	case notifySuccess:
		accent, icon = p.Success, "check"
	case notifyWarning:
		accent, icon = p.Warning, "warning"
	case notifyError:
		accent, icon = p.Danger, "error"
	}
	handle := windows.Handle(hdc)
	view.FillRoundRect(handle, 0, 0, w, h, walk.IntFrom96DPI(radiusCard, dpi),
		uint32(p.Surface), uint32(p.BorderStrong))
	// 左侧 3px 色条表达类型，避免只靠颜色区分时缺少文字。
	view.FillRoundRect(handle, 0, walk.IntFrom96DPI(10, dpi), walk.IntFrom96DPI(3, dpi),
		h-walk.IntFrom96DPI(20, dpi), walk.IntFrom96DPI(2, dpi), uint32(accent), uint32(accent))
	pad := walk.IntFrom96DPI(12, dpi)
	iconSize := walk.IntFrom96DPI(16, dpi)
	drawIcon(handle, icon, pad+walk.IntFrom96DPI(4, dpi), (h-iconSize)/2, iconSize, uint32(accent))

	textX := pad + walk.IntFrom96DPI(32, dpi)
	textW := w - textX - walk.IntFrom96DPI(36, dpi)
	titleSize := walk.IntFrom96DPI(fontEmphasis, dpi)
	if t.msg.Detail == "" {
		view.DrawTextLeftWeight(handle, textX, 0, textW, h, titleSize, t.msg.Title, uint32(p.Text), 600)
	} else {
		view.DrawTextLeftWeight(handle, textX, walk.IntFrom96DPI(8, dpi), textW,
			walk.IntFrom96DPI(22, dpi), titleSize, t.msg.Title, uint32(p.Text), 600)
		view.DrawTextLeft(handle, textX, walk.IntFrom96DPI(30, dpi), textW,
			walk.IntFrom96DPI(20, dpi), walk.IntFrom96DPI(fontCaption, dpi), t.msg.Detail, uint32(p.Dim))
	}
	closeColor := p.Dim
	if t.closeHover {
		closeColor = p.Text
	}
	closeSize := walk.IntFrom96DPI(12, dpi)
	drawIcon(handle, "close", w-walk.IntFrom96DPI(28, dpi), walk.IntFrom96DPI(12, dpi),
		closeSize, uint32(closeColor))
}

// showTaskCenter 打开任务中心：查看通知历史与完整错误信息。
func (a *App) showTaskCenter() {
	if a.mw == nil {
		return
	}
	dlg, vb := newDialogScaffoldResizable(a.mw, i18n.T("tasks.title"), 720, 460)
	if dlg == nil {
		return
	}
	items := a.notificationSnapshot()
	// 最新记录排在前面，便于直接看到刚发生的事件。
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	model := &notifyModel{items: items}
	tv, err := walk.NewTableView(dlg)
	if err != nil {
		dlg.Dispose()
		return
	}
	for _, c := range []struct {
		title string
		width int
	}{
		{i18n.T("tasks.time"), 96},
		{i18n.T("tasks.kind"), 80},
		{i18n.T("tasks.detail"), 480},
	} {
		col := walk.NewTableViewColumn()
		col.SetTitle(c.title)
		col.SetWidth(c.width)
		_ = tv.Columns().Add(col)
	}
	_ = tv.SetModel(model)
	tv.SetCellStyler(&themeStyler{tv: tv})
	_ = vb.SetStretchFactor(tv, 1)

	detail, _ := walk.NewTextEdit(dlg)
	if detail != nil {
		detail.SetReadOnly(true)
		_ = detail.SetMinMaxSize(walk.Size{Height: 72}, walk.Size{Height: 72})
		if len(items) > 0 {
			detail.SetText(items[0].Detail)
		}
	}
	tv.CurrentIndexChanged().Attach(func() {
		i := tv.CurrentIndex()
		if detail == nil || i < 0 || i >= len(model.items) {
			return
		}
		detail.SetText(model.items[i].Detail)
	})

	bottom, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	bottom.SetLayout(hb)
	_ = bottom.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = newFlatButtonSized(bottom, i18n.T("tasks.clear"), false, 108, 36, func() {
		a.notifyMu.Lock()
		a.notifications = nil
		a.notifyMu.Unlock()
		model.set(nil)
		if detail != nil {
			detail.SetText("")
		}
	})
	_, _ = newFlatButtonSized(bottom, i18n.T("tasks.copy"), false, 108, 36, func() {
		i := tv.CurrentIndex()
		if i < 0 || i >= len(model.items) {
			return
		}
		_ = clipboard.WriteText(model.items[i].Detail)
		a.setStatus(i18n.T("tasks.copied"))
	})
	_, _ = walk.NewHSpacer(bottom)
	closeBtn, _ := newFlatButtonSized(bottom, i18n.T("common.close"), false, 96, 36, func() { dlg.Cancel() })
	if closeBtn != nil {
		_ = closeBtn.SetFocus()
	}
	bindDialogKeys(dlg, nil, func() { dlg.Cancel() })
	themeAll(dlg, activePalette)
	dlg.Run()
}

// notifyModel 任务中心表格模型。
type notifyModel struct {
	walk.TableModelBase
	items []notification
}

func (m *notifyModel) RowCount() int { return len(m.items) }

func (m *notifyModel) Value(row, col int) interface{} {
	if row < 0 || row >= len(m.items) {
		return ""
	}
	n := m.items[row]
	switch col {
	case 0:
		return n.At.Format("15:04:05")
	case 1:
		return kindText(n.Kind)
	}
	if n.Detail == "" {
		return n.Title
	}
	return n.Detail
}

func (m *notifyModel) set(items []notification) {
	m.items = items
	m.PublishRowsReset()
}

func kindText(k notifyKind) string {
	switch k {
	case notifySuccess:
		return i18n.T("kind.success")
	case notifyWarning:
		return i18n.T("kind.warning")
	case notifyError:
		return i18n.T("kind.error")
	}
	return i18n.T("kind.info")
}
