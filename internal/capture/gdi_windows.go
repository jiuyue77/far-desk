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

	procGetDC              = user32.NewProc("GetDC")
	procReleaseDC          = user32.NewProc("ReleaseDC")
	procGetSystemMetrics   = user32.NewProc("GetSystemMetrics")
	procSetProcessDPIAware = user32.NewProc("SetProcessDPIAware")

	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procBitBlt                 = gdi32.NewProc("BitBlt")
	procGetDIBits              = gdi32.NewProc("GetDIBits")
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

// Capturer GDI 屏幕采集器
type Capturer struct {
	screenDC  windows.Handle
	memDC     windows.Handle
	bitmap    windows.Handle
	oldBitmap windows.Handle

	w, h  int
	buf   []byte
	frame Frame
}

// InitDPI 声明进程 DPI 感知，保证按物理像素采集
func InitDPI() {
	_, _, _ = procSetProcessDPIAware.Call()
}

// New 创建屏幕采集器
func New() (*Capturer, error) {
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
	c := &Capturer{screenDC: windows.Handle(screenDC), memDC: windows.Handle(memDC)}
	if err := c.ensureSurface(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// ensureSurface 屏幕尺寸变化时重建位图与缓冲区
func (c *Capturer) ensureSurface() error {
	w := int(screenMetric(smCXScreen))
	h := int(screenMetric(smCYScreen))
	if w <= 0 || h <= 0 {
		return fmt.Errorf("获取屏幕尺寸失败: %dx%d", w, h)
	}
	if w == c.w && h == c.h && c.bitmap != 0 {
		return nil
	}
	if c.bitmap != 0 {
		_, _, _ = procSelectObject.Call(uintptr(c.memDC), uintptr(c.oldBitmap))
		_, _, _ = procDeleteObject.Call(uintptr(c.bitmap))
		c.bitmap = 0
	}
	bitmap, _, err := procCreateCompatibleBitmap.Call(uintptr(c.screenDC), uintptr(w), uintptr(h))
	if bitmap == 0 {
		return fmt.Errorf("CreateCompatibleBitmap 失败: %v", err)
	}
	old, _, _ := procSelectObject.Call(uintptr(c.memDC), bitmap)
	c.bitmap = windows.Handle(bitmap)
	c.oldBitmap = windows.Handle(old)
	c.w, c.h = w, h
	c.buf = make([]byte, w*h*4)
	c.frame = Frame{Width: w, Height: h, Stride: w * 4, Pix: c.buf}
	return nil
}

// Capture 采集当前主屏画面
func (c *Capturer) Capture() (*Frame, error) {
	if err := c.ensureSurface(); err != nil {
		return nil, err
	}
	ret, _, err := procBitBlt.Call(
		uintptr(c.memDC), 0, 0, uintptr(c.w), uintptr(c.h),
		uintptr(c.screenDC), 0, 0, srcCopy,
	)
	if ret == 0 {
		return nil, fmt.Errorf("BitBlt 失败: %v", err)
	}
	bi := bitmapInfoHeader{
		biSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		biWidth:       int32(c.w),
		biHeight:      -int32(c.h), // 负值 = 自上而下
		biPlanes:      1,
		biBitCount:    32,
		biCompression: 0, // BI_RGB
	}
	lines, _, err := procGetDIBits.Call(
		uintptr(c.memDC), uintptr(c.bitmap), 0, uintptr(c.h),
		uintptr(unsafe.Pointer(&c.buf[0])),
		uintptr(unsafe.Pointer(&bi)), dibRGBColors,
	)
	if lines == 0 {
		return nil, fmt.Errorf("GetDIBits 失败: %v", err)
	}
	// BGRA -> RGBA，并补齐 alpha
	pix := c.buf
	for i := 0; i+3 < len(pix); i += 4 {
		pix[i], pix[i+2] = pix[i+2], pix[i]
		pix[i+3] = 255
	}
	return &c.frame, nil
}

// Close 释放 GDI 资源
func (c *Capturer) Close() error {
	if c.bitmap != 0 {
		_, _, _ = procSelectObject.Call(uintptr(c.memDC), uintptr(c.oldBitmap))
		_, _, _ = procDeleteObject.Call(uintptr(c.bitmap))
		c.bitmap = 0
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
