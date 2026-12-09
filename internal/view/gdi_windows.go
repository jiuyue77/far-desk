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

	procFillRect          = user32.NewProc("FillRect")
	procSetStretchBltMode = gdi32.NewProc("SetStretchBltMode")
	procStretchDIBits     = gdi32.NewProc("StretchDIBits")
	procCreateSolidBrush  = gdi32.NewProc("CreateSolidBrush")
	procCreatePen         = gdi32.NewProc("CreatePen")
	procSelectObject      = gdi32.NewProc("SelectObject")
	procDeleteObject      = gdi32.NewProc("DeleteObject")
	procPolygon           = gdi32.NewProc("Polygon")
	procPolyline          = gdi32.NewProc("Polyline")
	procMoveToEx          = gdi32.NewProc("MoveToEx")
	procLineTo            = gdi32.NewProc("LineTo")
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
