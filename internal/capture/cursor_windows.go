//go:build windows

package capture

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cursorShowing = 0x0001
)

type cursorPoint struct {
	x, y int32
}

type cursorInfo struct {
	cbSize  uint32
	flags   uint32
	hCursor windows.Handle
	pt      cursorPoint
}

var (
	procGetCursorInfo = user32.NewProc("GetCursorInfo")
	procGetCursorPos  = user32.NewProc("GetCursorPos")
)

// Cursor 返回光标在主屏中的位置与是否可见。
// 主控端据此在本地绘制光标，避免光标烧进画面。
func Cursor() (x, y int, visible bool) {
	ci := cursorInfo{cbSize: uint32(unsafe.Sizeof(cursorInfo{}))}
	if r, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return 0, 0, false
	}
	x, y = int(ci.pt.x), int(ci.pt.y)
	visible = ci.flags&cursorShowing != 0
	w, h := ScreenSize()
	if x < 0 || y < 0 || x >= w || y >= h {
		visible = false
	}
	return x, y, visible
}
