//go:build windows

// Package input 通过 SendInput 向本机注入鼠标键盘事件（agent 端使用）。
package input

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove        = 0x0001
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseWheelFlag   = 0x0800
	mouseVirtualDesk = 0x4000
	mouseAbsolute    = 0x8000

	keyExtended = 0x0001
	keyUp       = 0x0002

	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCVirtualScreen  = 78
	smCYVirtualScreen = 79

	// 鼠标按键编号（与协议一致）
	ButtonLeft   = 0
	ButtonRight  = 1
	ButtonMiddle = 2
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")

	procSendInput       = user32.NewProc("SendInput")
	procGetSystemMetric = user32.NewProc("GetSystemMetrics")
	procMapVirtualKey   = user32.NewProc("MapVirtualKeyW")

	sasDLL    = windows.NewLazySystemDLL("sas.dll")
	procSASFn = sasDLL.NewProc("SendSAS")

	heldMu      sync.Mutex
	heldKeys    = map[uint16]bool{}
	heldButtons = map[int]bool{}

	// 最近一次成功注入的鼠标位置（图像坐标），用于区分「注入回显」与「本机用户操作」。
	lastMu    sync.Mutex
	lastX     int
	lastY     int
	lastValid bool
)

// LastMove 返回最近一次成功注入的鼠标位置（会话图像坐标）。
// 目标机光标停在它附近说明这次移动是本机注入的回显，而不是目标机本地有人动了鼠标。
func LastMove() (x, y int, ok bool) {
	lastMu.Lock()
	defer lastMu.Unlock()
	return lastX, lastY, lastValid
}

// SendSAS 触发 Ctrl+Alt+Del。调用无返回值，目标机策略 SoftwareSASGeneration
// 禁止软件 SAS 时不会有任何效果，由调用方在日志中记录。
func SendSAS() {
	if err := procSASFn.Find(); err != nil {
		return
	}
	_, _, _ = procSASFn.Call(1)
}

