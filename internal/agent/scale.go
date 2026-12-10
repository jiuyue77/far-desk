package agent

import (
	"image"
	"math"

	"golang.org/x/image/draw"

	"fardesk/internal/capture"
)

// fitWithin 在保持宽高比的前提下把 w×h 缩小到不超过 maxW×maxH。
// 目标不小于原始尺寸时返回原始尺寸（不做无意义的放大）。
func fitWithin(w, h, maxW, maxH int) (int, int) {
	if w <= 0 || h <= 0 || maxW <= 0 || maxH <= 0 || (w <= maxW && h <= maxH) {
		return w, h
	}
	scale := math.Min(float64(maxW)/float64(w), float64(maxH)/float64(h))
	nw := int(math.Round(float64(w) * scale))
	nh := int(math.Round(float64(h) * scale))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	return nw, nh
}

// scaleFrame 把采集帧等比缩放到目标尺寸，复用 dst 缓冲避免每帧分配。
// 无需缩放时原样返回。
func scaleFrame(src *capture.Frame, maxW, maxH int, dst *image.RGBA) (*capture.Frame, *image.RGBA) {
	nw, nh := fitWithin(src.Width, src.Height, maxW, maxH)
	if nw == src.Width && nh == src.Height {
		return src, dst
	}
	if dst == nil || dst.Rect.Dx() != nw || dst.Rect.Dy() != nh {
		dst = image.NewRGBA(image.Rect(0, 0, nw, nh))
	}
	in := &image.RGBA{Pix: src.Pix, Stride: src.Stride, Rect: image.Rect(0, 0, src.Width, src.Height)}
	draw.ApproxBiLinear.Scale(dst, dst.Rect, in, in.Rect, draw.Src, nil)
	return &capture.Frame{Width: nw, Height: nh, Stride: dst.Stride, Pix: dst.Pix}, dst
}
