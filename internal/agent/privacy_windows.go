//go:build windows

package agent

import (
	"fmt"
	"log"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/capture"
)

// 隐私屏：在每台显示器上铺一块置顶黑色遮罩窗并居中提示，本地用户看不到桌面。
//
// 两个关键约束：
//  1. 遮罩必须从屏幕捕获中排除，否则主控端也只能看到黑屏，依赖 Win10 2004+
//     的 WDA_EXCLUDEFROMCAPTURE；旧系统不支持时直接报错（best-effort，非驱动级）。
//  2. 遮罩必须点击穿透（WS_EX_LAYERED + WS_EX_TRANSPARENT），否则主控端注入的
//     鼠标会被遮罩吃掉，远程操作整个失效。
const (
	privacyClassName = "FarDeskPrivacyScreen"
	// WDA_EXCLUDEFROMCAPTURE：窗口不出现在截屏/录屏（含桌面复制）结果里。
	wdaExcludeFromCapture = 0x00000011
	// LWA_ALPHA：分层窗口按 alpha 合成；配合 WS_EX_TRANSPARENT 实现点击穿透。
	lwaAlpha = 0x00000002
	// 低级键鼠钩子：只放行主控端 SendInput 注入的事件，挡掉本机物理输入，
	// 否则现场人员仍能右键/Alt+Tab 弹出菜单盖在遮罩上，隐私形同虚设。
	whKeyboardLL  = 13
	whMouseLL     = 14
	llkhfInjected = 0x00000010
	llmhfInjected = 0x00000001
	// privacyTimerID 定时把遮罩重新提到最顶层，压住后弹出的置顶窗口。
	privacyTimerID = 1
)

// kbdHookStruct / mouseHookStruct 对应 KBDLLHOOKSTRUCT / MSLLHOOKSTRUCT。
type kbdHookStruct struct {
	vkCode    uint32
	scanCode  uint32
	flags     uint32
	time      uint32
	extraInfo uintptr
}

type mouseHookStruct struct {
	pt        struct{ x, y int32 }
	mouseData uint32
	flags     uint32
	time      uint32
	extraInfo uintptr
}

var (
	privacyUser32 = windows.NewLazySystemDLL("user32.dll")
	privacyGdi32  = windows.NewLazySystemDLL("gdi32.dll")
	// procSetWindowDisplayAffinity 把遮罩窗从捕获结果里排除。
	procSetWindowDisplayAffinity = privacyUser32.NewProc("SetWindowDisplayAffinity")
	// procSetLayeredWindowAttributes 设置分层窗口不透明度。
	procSetLayeredWindowAttributes = privacyUser32.NewProc("SetLayeredWindowAttributes")
	// procFillRect 填充客户区背景。
	procFillRect = privacyUser32.NewProc("FillRect")
	// procCreateSolidBrush 创建纯色画刷。
	procCreateSolidBrush = privacyGdi32.NewProc("CreateSolidBrush")
	// procPostThreadMessageW 向隐私屏 UI 线程投递 WM_QUIT，结束其消息循环。
	procPostThreadMessageW = privacyUser32.NewProc("PostThreadMessageW")
	// 低级键鼠钩子与重排顶层窗口。
	procSetWindowsHookExW   = privacyUser32.NewProc("SetWindowsHookExW")
	procCallNextHookEx      = privacyUser32.NewProc("CallNextHookEx")
	procUnhookWindowsHookEx = privacyUser32.NewProc("UnhookWindowsHookEx")

	privacyWndProc   = syscall.NewCallback(privacyWindowProc)
	privacyKbdHook   = syscall.NewCallback(privacyKeyboardHookProc)
	privacyMouseHook = syscall.NewCallback(privacyMouseHookProc)

	privacyMu     sync.Mutex
	privacyOn     bool
	privacyTID    uint32
	privacyHWNDs  []win.HWND
	privacyExited chan struct{}
	// 钩子句柄只在 UI 线程安装与卸载。
	privacyKbdHookHandle, privacyMouseHookHandle uintptr
)

// SetPrivacyScreen 开启/关闭目标机隐私屏，返回是否成功与可读原因。
// 幂等：重复开启/关闭直接返回成功。
func SetPrivacyScreen(on bool) (bool, string) {
	privacyMu.Lock()
	defer privacyMu.Unlock()
	if on == privacyOn {
		return true, ""
	}
	if on {
		if err := startPrivacyLocked(); err != nil {
			log.Printf("开启隐私屏失败: %v", err)
			return false, err.Error()
		}
		privacyOn = true
		log.Printf("隐私屏已开启（%d 台显示器）", len(privacyHWNDs))
		return true, ""
	}
	stopPrivacyLocked()
	privacyOn = false
	log.Printf("隐私屏已关闭")
	return true, ""
}

