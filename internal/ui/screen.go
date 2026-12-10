//go:build windows

package ui

import (
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
)

var procSystemParametersInfoW = syscall.NewLazyDLL("user32.dll").NewProc("SystemParametersInfoW")

type workAreaRect struct {
	Left, Top, Right, Bottom int32
}

// fitDialogSize 把对话框期望尺寸收缩到当前显示器工作区内（换算为 96 DPI 逻辑尺寸），
// 避免 1366×768 / 高缩放等小屏下对话框超出屏幕底部。
func fitDialogSize(dlg *walk.Dialog, width, height int) (int, int) {
	const spiGetWorkArea = 0x0030
	var r workAreaRect
	ret, _, _ := procSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&r)), 0)
	if ret == 0 {
		return width, height
	}
	w, h := int(r.Right-r.Left), int(r.Bottom-r.Top)
	if w <= 0 || h <= 0 {
		return width, height
	}
	dpi := dlg.DPI()
	if dpi <= 0 {
		dpi = 96
	}
	maxW := walk.IntTo96DPI(w, dpi) - 48
	maxH := walk.IntTo96DPI(h, dpi) - 96 // 预留标题栏与边距
	if maxW < 360 {
		maxW = 360
	}
	if maxH < 260 {
		maxH = 260
	}
	if width > maxW {
		width = maxW
	}
	if height > maxH {
		height = maxH
	}
	return width, height
}
