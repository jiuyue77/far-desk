//go:build windows

// Package capture 提供 Windows 屏幕采集。M1 使用 GDI BitBlt（Win7+ 通用），
// 后续 M5 增加 DXGI Desktop Duplication。
package capture

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	srcCopy      = 0x00CC0020
	dibRGBColors = 0
	smCXScreen   = 0
	smCYScreen   = 1
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	procGetDC               = user32.NewProc("GetDC")
	procReleaseDC           = user32.NewProc("ReleaseDC")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procSetProcessDPIAware  = user32.NewProc("SetProcessDPIAware")
	procEnumDisplaySettings = user32.NewProc("EnumDisplaySettingsW")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procBitBlt             = gdi32.NewProc("BitBlt")
)

type bitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

// Frame 一帧屏幕图像，Pix 为 RGBA 顺序（A 恒为 255），行优先、自上而下
type Frame struct {
	Width  int
	Height int
	Stride int
	Pix    []byte
}

// Capturer GDI 屏幕采集器：BitBlt 到 DIB 段，直接读写像素内存。
type Capturer struct {
	screenDC windows.Handle
	memDC    windows.Handle
	dib      windows.Handle
	oldDIB   windows.Handle

	target Display
	w, h   int
	pix    []byte
	frame  Frame
}

// InitDPI 声明进程 DPI 感知，保证按物理像素采集
func InitDPI() {
	_, _, _ = procSetProcessDPIAware.Call()
}

// New 创建屏幕采集器，target 为要采集的显示器（尺寸非法时采主屏）。
func New(target Display) (*Capturer, error) {
	InitDPI()
	screenDC, _, err := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, fmt.Errorf("GetDC 失败: %v", err)
	}
	memDC, _, err := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		_, _, _ = procReleaseDC.Call(0, screenDC)
		return nil, fmt.Errorf("CreateCompatibleDC 失败: %v", err)
	}
	c := &Capturer{screenDC: windows.Handle(screenDC), memDC: windows.Handle(memDC), target: target}
	if err := c.ensureSurface(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// ensureSurface 屏幕尺寸变化时重建 DIB 段。
// 用 DIB 段直接读写像素，避免 GetDIBits 在部分显示驱动（RDP / 虚拟显示）上
// 返回 0 行的问题；行序为自下而上，采集后统一翻转。
func (c *Capturer) ensureSurface() error {
	w, h := c.target.Width, c.target.Height
	if w <= 0 || h <= 0 {
		w = int(screenMetric(smCXScreen))
		h = int(screenMetric(smCYScreen))
	}
	if w <= 0 || h <= 0 {
		return fmt.Errorf("获取屏幕尺寸失败: %dx%d", w, h)
	}
	if w == c.w && h == c.h && c.dib != 0 {
		return nil
	}
	if c.dib != 0 {
		_, _, _ = procSelectObject.Call(uintptr(c.memDC), uintptr(c.oldDIB))
		_, _, _ = procDeleteObject.Call(uintptr(c.dib))
		c.dib = 0
	}
	bi := bitmapInfoHeader{
		biSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		biWidth:       int32(w),
		biHeight:      -int32(h), // 负值 = 自顶向下 DIB，内存行序与屏幕一致
		biPlanes:      1,
		biBitCount:    32,
		biCompression: 0, // BI_RGB
	}
	var bits unsafe.Pointer
	dib, _, err := procCreateDIBSection.Call(
		uintptr(c.screenDC),
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&bits)),
		0, 0,
	)
	if dib == 0 || bits == nil {
		return fmt.Errorf("CreateDIBSection 失败: %v", err)
	}
	old, _, _ := procSelectObject.Call(uintptr(c.memDC), dib)
	c.dib = windows.Handle(dib)
	c.oldDIB = windows.Handle(old)
	c.w, c.h = w, h
	c.pix = unsafe.Slice((*byte)(bits), w*h*4)
	c.frame = Frame{Width: w, Height: h, Stride: w * 4, Pix: c.pix}
	return nil
}