// PrivacyScreenActive 返回目标机隐私屏当前是否开启。
func PrivacyScreenActive() bool {
	privacyMu.Lock()
	defer privacyMu.Unlock()
	return privacyOn
}

// startPrivacyLocked 在独立 UI 线程上创建遮罩窗并进入消息循环。
// 调用方需持有 privacyMu。
func startPrivacyLocked() error {
	type createResult struct {
		tid     uint32
		handles []win.HWND
		err     error
	}
	ch := make(chan createResult, 1)
	exited := make(chan struct{})
	go func() {
		// 窗口、消息循环必须固定在同一 OS 线程上。
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid := win.GetCurrentThreadId()
		handles, err := createPrivacyWindows()
		ch <- createResult{tid: tid, handles: handles, err: err}
		if err != nil {
			close(exited)
			return
		}
		privacyMessageLoop()
		destroyPrivacyWindows(handles)
		close(exited)
	}()
	r := <-ch
	if r.err != nil {
		return r.err
	}
	privacyTID = r.tid
	privacyHWNDs = r.handles
	privacyExited = exited
	return nil
}

// stopPrivacyLocked 结束消息循环并等待遮罩窗销毁完成。
// 调用方需持有 privacyMu。
func stopPrivacyLocked() {
	if privacyTID != 0 && procPostThreadMessageW.Find() == nil {
		_, _, _ = procPostThreadMessageW.Call(uintptr(privacyTID), uintptr(win.WM_QUIT), 0, 0)
	}
	if privacyExited != nil {
		<-privacyExited
	}
	privacyTID = 0
	privacyHWNDs = nil
	privacyExited = nil
}

// createPrivacyWindows 为每台显示器创建一块置顶黑窗；任一步失败都完整回滚。
func createPrivacyWindows() ([]win.HWND, error) {
	className, err := syscall.UTF16PtrFromString(privacyClassName)
	if err != nil {
		return nil, err
	}
	instance := win.GetModuleHandle(nil)
	wc := win.WNDCLASSEX{
		CbSize:        uint32(unsafe.Sizeof(win.WNDCLASSEX{})),
		LpfnWndProc:   privacyWndProc,
		HInstance:     instance,
		HbrBackground: win.HBRUSH(win.GetStockObject(win.BLACK_BRUSH)),
		LpszClassName: className,
	}
	// 重复开启时窗口类可能已存在（错误 1410），沿用旧类即可。
	if win.RegisterClassEx(&wc) == 0 {
		if errno, ok := syscall.GetLastError().(syscall.Errno); !ok || errno != 1410 {
			return nil, fmt.Errorf("注册隐私屏窗口类失败: %v", syscall.GetLastError())
		}
	}

	monitors := capture.Displays()
	if len(monitors) == 0 {
		monitors = []capture.Display{capture.PrimaryDisplay()}
	}
	handles := make([]win.HWND, 0, len(monitors))
	for _, m := range monitors {
		if m.Width <= 0 || m.Height <= 0 {
			continue
		}
		hwnd := win.CreateWindowEx(
			win.WS_EX_TOPMOST|win.WS_EX_TOOLWINDOW|win.WS_EX_NOACTIVATE|
				win.WS_EX_LAYERED|win.WS_EX_TRANSPARENT,
			className, className,
			win.WS_POPUP|win.WS_VISIBLE,
			int32(m.Left), int32(m.Top), int32(m.Width), int32(m.Height),
			0, 0, instance, nil,
		)
		if hwnd == 0 {
			destroyPrivacyWindows(handles)
			return nil, fmt.Errorf("创建隐私屏窗口失败: %v", syscall.GetLastError())
		}
		handles = append(handles, hwnd)
		if procSetLayeredWindowAttributes.Find() == nil {
			_, _, _ = procSetLayeredWindowAttributes.Call(uintptr(hwnd), 0, 255, lwaAlpha)
		}
		if procSetWindowDisplayAffinity.Find() != nil {
			destroyPrivacyWindows(handles)
			return nil, fmt.Errorf("当前系统不支持隐私屏（需要 Windows 10 2004 及以上）")
		}
		// 遮罩若被一起截屏，主控端也会看到黑屏，因此必须确认排除成功。
		if ok, _, callErr := procSetWindowDisplayAffinity.Call(uintptr(hwnd), wdaExcludeFromCapture); ok == 0 {
			destroyPrivacyWindows(handles)
			return nil, fmt.Errorf("当前系统不支持隐私屏（屏幕捕获无法排除遮罩窗口: %v）", callErr)
		}
		win.ShowWindow(hwnd, win.SW_SHOW)
		win.UpdateWindow(hwnd)
		// 立刻提到顶层最高位置：开启隐私屏时已存在的右键菜单等置顶窗口
		// 会压在遮罩上面，先抬一次，再由下面的定时器持续保持。
		win.SetWindowPos(hwnd, win.HWND_TOPMOST, int32(m.Left), int32(m.Top),
			int32(m.Width), int32(m.Height), win.SWP_NOACTIVATE|win.SWP_SHOWWINDOW)
		// 每 0.5 秒把遮罩重新提到最顶层：现场弹出的置顶窗口（菜单、提示框）
		// 会盖在遮罩上，只靠创建时的 TOPMOST 挡不住后来者。
		win.SetTimer(hwnd, privacyTimerID, 500, 0)
	}
	if len(handles) == 0 {
		return nil, fmt.Errorf("未找到可覆盖的显示器")
	}
	installPrivacyInputHooks()
	return handles, nil
}

