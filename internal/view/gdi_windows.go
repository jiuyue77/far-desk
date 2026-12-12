//go:build windows

// Package view 主控端 Win32 绘制原语（图像缩放、光标、线条、文字）。
// 圆角矩形与圆走 gdiplus_windows.go 的抗锯齿路径。
package view

import (
	"image"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	halftone     = 4
	srcCopy      = 0x00CC0020
	dibRGBColors = 0

	psSolid = 0
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	procFillRect           = user32.NewProc("FillRect")
	procSetStretchBltMode  = gdi32.NewProc("SetStretchBltMode")
	procStretchDIBits      = gdi32.NewProc("StretchDIBits")
	procCreateSolidBrush   = gdi32.NewProc("CreateSolidBrush")
	procCreatePen          = gdi32.NewProc("CreatePen")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procPolygon            = gdi32.NewProc("Polygon")
	procPolyline           = gdi32.NewProc("Polyline")
	procMoveToEx           = gdi32.NewProc("MoveToEx")
	procLineTo             = gdi32.NewProc("LineTo")
	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procBitBlt             = gdi32.NewProc("BitBlt")
)

// Point 客户区坐标点（供折线/图标绘制使用）。
type Point struct {
	X, Y int
}

type point struct {
	x, y int32
}

type rect struct {
	left, top, right, bottom int32
}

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
	// 紧跟头部的三个颜色掩码（仅 BI_BITFIELDS 使用）
	masks [3]uint32
}

const (
	biBitfields = 3
	// biHeaderSize 是 BITMAPINFOHEADER 本身的长度；bitmapInfoHeader 末尾
	// 追加的三个颜色掩码只在 BI_BITFIELDS 下有效，BI_RGB 时不应计入。
	biHeaderSize = 40
)

// geom 图像在客户区内等比居中后的位置与尺寸
type geom struct {
	dx, dy, dw, dh int
	iw, ih         int
}

// geomOf 计算图像在客户区等比居中后的位置与尺寸
func geomOf(cw, ch, iw, ih int) geom {
	scale := math.Min(float64(cw)/float64(iw), float64(ch)/float64(ih))
	dw, dh := int(float64(iw)*scale), int(float64(ih)*scale)
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	return geom{dx: (cw - dw) / 2, dy: (ch - dh) / 2, dw: dw, dh: dh, iw: iw, ih: ih}
}

// drawImage 在 hdc 的 cw×ch 客户区内等比居中绘制 img
func drawImage(hdc windows.Handle, img *image.RGBA, cw, ch int) {
	if img == nil || img.Rect.Dx() <= 0 || img.Rect.Dy() <= 0 || len(img.Pix) == 0 {
		return
	}
	iw, ih := img.Rect.Dx(), img.Rect.Dy()
	drawImageAt(hdc, img, geomOf(cw, ch, iw, ih))
}

// drawImageAt 按给定几何信息绘制 img（供 Walk 自绘控件复用）
func drawImageAt(hdc windows.Handle, img *image.RGBA, g geom) {
	if img == nil || img.Rect.Dx() <= 0 || img.Rect.Dy() <= 0 || len(img.Pix) == 0 {
		return
	}
	iw, ih := img.Rect.Dx(), img.Rect.Dy()

	// 通道顺序必须用 BI_BITFIELDS 显式声明：image.RGBA 内存是 R,G,B,A，
	// 而 32bpp BI_RGB 会被当成 B,G,R,A 读取，导致红蓝互换（画面发黄）。
	// 负 biHeight 表示自顶向下 DIB，与本机实测的 StretchDIBits 行为一致。
	bi := bitmapInfoHeader{
		biSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		biWidth:       int32(iw),
		biHeight:      int32(-ih),
		biPlanes:      1,
		biBitCount:    32,
		biCompression: biBitfields,
		masks:         [3]uint32{0x000000ff, 0x0000ff00, 0x00ff0000},
	}
	_, _, _ = procSetStretchBltMode.Call(uintptr(hdc), halftone)
	_, _, _ = procStretchDIBits.Call(
		uintptr(hdc),
		uintptr(g.dx), uintptr(g.dy), uintptr(g.dw), uintptr(g.dh),
		0, 0, uintptr(iw), uintptr(ih),
		uintptr(unsafe.Pointer(&img.Pix[0])),
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		srcCopy,
	)
}

// FrameCache 缓存按客户区尺寸缩放后的画面。
// 主控端的光标移动会以 100Hz 触发重绘，若每次重绘都重新缩放整幅画面，
// UI 线程会被占满、视频帧被挤掉；缓存后只有换帧或改变尺寸时才缩放一次。
type FrameCache struct {
	dc   windows.Handle
	bmp  windows.Handle
	prev uintptr
	w, h int
	src  *image.RGBA
	g    Geom
}

// Draw 把 img 按 g 绘制到 hdc；同一帧且客户区尺寸未变时复用上次的缩放结果。
func (c *FrameCache) Draw(hdc windows.Handle, img *image.RGBA, g Geom, cw, ch int, bg uint32) {
	if img == nil || !g.Valid() || cw <= 0 || ch <= 0 {
		return
	}
	if c.dc == 0 || c.w != cw || c.h != ch {
		c.Release()
		if !c.alloc(hdc, cw, ch) {
			drawImageAt(hdc, img, g.geom())
			return
		}
		c.src = nil
	}
	if c.src != img || c.g != g {
		FillRect(c.dc, 0, 0, cw, ch, bg)
		drawImageAt(c.dc, img, g.geom())
		c.src, c.g = img, g
	}
	_, _, _ = procBitBlt.Call(uintptr(hdc), 0, 0, uintptr(cw), uintptr(ch),
		uintptr(c.dc), 0, 0, srcCopy)
}

