package mf

import (
	"image"
	"testing"
)

// TestColorRoundTrip 验证 RGBA → NV12 → RGBA 的误差在可接受范围内。
func TestColorRoundTrip(t *testing.T) {
	const w, h = 64, 32
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p := src.Pix[y*src.Stride+x*4:]
			p[0] = byte(x * 4)
			p[1] = byte(y * 8)
			p[2] = byte(255 - x*2)
			p[3] = 255
		}
	}
	nv12 := make([]byte, w*h*3/2)
	rgbaToNV12(src.Pix, src.Stride, w, h, nv12)

	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	nv12ToRGBA(nv12, w, w, h, h, dst)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := src.Pix[y*src.Stride+x*4:]
			b := dst.Pix[y*dst.Stride+x*4:]
			for i := 0; i < 3; i++ {
				if d := int(a[i]) - int(b[i]); d > 12 || d < -12 {
					t.Fatalf("(%d,%d) 通道 %d 误差过大: %d -> %d", x, y, i, a[i], b[i])
				}
			}
		}
	}
}

// TestNV12PaddedRows 解码器输出会按宏块对齐补行，转换只应写入显示区域。
func TestNV12PaddedRows(t *testing.T) {
	const w, shownH, codedH = 32, 18, 32
	src := make([]byte, w*codedH*3/2)
	// 亮度填 126（Y=126 约等于中灰），色度填 128 表示无色彩
	for i := 0; i < w*codedH; i++ {
		src[i] = 126
	}
	for i := w * codedH; i < len(src); i++ {
		src[i] = 128
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, shownH))
	nv12ToRGBA(src, w, w, codedH, shownH, dst)
	for y := 0; y < shownH; y++ {
		p := dst.Pix[y*dst.Stride:]
		if p[0] < 120 || p[0] > 132 || p[1] != p[0] || p[2] != p[0] {
			t.Fatalf("第 %d 行灰度异常: %v", y, p[:4])
		}
	}
}