// installPrivacyInputHooks 安装低级键鼠钩子，挡掉本机物理输入。
// 必须在带消息循环的隐私屏 UI 线程上调用；钩子回调只做标志位判断，不能耗时。
func installPrivacyInputHooks() {
	if procSetWindowsHookExW.Find() != nil {
		return
	}
	instance := uintptr(win.GetModuleHandle(nil))
	if h, _, _ := procSetWindowsHookExW.Call(whKeyboardLL, privacyKbdHook, instance, 0); h != 0 {
		privacyKbdHookHandle = h
	}
	if h, _, _ := procSetWindowsHookExW.Call(whMouseLL, privacyMouseHook, instance, 0); h != 0 {
		privacyMouseHookHandle = h
	}
}

// uninstallPrivacyInputHooks 卸载键鼠钩子，恢复本机输入。
func uninstallPrivacyInputHooks() {
	if privacyKbdHookHandle != 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(privacyKbdHookHandle)
		privacyKbdHookHandle = 0
	}
	if privacyMouseHookHandle != 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(privacyMouseHookHandle)
		privacyMouseHookHandle = 0
	}
}

// callNextPrivacyHook 把事件交给后续钩子；被吞掉的事件不调用。
func callNextPrivacyHook(nCode int32, wParam, lParam uintptr) uintptr {
	r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
	return r
}

// privacyKeyboardHookProc 吞掉物理键盘事件；主控端注入的按键带 INJECTED 标志，正常放行。
func privacyKeyboardHookProc(nCode int32, wParam, lParam uintptr) uintptr {
	if nCode < 0 {
		return callNextPrivacyHook(nCode, wParam, lParam)
	}
	if lParam != 0 {
		if info := (*kbdHookStruct)(unsafe.Pointer(lParam)); info.flags&llkhfInjected != 0 {
			return callNextPrivacyHook(nCode, wParam, lParam)
		}
	}
	return 1
}

// privacyMouseHookProc 同键盘钩子：只放行注入的鼠标事件。
func privacyMouseHookProc(nCode int32, wParam, lParam uintptr) uintptr {
	if nCode < 0 {
		return callNextPrivacyHook(nCode, wParam, lParam)
	}
	if lParam != 0 {
		if info := (*mouseHookStruct)(unsafe.Pointer(lParam)); info.flags&llmhfInjected != 0 {
			return callNextPrivacyHook(nCode, wParam, lParam)
		}
	}
	return 1
}

// destroyPrivacyWindows 销毁遮罩窗并注销窗口类。
func destroyPrivacyWindows(handles []win.HWND) {
	uninstallPrivacyInputHooks()
	for _, hwnd := range handles {
		if hwnd != 0 {
			win.KillTimer(hwnd, privacyTimerID)
			win.DestroyWindow(hwnd)
		}
	}
	if name, err := syscall.UTF16PtrFromString(privacyClassName); err == nil {
		win.UnregisterClass(name)
	}
}

// privacyMessageLoop 该线程的消息循环，收到 WM_QUIT 后返回。
func privacyMessageLoop() {
	var msg win.MSG
	for {
		ret := win.GetMessage(&msg, 0, 0, 0)
		if ret == 0 || ret == -1 {
			return
		}
		win.TranslateMessage(&msg)
		win.DispatchMessage(&msg)
	}
}

