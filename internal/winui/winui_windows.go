//go:build windows

// Package winui 封装 Windows 深色模式相关的非公开 Win32 调用：
// 窗口标题栏、菜单、滚动条与原生控件主题。失败时静默降级到系统默认外观。
package winui

import (
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	// PreferredAppMode 的取值（uxtheme.dll 序号 135）
	appModeDefault    = 0
	appModeAllowDark  = 1
	appModeForceDark  = 2
	appModeForceLight = 3
)

var (
	uxtheme             = windows.NewLazySystemDLL("uxtheme.dll")
	dwmapi              = windows.NewLazySystemDLL("dwmapi.dll")
	procDwmSetAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
	procSetWindowTheme  = uxtheme.NewProc("SetWindowTheme")

	preferredModeOnce sync.Once
	preferredModeProc uintptr
	flushMenuProc     uintptr
	// 序号 133：AllowDarkModeForWindow，窗口的菜单栏/非客户区跟随深色。
	allowDarkProc uintptr

	themeMu   sync.Mutex
	themeDark bool
	// 回调只创建一次：syscall.NewCallback 分配的内存不会回收。
	themeChildCallback = syscall.NewCallback(themeChild)
)

// SystemPrefersDark 读取「应用使用浅色主题」注册表项，缺省按浅色处理。
func SystemPrefersDark() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false
	}
	return v == 0
}

// SetAppDarkMode 设置进程级应用主题：深色时菜单、下拉与系统控件一起变深。
// Windows 10 1809 之前没有该接口，调用失败时保持系统默认。
func SetAppDarkMode(dark bool) {
	preferredModeOnce.Do(func() {
		preferredModeProc = ordinalProc("uxtheme.dll", 135)
		flushMenuProc = ordinalProc("uxtheme.dll", 136)
		allowDarkProc = ordinalProc("uxtheme.dll", 133)
	})
	if preferredModeProc != 0 {
		mode := uintptr(appModeForceLight)
		if dark {
			mode = appModeForceDark
		}
		_, _, _ = syscall.Syscall(preferredModeProc, 1, mode, 0, 0)
	}
	if flushMenuProc != 0 {
		_, _, _ = syscall.Syscall(flushMenuProc, 0, 0, 0, 0)
	}
}

// DarkFrame 让窗口标题栏跟随深/浅色（Win10 1809+ 用属性 20，旧版本回退 19）。
func DarkFrame(hwnd uintptr, dark bool) {
	if hwnd == 0 || procDwmSetAttribute.Find() != nil {
		return
	}
	v := int32(0)
	if dark {
		v = 1
	}
	for _, attr := range []uintptr{20, 19} {
		r, _, _ := procDwmSetAttribute.Call(hwnd, attr, uintptr(unsafe.Pointer(&v)), 4)
		if r == 0 {
			return
		}
	}
}

// ApplyTheme 把窗口及其全部子控件的原生主题切到深色/浅色，
// 覆盖滚动条、列表表头、树控件等自行绘制的系统部件。
func ApplyTheme(hwnd uintptr, dark bool) {
	if hwnd == 0 || !windows.IsWindow(windows.HWND(hwnd)) {
		return
	}
	setTheme(hwnd, dark)
	themeMu.Lock()
	themeDark = dark
	themeMu.Unlock()
	windows.EnumChildWindows(windows.HWND(hwnd), themeChildCallback, nil)
}

func themeChild(hwnd windows.HWND, _ uintptr) uintptr {
	themeMu.Lock()
	dark := themeDark
	themeMu.Unlock()
	setTheme(uintptr(hwnd), dark)
	return 1
}

func setTheme(hwnd uintptr, dark bool) {
	if hwnd == 0 || procSetWindowTheme.Find() != nil {
		return
	}
	// 菜单栏由窗口非客户区绘制，不调用该接口时即使进程强制深色也仍是浅色。
	if allowDarkProc != 0 {
		v := uintptr(0)
		if dark {
			v = 1
		}
		_, _, _ = syscall.Syscall(allowDarkProc, 2, hwnd, v, 0)
	}
	name := "Explorer"
	if dark {
		name = "DarkMode_Explorer"
	}
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return
	}
	_, _, _ = procSetWindowTheme.Call(hwnd, uintptr(unsafe.Pointer(p)), 0)
}

// ordinalProc 解析 DLL 中的序号导出函数。
func ordinalProc(dll string, ordinal uintptr) uintptr {
	l := windows.NewLazySystemDLL(dll)
	if err := l.Load(); err != nil {
		return 0
	}
	name, err := windows.UTF16PtrFromString(dll)
	if err != nil {
		return 0
	}
	var h windows.Handle
	if err := windows.GetModuleHandleEx(0, name, &h); err != nil {
		return 0
	}
	p, err := windows.GetProcAddressByOrdinal(h, ordinal)
	if err != nil {
		return 0
	}
	return p
}