// alloc 建立客户区大小的 32 位内存位图，供重复拷贝。
func (c *FrameCache) alloc(hdc windows.Handle, w, h int) bool {
	dc, _, _ := procCreateCompatibleDC.Call(uintptr(hdc))
	if dc == 0 {
		return false
	}
	// biSize 只报 BITMAPINFOHEADER 本身：BI_RGB 不使用追加的颜色掩码。
	bi := bitmapInfoHeader{
		biSize:     biHeaderSize,
		biWidth:    int32(w),
		biHeight:   int32(-h),
		biPlanes:   1,
		biBitCount: 32,
	}
	var bits unsafe.Pointer
	bmp, _, _ := procCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&bi)), dibRGBColors,
		uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 {
		_, _, _ = procDeleteDC.Call(dc)
		return false
	}
	prev, _, _ := procSelectObject.Call(dc, bmp)
	c.dc, c.bmp, c.prev, c.w, c.h = windows.Handle(dc), windows.Handle(bmp), prev, w, h
	return true
}

// Release 释放缓存的内存位图；控件销毁前调用，避免大块 GDI 对象滞留。
func (c *FrameCache) Release() {
	if c.dc == 0 {
		return
	}
	if c.prev != 0 {
		_, _, _ = procSelectObject.Call(uintptr(c.dc), c.prev)
	}
	_, _, _ = procDeleteObject.Call(uintptr(c.bmp))
	_, _, _ = procDeleteDC.Call(uintptr(c.dc))
	*c = FrameCache{}
}

// drawCursor 在缩放过后的图像坐标处绘制箭头光标（不烧进远程画面）
func drawCursor(hdc windows.Handle, g geom, cx, cy int, visible bool) {
	if !visible || g.iw <= 0 || g.ih <= 0 || g.dw <= 0 || g.dh <= 0 {
		return
	}
	zoom := float64(g.dw) / float64(g.iw)
	if zoom < 1 {
		zoom = 1
	}
	if zoom > 2 {
		zoom = 2
	}
	sx := g.dx + int(float64(cx)*float64(g.dw)/float64(g.iw))
	sy := g.dy + int(float64(cy)*float64(g.dh)/float64(g.ih))

	arrow := [7]point{{0, 0}, {0, 16}, {4, 12}, {7, 19}, {10, 18}, {7, 11}, {12, 11}}
	for i := range arrow {
		arrow[i] = point{
			x: int32(sx) + int32(float64(arrow[i].x)*zoom),
			y: int32(sy) + int32(float64(arrow[i].y)*zoom),
		}
	}

	brush, _, _ := procCreateSolidBrush.Call(0x00FFFFFF) // 白色填充
	pen, _, _ := procCreatePen.Call(0, 1, 0)             // 黑色边框
	oldBrush, _, _ := procSelectObject.Call(uintptr(hdc), brush)
	oldPen, _, _ := procSelectObject.Call(uintptr(hdc), pen)
	_, _, _ = procPolygon.Call(uintptr(hdc), uintptr(unsafe.Pointer(&arrow[0])), uintptr(len(arrow)))
	_, _, _ = procSelectObject.Call(uintptr(hdc), oldBrush)
	_, _, _ = procSelectObject.Call(uintptr(hdc), oldPen)
	_, _, _ = procDeleteObject.Call(brush)
	_, _, _ = procDeleteObject.Call(pen)
}

// DrawLine 用指定颜色和线宽绘制直线。
func DrawLine(hdc windows.Handle, x1, y1, x2, y2, width int, color uint32) {
	if width < 1 {
		width = 1
	}
	pen, _, _ := procCreatePen.Call(psSolid, uintptr(width), uintptr(color))
	if pen == 0 {
		return
	}
	oldPen, _, _ := procSelectObject.Call(uintptr(hdc), pen)
	_, _, _ = procMoveToEx.Call(uintptr(hdc), uintptr(int32(x1)), uintptr(int32(y1)), 0)
	_, _, _ = procLineTo.Call(uintptr(hdc), uintptr(int32(x2)), uintptr(int32(y2)))
	_, _, _ = procSelectObject.Call(uintptr(hdc), oldPen)
	_, _, _ = procDeleteObject.Call(pen)
}

// DrawPolyline 用指定颜色和线宽绘制折线（不闭合）。
func DrawPolyline(hdc windows.Handle, pts []Point, width int, color uint32) {
	if len(pts) < 2 {
		return
	}
	if width < 1 {
		width = 1
	}
	pen, _, _ := procCreatePen.Call(psSolid, uintptr(width), uintptr(color))
	if pen == 0 {
		return
	}
	arr := make([]point, len(pts))
	for i, p := range pts {
		arr[i] = point{x: int32(p.X), y: int32(p.Y)}
	}
	oldPen, _, _ := procSelectObject.Call(uintptr(hdc), pen)
	_, _, _ = procPolyline.Call(uintptr(hdc), uintptr(unsafe.Pointer(&arr[0])), uintptr(len(arr)))
	_, _, _ = procSelectObject.Call(uintptr(hdc), oldPen)
	_, _, _ = procDeleteObject.Call(pen)
}