// privacyWindowProc 遮罩窗过程：整窗铺黑，居中绘制提示文字。
func privacyWindowProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case win.WM_PAINT:
		paintPrivacyWindow(hwnd)
		return 0
	case win.WM_TIMER:
		// 重新置顶，压住会话期间后弹出的菜单/提示框等置顶窗口。
		win.SetWindowPos(hwnd, win.HWND_TOPMOST, 0, 0, 0, 0,
			win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOACTIVATE)
		return 0
	case win.WM_CLOSE:
		win.DestroyWindow(hwnd)
		return 0
	}
	return win.DefWindowProc(hwnd, msg, wParam, lParam)
}

// paintPrivacyWindow 用黑色填充客户区并绘制居中提示。
func paintPrivacyWindow(hwnd win.HWND) {
	var ps win.PAINTSTRUCT
	hdc := win.BeginPaint(hwnd, &ps)
	if hdc == 0 {
		return
	}
	defer win.EndPaint(hwnd, &ps)
	var rc win.RECT
	if !win.GetClientRect(hwnd, &rc) {
		return
	}
	width, height := rc.Right-rc.Left, rc.Bottom-rc.Top
	if width <= 0 || height <= 0 {
		return
	}
	// 黑底直接整窗填充：分层窗不依赖窗口类背景刷，避免擦除闪烁。
	if procCreateSolidBrush.Find() == nil && procFillRect.Find() == nil {
		if brush, _, _ := procCreateSolidBrush.Call(uintptr(win.RGB(0, 0, 0))); brush != 0 {
			fill := rc
			_, _, _ = procFillRect.Call(uintptr(hdc), uintptr(unsafe.Pointer(&fill)), brush)
			win.DeleteObject(win.HGDIOBJ(brush))
		}
	}

	fontHeight := height / 24
	if fontHeight < 18 {
		fontHeight = 18
	}
	if fontHeight > 64 {
		fontHeight = 64
	}
	face := win.LOGFONT{
		LfHeight:  int32(fontHeight),
		LfWeight:  win.FW_NORMAL,
		LfCharSet: win.DEFAULT_CHARSET,
		LfQuality: win.CLEARTYPE_QUALITY,
	}
	copy(face.LfFaceName[:], syscall.StringToUTF16("Microsoft YaHei"))
	font := win.CreateFontIndirect(&face)
	var old win.HGDIOBJ
	if font != 0 {
		old = win.SelectObject(hdc, win.HGDIOBJ(font))
		defer func() {
			if old != 0 {
				win.SelectObject(hdc, old)
			}
			win.DeleteObject(win.HGDIOBJ(font))
		}()
	}
	win.SetBkMode(hdc, win.TRANSPARENT)
	win.SetTextColor(hdc, win.RGB(0xF0, 0xF0, 0xF0))
	title := syscall.StringToUTF16("FarDesk 隐私屏已开启")
	titleRect := rc
	titleRect.Top = rc.Top + height/2 - fontHeight
	titleRect.Bottom = rc.Top + height/2 + fontHeight/2
	drawPrivacyText(hdc, title, &titleRect)

	if hintHeight := fontHeight * 2 / 5; hintHeight >= 12 {
		hintFace := face
		hintFace.LfHeight = int32(hintHeight)
		hintFont := win.CreateFontIndirect(&hintFace)
		if hintFont != 0 {
			if old != 0 {
				win.SelectObject(hdc, win.HGDIOBJ(hintFont))
			}
			defer win.DeleteObject(win.HGDIOBJ(hintFont))
			win.SetTextColor(hdc, win.RGB(0xA0, 0xA0, 0xA0))
			hint := syscall.StringToUTF16("远程会话进行中，本机屏幕内容已隐藏，键鼠已锁定")
			hintRect := rc
			hintRect.Top = rc.Top + height/2 + fontHeight
			hintRect.Bottom = hintRect.Top + fontHeight
			drawPrivacyText(hdc, hint, &hintRect)
		}
	}
}

// drawPrivacyText 在矩形内居中绘制单行文本。
func drawPrivacyText(hdc win.HDC, text []uint16, rc *win.RECT) {
	if len(text) == 0 {
		return
	}
	win.DrawTextEx(hdc, &text[0], int32(len(text)-1), rc,
		win.DT_CENTER|win.DT_VCENTER|win.DT_SINGLELINE|win.DT_NOPREFIX, nil)
}
