//go:build windows

package view

// 形状原语用 GDI+ 路径实现抗锯齿。
// GDI+ 的画笔与 REAL 坐标接口无法通过 Go 的 syscall 调用（amd64 浮点参数走 XMM 寄存器），
// 因此只使用整数坐标接口：圆角与圆形用三次贝塞尔拟合，描边用"外圈 + 内圈"两条
// 子路径交替填充形成环。视频帧、光标与 1px 线条仍走 GDI，避免影响关键路径。

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	smoothingModeAntiAlias = 4
	fillModeAlternate      = 0
)

var (
	gdiplus = windows.NewLazySystemDLL("gdiplus.dll")

	procGdiplusStartup        = gdiplus.NewProc("GdiplusStartup")
	procGdipCreateFromHDC     = gdiplus.NewProc("GdipCreateFromHDC")
	procGdipDeleteGraphics    = gdiplus.NewProc("GdipDeleteGraphics")
	procGdipSetSmoothingMode  = gdiplus.NewProc("GdipSetSmoothingMode")
	procGdipCreatePath        = gdiplus.NewProc("GdipCreatePath")
	procGdipDeletePath        = gdiplus.NewProc("GdipDeletePath")
	procGdipAddPathRectangleI = gdiplus.NewProc("GdipAddPathRectangleI")
	procGdipAddPathLineI      = gdiplus.NewProc("GdipAddPathLineI")
	procGdipAddPathBezierI    = gdiplus.NewProc("GdipAddPathBezierI")
	procGdipClosePathFigure   = gdiplus.NewProc("GdipClosePathFigure")
	procGdipFillPath          = gdiplus.NewProc("GdipFillPath")
	procGdipCreateSolidFill   = gdiplus.NewProc("GdipCreateSolidFill")
	procGdipDeleteBrush       = gdiplus.NewProc("GdipDeleteBrush")

	gdiplusOnce  sync.Once
	gdiplusReady bool
)

// gdiplusStartupInput 对应 GdiplusStartupInput，DebugEventCallback 不使用。
type gdiplusStartupInput struct {
	GdiplusVersion           uint32
	DebugEventCallback       uintptr
	SuppressBackgroundThread int32
	SuppressExternalCodecs   int32
}

func ensureGdiplus() bool {
	gdiplusOnce.Do(func() {
		if err := gdiplus.Load(); err != nil {
			return
		}
		in := gdiplusStartupInput{GdiplusVersion: 1}
		var token, out uintptr
		if st, _, _ := procGdiplusStartup.Call(
			uintptr(unsafe.Pointer(&token)),
			uintptr(unsafe.Pointer(&in)),
			uintptr(unsafe.Pointer(&out)),
		); st != 0 || token == 0 {
			return
		}
		gdiplusReady = true
	})
	return gdiplusReady
}

// withGraphics 在 hdc 上创建 GDI+ 绘制上下文并开启抗锯齿，回调结束后释放。
func withGraphics(hdc windows.Handle, fn func(g uintptr)) {
	if !ensureGdiplus() {
		return
	}
	var g uintptr
	if st, _, _ := procGdipCreateFromHDC.Call(uintptr(hdc), uintptr(unsafe.Pointer(&g))); st != 0 || g == 0 {
		return
	}
	defer procGdipDeleteGraphics.Call(g)
	_, _, _ = procGdipSetSmoothingMode.Call(g, smoothingModeAntiAlias)
	fn(g)
}

// argb 把 COLORREF（0x00BBGGRR）转为不透明 ARGB。
func argb(color uint32) uint32 {
	r := color & 0xFF
	g := (color >> 8) & 0xFF
	b := (color >> 16) & 0xFF
	return 0xFF000000 | r<<16 | g<<8 | b
}

func createPath() uintptr {
	var path uintptr
	if st, _, _ := procGdipCreatePath.Call(fillModeAlternate, uintptr(unsafe.Pointer(&path))); st != 0 {
		return 0
	}
	return path
}

func bezierI(path uintptr, x1, y1, x2, y2, x3, y3, x4, y4 int) {
	_, _, _ = procGdipAddPathBezierI.Call(path,
		uintptr(x1), uintptr(y1), uintptr(x2), uintptr(y2),
		uintptr(x3), uintptr(y3), uintptr(x4), uintptr(y4))
}

func lineI(path uintptr, x1, y1, x2, y2 int) {
	_, _, _ = procGdipAddPathLineI.Call(path, uintptr(x1), uintptr(y1), uintptr(x2), uintptr(y2))
}