// Capture 采集目标显示器的画面。GetDC(NULL) 的坐标覆盖整个虚拟桌面，
// 多显示器下用显示器矩形的左上角作为 BitBlt 源点即可取到非主屏内容。
func (c *Capturer) Capture() (*Frame, error) {
	if err := c.ensureSurface(); err != nil {
		return nil, err
	}
	ret, _, err := procBitBlt.Call(
		uintptr(c.memDC), 0, 0, uintptr(c.w), uintptr(c.h),
		uintptr(c.screenDC), uintptr(c.target.Left), uintptr(c.target.Top), srcCopy,
	)
	if ret == 0 {
		return nil, fmt.Errorf("BitBlt 失败: %v", err)
	}
	// BGRA → RGBA 并补齐 alpha。按 32 位整字交换通道，避免逐字节循环拖慢帧率。
	pix := c.pix
	for i := 0; i+3 < len(pix); i += 4 {
		v := *(*uint32)(unsafe.Pointer(&pix[i]))
		v = (v & 0xff00ff00) | ((v & 0x00ff0000) >> 16) | ((v & 0x000000ff) << 16) | 0xff000000
		*(*uint32)(unsafe.Pointer(&pix[i])) = v
	}
	return &c.frame, nil
}

// Close 释放 GDI 资源
func (c *Capturer) Close() error {
	if c.dib != 0 {
		_, _, _ = procSelectObject.Call(uintptr(c.memDC), uintptr(c.oldDIB))
		_, _, _ = procDeleteObject.Call(uintptr(c.dib))
		c.dib = 0
	}
	if c.memDC != 0 {
		_, _, _ = procDeleteDC.Call(uintptr(c.memDC))
		c.memDC = 0
	}
	if c.screenDC != 0 {
		_, _, _ = procReleaseDC.Call(0, uintptr(c.screenDC))
		c.screenDC = 0
	}
	return nil
}

func screenMetric(index int) int32 {
	v, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int32(v)
}

// ScreenSize 返回主屏物理分辨率
func ScreenSize() (int, int) {
	InitDPI()
	return int(screenMetric(smCXScreen)), int(screenMetric(smCYScreen))
}

// devModeW 只声明显示设备需要的 DEVMODE 字段（不含 dmDriverExtra 私有区）
type devModeW struct {
	dmDeviceName         [32]uint16
	dmSpecVersion        uint16
	dmDriverVersion      uint16
	dmSize               uint16
	dmDriverExtra        uint16
	dmFields             uint32
	dmPositionX          int32
	dmPositionY          int32
	dmDisplayOrientation uint32
	dmDisplayFixedOutput uint32
	dmColor              int16
	dmDuplex             int16
	dmYResolution        int16
	dmTTOption           int16
	dmCollate            int16
	dmFormName           [32]uint16
	dmLogPixels          uint16
	dmBitsPerPel         uint32
	dmPelsWidth          uint32
	dmPelsHeight         uint32
	dmDisplayFlags       uint32
	dmDisplayFrequency   uint32
	dmICMMethod          uint32
	dmICMIntent          uint32
	dmMediaType          uint32
	dmDitherType         uint32
	dmReserved1          uint32
	dmReserved2          uint32
	dmPanningWidth       uint32
	dmPanningHeight      uint32
}

// DisplayOrientation 返回主屏软件旋转角度（0/90/180/270）。
// 非 0 表示显示器被旋转，此时 GDI BitBlt 需要逐像素旋转，采集会明显变慢。
func DisplayOrientation() int {
	dm := devModeW{dmSize: uint16(unsafe.Sizeof(devModeW{}))}
	ret, _, _ := procEnumDisplaySettings.Call(0, 0xFFFFFFFF, uintptr(unsafe.Pointer(&dm)))
	if ret == 0 {
		return 0
	}
	return int(dm.dmDisplayOrientation) * 90
}
