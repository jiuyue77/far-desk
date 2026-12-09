//go:build windows

package capture

import (
	"sort"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const monitorInfoPrimary = 0x00000001

var (
	procEnumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW     = user32.NewProc("GetMonitorInfoW")
)

type displayRect struct {
	Left, Top, Right, Bottom int32
}

type monitorInfoEx struct {
	cbSize    uint32
	rcMonitor displayRect
	rcWork    displayRect
	dwFlags   uint32
	szDevice  [32]uint16
}

// Display 一台显示器：虚拟桌面坐标与物理像素尺寸，主显示器不一定位于 (0,0)。
type Display struct {
	Index   int
	Left    int
	Top     int
	Width   int
	Height  int
	Primary bool
	Name    string
}

// Displays 枚举所有显示器，主显示器排在第一位，其余按位置排序，
// 保证同一台机器多次枚举得到稳定的序号。
func Displays() []Display {
	InitDPI()
	var out []Display
	cb := syscall.NewCallback(func(h uintptr, hdc uintptr, rc *displayRect, lparam uintptr) uintptr {
		mi := monitorInfoEx{cbSize: uint32(unsafe.Sizeof(monitorInfoEx{}))}
		if ok, _, _ := procGetMonitorInfoW.Call(h, uintptr(unsafe.Pointer(&mi))); ok == 0 {
			return 1
		}
		out = append(out, Display{
			Left:    int(mi.rcMonitor.Left),
			Top:     int(mi.rcMonitor.Top),
			Width:   int(mi.rcMonitor.Right - mi.rcMonitor.Left),
			Height:  int(mi.rcMonitor.Bottom - mi.rcMonitor.Top),
			Primary: mi.dwFlags&monitorInfoPrimary != 0,
			Name:    windows.UTF16ToString(mi.szDevice[:]),
		})
		return 1
	})
	_, _, _ = procEnumDisplayMonitors.Call(0, 0, cb, 0)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Primary != out[j].Primary {
			return out[i].Primary
		}
		if out[i].Top != out[j].Top {
			return out[i].Top < out[j].Top
		}
		return out[i].Left < out[j].Left
	})
	for i := range out {
		out[i].Index = i
	}
	return out
}

// PrimaryDisplay 返回主显示器；枚举失败时用主屏分辨率兜底。
func PrimaryDisplay() Display {
	list := Displays()
	for _, d := range list {
		if d.Primary {
			return d
		}
	}
	if len(list) > 0 {
		return list[0]
	}
	w, h := ScreenSize()
	return Display{Width: w, Height: h, Primary: true}
}

// FindDisplay 按序号取显示器，序号非法时返回主显示器。
func FindDisplay(index int) Display {
	list := Displays()
	if index >= 0 && index < len(list) {
		return list[index]
	}
	for _, d := range list {
		if d.Primary {
			return d
		}
	}
	if len(list) > 0 {
		return list[0]
	}
	return PrimaryDisplay()
}

// SameRect 判断两个显示器的桌面矩形是否一致（显示器拔插后序号可能不变但尺寸会变）。
func SameRect(a, b Display) bool {
	return a.Left == b.Left && a.Top == b.Top && a.Width == b.Width && a.Height == b.Height
}