// addRoundRect 向路径追加一个闭合圆角矩形；radius 超过短边一半时按胶囊处理。
func addRoundRect(path uintptr, x, y, w, h, radius int) {
	if w <= 0 || h <= 0 {
		return
	}
	if radius > w/2 {
		radius = w / 2
	}
	if radius > h/2 {
		radius = h / 2
	}
	if radius <= 0 {
		_, _, _ = procGdipAddPathRectangleI.Call(path, uintptr(x), uintptr(y), uintptr(w), uintptr(h))
		return
	}
	// 四分之一圆的贝塞尔控制点系数 0.5522847 用整数近似。
	k := (radius*5523 + 5000) / 10000
	lineI(path, x+radius, y, x+w-radius, y)
	bezierI(path, x+w-radius, y, x+w-radius+k, y, x+w, y+radius-k, x+w, y+radius)
	lineI(path, x+w, y+radius, x+w, y+h-radius)
	bezierI(path, x+w, y+h-radius, x+w, y+h-radius+k, x+w-radius+k, y+h, x+w-radius, y+h)
	lineI(path, x+w-radius, y+h, x+radius, y+h)
	bezierI(path, x+radius, y+h, x+radius-k, y+h, x, y+h-radius+k, x, y+h-radius)
	lineI(path, x, y+h-radius, x, y+radius)
	bezierI(path, x, y+radius, x, y+radius-k, x+radius-k, y, x+radius, y)
	_, _, _ = procGdipClosePathFigure.Call(path)
}

// addCircle 向路径追加一个闭合圆。
func addCircle(path uintptr, cx, cy, radius int) {
	if radius <= 0 {
		return
	}
	k := (radius*5523 + 5000) / 10000
	bezierI(path, cx, cy-radius, cx+k, cy-radius, cx+radius, cy-k, cx+radius, cy)
	bezierI(path, cx+radius, cy, cx+radius, cy+k, cx+k, cy+radius, cx, cy+radius)
	bezierI(path, cx, cy+radius, cx-k, cy+radius, cx-radius, cy+k, cx-radius, cy)
	bezierI(path, cx-radius, cy, cx-radius, cy-k, cx-k, cy-radius, cx, cy-radius)
	_, _, _ = procGdipClosePathFigure.Call(path)
}

// fillPath 用纯色填充路径，调用方负责释放 path。
func fillPath(g, path uintptr, color uint32) {
	if path == 0 {
		return
	}
	var brush uintptr
	if st, _, _ := procGdipCreateSolidFill.Call(uintptr(argb(color)), uintptr(unsafe.Pointer(&brush))); st != 0 || brush == 0 {
		return
	}
	defer procGdipDeleteBrush.Call(brush)
	_, _, _ = procGdipFillPath.Call(g, brush, path)
}

// roundRectRingPath 构造"外圈 + 内圈"两条子路径，交替填充得到 1px 宽描边。
func roundRectRingPath(x, y, w, h, radius, width int) uintptr {
	if w <= 0 || h <= 0 || width <= 0 {
		return 0
	}
	path := createPath()
	if path == 0 {
		return 0
	}
	addRoundRect(path, x, y, w, h, radius)
	if w > 2*width && h > 2*width {
		addRoundRect(path, x+width, y+width, w-2*width, h-2*width, radius-width)
	}
	return path
}

func circleRingPath(cx, cy, radius, width int) uintptr {
	if radius <= 0 || width <= 0 {
		return 0
	}
	path := createPath()
	if path == 0 {
		return 0
	}
	addCircle(path, cx, cy, radius)
	if radius > width {
		addCircle(path, cx, cy, radius-width)
	}
	return path
}

// FillRoundRect 用圆角矩形填充/描边（COLORREF 0x00BBGGRR）。
func FillRoundRect(hdc windows.Handle, x, y, w, h, radius int, fill, border uint32) {
	if w <= 0 || h <= 0 {
		return
	}
	withGraphics(hdc, func(g uintptr) {
		outer := createPath()
		if outer == 0 {
			return
		}
		addRoundRect(outer, x, y, w, h, radius)
		fillPath(g, outer, fill)
		_, _, _ = procGdipDeletePath.Call(outer)

		if border == fill || w <= 2 || h <= 2 {
			return
		}
		ring := roundRectRingPath(x, y, w, h, radius, 1)
		if ring == 0 {
			return
		}
		fillPath(g, ring, border)
		_, _, _ = procGdipDeletePath.Call(ring)
	})
}

// StrokeRoundRect 绘制 1px 以上的圆角矩形描边。
func StrokeRoundRect(hdc windows.Handle, x, y, w, h, radius, width int, color uint32) {
	if w <= 0 || h <= 0 || width <= 0 || !ensureGdiplus() {
		return
	}
	ring := roundRectRingPath(x, y, w, h, radius, width)
	if ring == 0 {
		return
	}
	defer procGdipDeletePath.Call(ring)
	withGraphics(hdc, func(g uintptr) {
		fillPath(g, ring, color)
	})
}

// FillCircle 填充实心圆。
func FillCircle(hdc windows.Handle, cx, cy, radius int, color uint32) {
	if radius <= 0 || !ensureGdiplus() {
		return
	}
	path := createPath()
	if path == 0 {
		return
	}
	addCircle(path, cx, cy, radius)
	defer procGdipDeletePath.Call(path)
	withGraphics(hdc, func(g uintptr) {
		fillPath(g, path, color)
	})
}

// StrokeCircle 绘制圆形描边。
func StrokeCircle(hdc windows.Handle, cx, cy, radius, width int, color uint32) {
	if !ensureGdiplus() {
		return
	}
	path := circleRingPath(cx, cy, radius, width)
	if path == 0 {
		return
	}
	defer procGdipDeletePath.Call(path)
	withGraphics(hdc, func(g uintptr) {
		fillPath(g, path, color)
	})
}
