//go:build windows

package view

import (
	"image"
	"image/color"
	"testing"

	"golang.org/x/sys/windows"
)

var (
	testUser32 = user32
	testGdi32  = gdi32

	procGetDC               = testUser32.NewProc("GetDC")
	procReleaseDC           = testUser32.NewProc("ReleaseDC")
	procCreateCompatibleDC  = testGdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBmp = testGdi32.NewProc("CreateCompatibleBitmap")
	procDeleteDC            = testGdi32.NewProc("DeleteDC")
	procGetPixel            = testGdi32.NewProc("GetPixel")
)

// TestDrawImage 验证 drawImage 把 RGBA 画面正确缩放到目标 DC（无上下翻转、无左右错位）。
func TestDrawImage(t *testing.T) {
	const iw, ih = 64, 48
	img := image.NewRGBA(image.Rect(0, 0, iw, ih))
	for y := 0; y < ih; y++ {
		for x := 0; x < iw; x++ {
			var c color.RGBA
			switch {
			case y < ih/2:
				c = color.RGBA{0xFF, 0x00, 0x00, 0xFF} // 上半红色
			default:
				c = color.RGBA{0x00, 0x00, 0xFF, 0xFF} // 下半蓝色
			}
			img.SetRGBA(x, y, c)
		}
	}

	const cw, ch = 128, 96
	screen, _, _ := procGetDC.Call(0)
	if screen == 0 {
		t.Fatal("GetDC 失败")
	}
	defer procReleaseDC.Call(0, screen)
	memDC, _, _ := procCreateCompatibleDC.Call(screen)
	if memDC == 0 {
		t.Fatal("CreateCompatibleDC 失败")
	}
	defer procDeleteDC.Call(memDC)
	bmp, _, _ := procCreateCompatibleBmp.Call(screen, cw, ch)
	if bmp == 0 {
		t.Fatal("CreateCompatibleBitmap 失败")
	}
	defer procDeleteObject.Call(bmp)
	old, _, _ := procSelectObject.Call(memDC, bmp)
	defer procSelectObject.Call(memDC, old)

	drawImage(windows.Handle(memDC), img, cw, ch)

	// 目标 128x96 中图像等比铺满（64x48 放大 2 倍），用 GetPixel 直接取色（避免 DIB 方向歧义）
	px := func(x, y int) (r, g, b byte) {
		v, _, _ := procGetPixel.Call(memDC, uintptr(x), uintptr(y))
		c := uint32(v)
		if c == 0xFFFFFFFF {
			t.Fatalf("GetPixel(%d,%d) 失败", x, y)
		}
		return byte(c), byte(c >> 8), byte(c >> 16)
	}
	if r, g, b := px(cw/2, 10); r < 0x80 || g > 0x40 || b > 0x40 {
		t.Errorf("上半应为红色，实际 R=%d G=%d B=%d", r, g, b)
	}
	if r, g, b := px(cw/2, ch-10); b < 0x80 || r > 0x40 || g > 0x40 {
		t.Errorf("下半应为蓝色（说明未上下翻转），实际 R=%d G=%d B=%d", r, g, b)
	}
}
