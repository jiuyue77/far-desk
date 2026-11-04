//go:build windows

package ui

import (
	"syscall"

	"github.com/lxn/walk"
)

const rtGroupIcon = 14

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procGetModuleHandleW   = kernel32.NewProc("GetModuleHandleW")
	procEnumResourceNamesW = kernel32.NewProc("EnumResourceNamesW")
)

// findIconResID 返回当前 exe 内嵌的第一个图标组资源 id，未找到返回 0。
//
// 图标与 manifest 由 rsrc 写进同一个 syso，两者的资源 id 由生成顺序决定
// （manifest 固定占 1，图标组随后），因此这里直接枚举而不是写死 id。
func findIconResID() int {
	h, _, _ := procGetModuleHandleW.Call(0)
	if h == 0 {
		return 0
	}
	found := 0
	cb := syscall.NewCallback(func(_, _, name, _ uintptr) uintptr {
		// 整数型资源名直接是 id 值，字符串型资源名才是指针。
		if name <= 0xFFFF {
			found = int(name)
		}
		return 0 // 返回 FALSE 结束枚举
	})
	procEnumResourceNamesW.Call(h, rtGroupIcon, cb, 0)
	return found
}

// appIcon 从 exe 内嵌资源创建窗口/任务栏图标，失败时返回 nil（沿用系统默认图标）。
func appIcon() *walk.Icon {
	id := findIconResID()
	if id == 0 {
		return nil
	}
	ic, err := walk.NewIconFromResourceId(id)
	if err != nil {
		return nil
	}
	return ic
}