type mouseInput struct {
	dx, dy      int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type keybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

// input 对应 Win32 INPUT 结构。
// 布局随架构变化（386 为 28 字节、amd64 为 40 字节），这里用常量表达式推导，
// 保证 SendInput 的 cbSize 与系统一致，避免 32 位 agent 注入失败。
type input struct {
	typ   uint32
	_     [unsafe.Alignof(uintptr(0)) - 4]byte
	union [unsafe.Sizeof(mouseInput{})]byte
}

// Monitor 采集目标显示器在虚拟桌面中的矩形。
type Monitor struct {
	Left   int
	Top    int
	Width  int
	Height int
}

// MouseMove 把目标显示器内的图像坐标 (x,y) 映射到虚拟桌面的绝对坐标并移动鼠标。
// imgW/imgH 为采集帧尺寸（缩放后的图像像素）。
func MouseMove(x, y, imgW, imgH int, m Monitor) error {
	vx, vy, vw, vh := virtualScreen()
	if vw <= 1 || vh <= 1 || imgW <= 0 || imgH <= 0 || m.Width <= 0 || m.Height <= 0 {
		return fmt.Errorf("屏幕尺寸非法: 虚拟 %dx%d, 图像 %dx%d, 显示器 %dx%d", vw, vh, imgW, imgH, m.Width, m.Height)
	}
	nx := absCoord(x, imgW, m.Left, m.Width, vx, vw)
	ny := absCoord(y, imgH, m.Top, m.Height, vy, vh)

	in := input{typ: inputMouse}
	mi := (*mouseInput)(unsafe.Pointer(&in.union[0]))
	*mi = mouseInput{
		dx:      nx,
		dy:      ny,
		dwFlags: mouseMove | mouseAbsolute | mouseVirtualDesk,
	}
	if err := send(&in); err != nil {
		return err
	}
	lastMu.Lock()
	lastX, lastY, lastValid = x, y, true
	lastMu.Unlock()
	return nil
}

// MouseButton 先移动再按下/抬起鼠标按键。
func MouseButton(button int, down bool, x, y, imgW, imgH int, m Monitor) error {
	if err := MouseMove(x, y, imgW, imgH, m); err != nil {
		return err
	}
	var flag uint32
	switch button {
	case ButtonLeft:
		if down {
			flag = mouseLeftDown
		} else {
			flag = mouseLeftUp
		}
	case ButtonRight:
		if down {
			flag = mouseRightDown
		} else {
			flag = mouseRightUp
		}
	case ButtonMiddle:
		if down {
			flag = mouseMiddleDown
		} else {
			flag = mouseMiddleUp
		}
	default:
		return fmt.Errorf("未知鼠标按键: %d", button)
	}
	in := input{typ: inputMouse}
	mi := (*mouseInput)(unsafe.Pointer(&in.union[0]))
	*mi = mouseInput{dwFlags: flag}
	heldMu.Lock()
	defer heldMu.Unlock()
	if err := send(&in); err != nil {
		return err
	}
	if down {
		heldButtons[button] = true
	} else {
		delete(heldButtons, button)
	}
	return nil
}

// MouseWheel 发送滚轮事件，delta 为 WHEEL_DELTA 的整数倍（正数向上）。
func MouseWheel(delta, x, y, imgW, imgH int, m Monitor) error {
	if err := MouseMove(x, y, imgW, imgH, m); err != nil {
		return err
	}
	in := input{typ: inputMouse}
	mi := (*mouseInput)(unsafe.Pointer(&in.union[0]))
	*mi = mouseInput{mouseData: uint32(int32(delta)), dwFlags: mouseWheelFlag}
	return send(&in)
}

// Key 注入一次键盘事件。vk 为 Windows 虚拟键码。
//
// 同时填写 wVk 与 wScan 而不加 KEYEVENTF_SCANCODE：这样既保留完整的扫描码
// （游戏/底层键盘钩子需要），又走虚拟键码路径，Win 组合键（如 Win+L）等
// 系统热键才能被识别。
func Key(vk uint16, down, extended bool) error {
	scan, _, _ := procMapVirtualKey.Call(uintptr(vk), 0)
	flags := uint32(0)
	if extended {
		flags |= keyExtended
	}
	if !down {
		flags |= keyUp
	}
	in := input{typ: inputKeyboard}
	ki := (*keybdInput)(unsafe.Pointer(&in.union[0]))
	*ki = keybdInput{wVk: vk, wScan: uint16(scan), dwFlags: flags}
	heldMu.Lock()
	defer heldMu.Unlock()
	if err := send(&in); err != nil {
		return err
	}
	if down {
		heldKeys[vk] = extended
	} else {
		delete(heldKeys, vk)
	}
	return nil
}

// ReleaseAll balances injected key/button downs if a release frame was lost or
// the connection/permission ended while the remote user was holding input.
func ReleaseAll() error {
	heldMu.Lock()
	defer heldMu.Unlock()

	batch := releaseInputs(heldKeys, heldButtons)
	if len(batch) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(
		uintptr(len(batch)),
		uintptr(unsafe.Pointer(&batch[0])),
		unsafe.Sizeof(batch[0]),
	)
	if n != uintptr(len(batch)) {
		return fmt.Errorf("释放注入输入失败（已处理 %d/%d 项）: %v", n, len(batch), err)
	}
	heldKeys = make(map[uint16]bool)
	heldButtons = make(map[int]bool)
	return nil
}

func releaseInputs(keys map[uint16]bool, buttons map[int]bool) []input {
	batch := make([]input, 0, len(keys)+len(buttons))
	for vk, extended := range keys {
		flags := uint32(keyUp)
		if extended {
			flags |= keyExtended
		}
		item := input{typ: inputKeyboard}
		ki := (*keybdInput)(unsafe.Pointer(&item.union[0]))
		ki.wVk = vk
		ki.dwFlags = flags
		batch = append(batch, item)
	}
	for button := range buttons {
		var flag uint32
		switch button {
		case ButtonLeft:
			flag = mouseLeftUp
		case ButtonRight:
			flag = mouseRightUp
		case ButtonMiddle:
			flag = mouseMiddleUp
		}
		if flag == 0 {
			continue
		}
		item := input{typ: inputMouse}
		mi := (*mouseInput)(unsafe.Pointer(&item.union[0]))
		mi.dwFlags = flag
		batch = append(batch, item)
	}
	return batch
}

func send(in *input) error {
	n, _, err := procSendInput.Call(1, uintptr(unsafe.Pointer(in)), unsafe.Sizeof(*in))
	if n != 1 {
		return fmt.Errorf("SendInput 失败: %v", err)
	}
	return nil
}

func virtualScreen() (x, y, w, h int) {
	return metric(smXVirtualScreen), metric(smYVirtualScreen), metric(smCVirtualScreen), metric(smCYVirtualScreen)
}

func metric(index int) int {
	v, _, _ := procGetSystemMetric.Call(uintptr(index))
	return int(int32(v))
}

// absCoord 把显示器内的图像坐标映射为虚拟桌面的 0~65535 绝对坐标。
// origin/span 为目标显示器在虚拟桌面中的左上角与尺寸，virtualOrigin/virtualTotal
// 为整个虚拟桌面的左上角与尺寸。
func absCoord(v, size, origin, span, virtualOrigin, virtualTotal int) int32 {
	if v < 0 {
		v = 0
	}
	if v > size-1 {
		v = size - 1
	}
	if size <= 1 || span <= 0 || virtualTotal <= 1 {
		return 0
	}
	screen := int64(origin) + int64(v)*(int64(span)-1)/int64(size-1)
	abs := (screen - int64(virtualOrigin)) * 65535 / int64(virtualTotal-1)
	if abs < 0 {
		return 0
	}
	if abs > 65535 {
		return 65535
	}
	return int32(abs)
}
