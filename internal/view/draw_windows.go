//go:build windows

package view

import (
	"image"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Geom 图像在客户区内等比居中后的几何信息（供 Walk 自绘控件复用）。
type Geom struct {
	DX, DY int // 左上角（客户区像素）
	DW, DH int // 显示尺寸
	IW, IH int // 图像原始尺寸
}

// FitGeom 计算 iw×ih 的图像在 cw×ch 客户区内等比居中后的几何信息。
func FitGeom(cw, ch, iw, ih int) Geom {
	g := geomOf(cw, ch, iw, ih)
	return Geom{DX: g.dx, DY: g.dy, DW: g.dw, DH: g.dh, IW: g.iw, IH: g.ih}
}

func (g Geom) geom() geom {
	return geom{dx: g.DX, dy: g.DY, dw: g.DW, dh: g.DH, iw: g.IW, ih: g.IH}
}

// Valid 几何信息是否可用于坐标映射。
func (g Geom) Valid() bool {
	return g.DW > 0 && g.DH > 0 && g.IW > 0 && g.IH > 0
}

// ClientToImage 客户区坐标 → 远程图像像素坐标；落在图像外返回 false。
func (g Geom) ClientToImage(cx, cy int) (int, int, bool) {
	if !g.Valid() {
		return 0, 0, false
	}
	if cx < g.DX || cy < g.DY || cx >= g.DX+g.DW || cy >= g.DY+g.DH {
		return 0, 0, false
	}
	x := (cx - g.DX) * g.IW / g.DW
	y := (cy - g.DY) * g.IH / g.DH
	if x >= g.IW {
		x = g.IW - 1
	}
	if y >= g.IH {
		y = g.IH - 1
	}
	return x, y, true
}

// DrawImage 按几何信息把 img 绘制到 hdc。
func (g Geom) DrawImage(hdc windows.Handle, img *image.RGBA) {
	drawImageAt(hdc, img, g.geom())
}

// DrawCursor 在几何信息对应的位置绘制本地光标。
func (g Geom) DrawCursor(hdc windows.Handle, x, y int, visible bool) {
	drawCursor(hdc, g.geom(), x, y, visible)
}

const (
	dtLeft        = 0x0000
	dtCenter      = 0x0001
	dtVCenter     = 0x0004
	dtSingleLine  = 0x0020
	dtNoPrefix    = 0x0800
	dtEndEllipsis = 0x8000

	defaultCharset    = 1
	cleartypeQuality  = 5
	bkModeTransparent = 1
)

var (
	procCreateFontW         = gdi32.NewProc("CreateFontW")
	procSetTextColor        = gdi32.NewProc("SetTextColor")
	procSetBkMode           = gdi32.NewProc("SetBkMode")
	procDrawTextW           = user32.NewProc("DrawTextW")
	procGetTextExtentPointW = gdi32.NewProc("GetTextExtentPoint32W")
)

// DrawTextCentered 在指定矩形内居中绘制单行文本。
// size 为字号（像素），color 为 COLORREF（0x00BBGGRR）。
func DrawTextCentered(hdc windows.Handle, x, y, w, h, size int, text string, color uint32) {
	drawText(hdc, x, y, w, h, size, text, color, 400, dtCenter|dtVCenter|dtSingleLine|dtNoPrefix)
}

// DrawTextLeft 在指定矩形内左对齐绘制单行文本，超出宽度以省略号截断。
func DrawTextLeft(hdc windows.Handle, x, y, w, h, size int, text string, color uint32) {
	drawText(hdc, x, y, w, h, size, text, color, 400, dtLeft|dtVCenter|dtSingleLine|dtEndEllipsis|dtNoPrefix)
}

// DrawTextCenteredWeight 同 DrawTextCentered，可指定字重（400 常规、600 半粗）。
func DrawTextCenteredWeight(hdc windows.Handle, x, y, w, h, size int, text string, color uint32, weight int) {
	drawText(hdc, x, y, w, h, size, text, color, weight, dtCenter|dtVCenter|dtSingleLine|dtNoPrefix)
}

// DrawTextLeftWeight 同 DrawTextLeft，可指定字重（400 常规、600 半粗）。
func DrawTextLeftWeight(hdc windows.Handle, x, y, w, h, size int, text string, color uint32, weight int) {
	drawText(hdc, x, y, w, h, size, text, color, weight, dtLeft|dtVCenter|dtSingleLine|dtEndEllipsis|dtNoPrefix)
}

// TextWidth 返回指定字号下单行文本的像素宽度，用于图标+文字组合居中。
func TextWidth(hdc windows.Handle, size int, text string) int {
	if text == "" {
		return 0
	}
	if size < 11 {
		size = 11
	}
	font := createUIFont(size, 400)
	if font == 0 {
		return 0
	}
	oldFont, _, _ := procSelectObject.Call(uintptr(hdc), font)
	str, err := windows.UTF16FromString(text)
	var sz struct{ cx, cy int32 }
	if err == nil && len(str) > 1 {
		_, _, _ = procGetTextExtentPointW.Call(
			uintptr(hdc),
			uintptr(unsafe.Pointer(&str[0])),
			uintptr(len(str)-1),
			uintptr(unsafe.Pointer(&sz)),
		)
		runtime.KeepAlive(str)
	}
	_, _, _ = procSelectObject.Call(uintptr(hdc), oldFont)
	_, _, _ = procDeleteObject.Call(font)
	return int(sz.cx)
}

// createUIFont 创建与界面文字一致的字体，调用方负责 DeleteObject。
func createUIFont(size, weight int) uintptr {
	if size < 11 {
		size = 11
	}
	if weight <= 0 {
		weight = 400
	}
	face, err := windows.UTF16PtrFromString("Microsoft YaHei UI")
	if err != nil {
		return 0
	}
	font, _, _ := procCreateFontW.Call(
		uintptr(int32(-size)), 0, 0, 0, uintptr(weight),
		0, 0, 0, defaultCharset, 0, 0, cleartypeQuality, 0,
		uintptr(unsafe.Pointer(face)),
	)
	runtime.KeepAlive(face)
	return font
}

func drawText(hdc windows.Handle, x, y, w, h, size int, text string, color uint32, weight int, flags uintptr) {
	if text == "" || w <= 0 || h <= 0 {
		return
	}
	if size < 11 {
		size = 11
	}
	font := createUIFont(size, weight)
	if font == 0 {
		return
	}
	oldFont, _, _ := procSelectObject.Call(uintptr(hdc), font)
	oldColor, _, _ := procSetTextColor.Call(uintptr(hdc), uintptr(color))
	oldMode, _, _ := procSetBkMode.Call(uintptr(hdc), bkModeTransparent)

	str, err := windows.UTF16PtrFromString(text)
	if err == nil {
		r := rect{left: int32(x), top: int32(y), right: int32(x + w), bottom: int32(y + h)}
		_, _, _ = procDrawTextW.Call(
			uintptr(hdc),
			uintptr(unsafe.Pointer(str)),
			^uintptr(0), // -1：以 NUL 结尾
			uintptr(unsafe.Pointer(&r)),
			flags,
		)
		runtime.KeepAlive(str)
	}

	_, _, _ = procSetBkMode.Call(uintptr(hdc), oldMode)
	_, _, _ = procSetTextColor.Call(uintptr(hdc), oldColor)
	_, _, _ = procSelectObject.Call(uintptr(hdc), oldFont)
	_, _, _ = procDeleteObject.Call(font)
}

// FillRect 用 COLORREF（0x00BBGGRR）填充矩形。
func FillRect(hdc windows.Handle, x, y, w, h int, color uint32) {
	if w <= 0 || h <= 0 {
		return
	}
	brush, _, _ := procCreateSolidBrush.Call(uintptr(color))
	if brush == 0 {
		return
	}
	r := rect{left: int32(x), top: int32(y), right: int32(x + w), bottom: int32(y + h)}
	_, _, _ = procFillRect.Call(uintptr(hdc), uintptr(unsafe.Pointer(&r)), brush)
	_, _, _ = procDeleteObject.Call(brush)
}
