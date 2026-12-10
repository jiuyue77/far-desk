package mf

import "image"

// rgbaToNV12 把 RGBA 帧转成 NV12（BT.601 有限范围，行跨度等于宽度）。
// 屏幕内容是静态文字居多，用整数近似即可，避免浮点逐像素开销。
func rgbaToNV12(pix []byte, stride, w, h int, dst []byte) {
	// 亮度平面：Y = (66R + 129G + 25B + 128)>>8 + 16
	for y := 0; y < h; y++ {
		row := pix[y*stride:]
		out := dst[y*w:]
		for x := 0; x < w; x++ {
			p := row[x*4:]
			yv := (66*int(p[0]) + 129*int(p[1]) + 25*int(p[2]) + 128) >> 8
			out[x] = byte(yv + 16)
		}
	}
	// 色度平面：NV12 的 U/V 交替存放，每 2x2 取平均后按 BT.601 计算
	uv := dst[w*h:]
	cw, ch := w/2, h/2
	for y := 0; y < ch; y++ {
		r0 := pix[(y*2)*stride:]
		r1 := r0[stride:]
		for x := 0; x < cw; x++ {
			p00 := r0[x*8:]
			p01 := p00[4:]
			p10 := r1[x*8:]
			p11 := p10[4:]
			r := (int(p00[0]) + int(p01[0]) + int(p10[0]) + int(p11[0])) / 4
			g := (int(p00[1]) + int(p01[1]) + int(p10[1]) + int(p11[1])) / 4
			b := (int(p00[2]) + int(p01[2]) + int(p10[2]) + int(p11[2])) / 4
			uv[(y*cw+x)*2] = byte(((-38*r - 74*g + 112*b + 128) >> 8) + 128)
			uv[(y*cw+x)*2+1] = byte(((112*r - 94*g - 18*b + 128) >> 8) + 128)
		}
	}
}

// nv12ToRGBA 把 NV12 转成 RGBA（与编码端同用 BT.601 有限范围）。
// codedH 是缓冲区里的实际行数（解码器会按宏块对齐补到 16 的倍数），
// dst 只写前 copyH 行，多出来的填充行直接丢弃。
func nv12ToRGBA(src []byte, stride, w, codedH, copyH int, dst *image.RGBA) {
	uvBase := stride * codedH
	for y := 0; y < copyH; y++ {
		yRow := src[y*stride:]
		uvRow := src[uvBase+(y/2)*stride:]
		out := dst.Pix[y*dst.Stride:]
		for x := 0; x < w; x++ {
			c := int(yRow[x]) - 16
			if c < 0 {
				c = 0
			}
			u := int(uvRow[(x/2)*2]) - 128
			v := int(uvRow[(x/2)*2+1]) - 128
			p := out[x*4:]
			p[0] = clamp8((298*c + 409*v + 128) >> 8)
			p[1] = clamp8((298*c - 100*u - 208*v + 128) >> 8)
			p[2] = clamp8((298*c + 516*u + 128) >> 8)
			p[3] = 255
		}
	}
}

func clamp8(v int) byte {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return byte(v)
}
