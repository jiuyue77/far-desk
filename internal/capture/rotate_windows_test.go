//go:build windows

package capture

import "testing"

// 用唯一颜色标记每个源像素，校验旋转映射方向与 BGRA→RGBA 转换。
func makeSurface(w, h, pitch int) ([]byte, func(x, y int) [4]byte) {
	buf := make([]byte, pitch*h)
	color := func(x, y int) [4]byte {
		return [4]byte{byte(10 + x), byte(20 + y), byte(30 + x + y), 0xff} // R,G,B,A
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color(x, y)
			off := y*pitch + x*4
			// 源表面是 DXGI 的 BGRA 顺序
			buf[off], buf[off+1], buf[off+2], buf[off+3] = c[2], c[1], c[0], 0
		}
	}
	return buf, color
}

func checkRotate(t *testing.T, rotation uint32, srcW, srcH, dstW, dstH int, mapBack func(x, y int) (int, int)) {
	t.Helper()
	const pitchPad = 8
	pitch := srcW*4 + pitchPad
	buf, color := makeSurface(srcW, srcH, pitch)
	c := &dxgiCapturer{rotation: rotation, w: dstW, h: dstH, pix: make([]byte, dstW*dstH*4)}
	c.rotate(buf, srcW, srcH, pitch, rotation)
	for y := 0; y < c.h; y++ {
		for x := 0; x < c.w; x++ {
			off := y*c.w*4 + x*4
			got := [4]byte{c.pix[off], c.pix[off+1], c.pix[off+2], c.pix[off+3]}
			sx, sy := mapBack(x, y)
			if want := color(sx, sy); got != want {
				t.Fatalf("旋转 %d°: dst(%d,%d)=%v 期望 src(%d,%d)=%v", rotationDegrees(rotation), x, y, got, sx, sy, want)
			}
		}
	}
}

func TestRotate90(t *testing.T) {
	const srcW, srcH = 2, 3 // 旋转后 3x2
	checkRotate(t, dxgiRotation90, srcW, srcH, srcH, srcW, func(x, y int) (int, int) {
		return y, srcH - 1 - x
	})
}

func TestRotate180(t *testing.T) {
	const srcW, srcH = 2, 3
	checkRotate(t, dxgiRotation180, srcW, srcH, srcW, srcH, func(x, y int) (int, int) {
		return srcW - 1 - x, srcH - 1 - y
	})
}

func TestRotate270(t *testing.T) {
	const srcW, srcH = 2, 3
	checkRotate(t, dxgiRotation270, srcW, srcH, srcH, srcW, func(x, y int) (int, int) {
		return srcW - 1 - y, x
	})
}

func TestPickRotationBySurfaceSize(t *testing.T) {
	// 竖屏：可见桌面 1080x1920，复制表面 1920x1080 且驱动声明 0°。
	c := &dxgiCapturer{rotation: dxgiRotationIdentity, w: 1080, h: 1920}
	if got := c.pickRotation(1920, 1080); got != dxgiRotation90 {
		t.Fatalf("表面 1920x1080 应顺时针旋转 90°，实际 %d", got)
	}
	if got := c.pickRotation(1080, 1920); got != dxgiRotationIdentity {
		t.Fatalf("表面已是逻辑方向不应旋转，实际 %d", got)
	}
	// 驱动明确声明 270° 时以驱动为准。
	c.rotation = dxgiRotation270
	if got := c.pickRotation(1920, 1080); got != dxgiRotation270 {
		t.Fatalf("应沿用驱动声明的 270°，实际 %d", got)
	}
	// 尺寸一致但声明 180° 时需要整帧翻转。
	c.rotation = dxgiRotation180
	if got := c.pickRotation(1080, 1920); got != dxgiRotation180 {
		t.Fatalf("应整帧旋转 180°，实际 %d", got)
	}
}

func TestSameFramePixelsDetectsScreenChanges(t *testing.T) {
	a := &Frame{Width: 2, Height: 1, Stride: 12, Pix: []byte{1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0, 0}}
	b := &Frame{Width: 2, Height: 1, Stride: 8, Pix: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	if !sameFramePixels(a, b) {
		t.Fatal("equal visible pixels with different row padding should match")
	}
	b.Pix[4] = 9
	if sameFramePixels(a, b) {
		t.Fatal("different visible pixels should not match")
	}
}
