//go:build windows

// Package input 通过 SendInput 向本机注入鼠标键盘事件（agent 端使用）。
package input

import (
	"fmt"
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
	keyScancode = 0x0008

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
)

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

// MouseMove 把图像坐标 (x,y) 映射到虚拟桌面的绝对坐标并移动鼠标。
// imgW/imgH 为采集帧尺寸（主屏物理像素）。
func MouseMove(x, y, imgW, imgH int) error {
	vx, vy, vw, vh := virtualScreen()
	if vw <= 1 || vh <= 1 || imgW <= 0 || imgH <= 0 {
		return fmt.Errorf("屏幕尺寸非法: 虚拟 %dx%d, 图像 %dx%d", vw, vh, imgW, imgH)
	}
	nx := absCoord(x, imgW, vx, vw)
	ny := absCoord(y, imgH, vy, vh)

	in := input{typ: inputMouse}
	mi := (*mouseInput)(unsafe.Pointer(&in.union[0]))
	*mi = mouseInput{
		dx:      nx,
		dy:      ny,
		dwFlags: mouseMove | mouseAbsolute | mouseVirtualDesk,
	}
	return send(&in)
}

// MouseButton 先移动再按下/抬起鼠标按键。
func MouseButton(button int, down bool, x, y, imgW, imgH int) error {
	if err := MouseMove(x, y, imgW, imgH); err != nil {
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
	return send(&in)
}

// MouseWheel 发送滚轮事件，delta 为 WHEEL_DELTA 的整数倍（正数向上）。
func MouseWheel(delta, x, y, imgW, imgH int) error {
	if err := MouseMove(x, y, imgW, imgH); err != nil {
		return err
	}
	in := input{typ: inputMouse}
	mi := (*mouseInput)(unsafe.Pointer(&in.union[0]))
	*mi = mouseInput{mouseData: uint32(int32(delta)), dwFlags: mouseWheelFlag}
	return send(&in)
}

// Key 注入一次键盘事件。vk 为 Windows 虚拟键码；
// 优先使用 scancode 注入，兼容游戏与远程软件习惯。
func Key(vk uint16, down, extended bool) error {
	scan, _, _ := procMapVirtualKey.Call(uintptr(vk), 0)
	if scan == 0 {
		return fmt.Errorf("虚拟键码无对应扫描码: 0x%02X", vk)
	}
	flags := uint32(keyScancode)
	if extended {
		flags |= keyExtended
	}
	if !down {
		flags |= keyUp
	}
	in := input{typ: inputKeyboard}
	ki := (*keybdInput)(unsafe.Pointer(&in.union[0]))
	*ki = keybdInput{wScan: uint16(scan), dwFlags: flags}
	return send(&in)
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

// absCoord 把主屏图像坐标映射为虚拟桌面的 0~65535 绝对坐标。
func absCoord(v, size, origin, total int) int32 {
	if v < 0 {
		v = 0
	}
	if v > size-1 {
		v = size - 1
	}
	if total <= 1 {
		return 0
	}
	return int32(int64(v-origin) * 65535 / int64(total-1))
}
