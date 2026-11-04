// Package encode 实现 32x32 分块脏区检测 + 逐块 JPEG 编码。
package encode

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"

	"fardesk/internal/capture"
)

// BeginHeaderLen FRAME_BEGIN 固定头长度（不含脏区位图）
const BeginHeaderLen = 12

// Encoder 有状态的帧编码器：保存上一帧用于脏块比对
type Encoder struct {
	tile int
	prev []byte
	w, h int
}

// New 创建编码器，tileSize 建议 32
func New(tileSize int) *Encoder {
	if tileSize <= 0 {
		tileSize = 32
	}
	return &Encoder{tile: tileSize}
}

// Encode 对比上一帧，产出 FRAME_BEGIN 负载与各脏块 TILE 负载。
// 无脏块时返回 nil, nil, nil（零带宽）。
//
// FRAME_BEGIN: width(2) height(2) tile(1) cols(2) rows(2) quality(1) count(2) bitmap(...)
// FRAME_TILE:  x(2) y(2) w(2) h(2) jpeg(...)
func (e *Encoder) Encode(f *capture.Frame, quality int) ([]byte, [][]byte, error) {
	if f.Width <= 0 || f.Height <= 0 || len(f.Pix) < f.Stride*f.Height {
		return nil, nil, fmt.Errorf("非法帧: %dx%d", f.Width, f.Height)
	}
	cols := (f.Width + e.tile - 1) / e.tile
	rows := (f.Height + e.tile - 1) / e.tile
	total := cols * rows
	full := e.prev == nil || e.w != f.Width || e.h != f.Height

	bitmap := make([]byte, (total+7)/8)
	tiles := make([][]byte, 0, total)
	img := &image.RGBA{Pix: f.Pix, Stride: f.Stride, Rect: image.Rect(0, 0, f.Width, f.Height)}
	var buf bytes.Buffer
	count := 0

	for ty := 0; ty < rows; ty++ {
		for tx := 0; tx < cols; tx++ {
			x0, y0 := tx*e.tile, ty*e.tile
			tw, th := min(e.tile, f.Width-x0), min(e.tile, f.Height-y0)
			if !full && !e.dirty(f, x0, y0, tw, th) {
				continue
			}
			idx := ty*cols + tx
			bitmap[idx/8] |= 1 << (idx % 8)
			count++

			buf.Reset()
			sub := img.SubImage(image.Rect(x0, y0, x0+tw, y0+th)).(*image.RGBA)
			if err := jpeg.Encode(&buf, sub, &jpeg.Options{Quality: quality}); err != nil {
				return nil, nil, err
			}
			pl := make([]byte, 8+buf.Len())
			binary.BigEndian.PutUint16(pl[0:2], uint16(x0))
			binary.BigEndian.PutUint16(pl[2:4], uint16(y0))
			binary.BigEndian.PutUint16(pl[4:6], uint16(tw))
			binary.BigEndian.PutUint16(pl[6:8], uint16(th))
			copy(pl[8:], buf.Bytes())
			tiles = append(tiles, pl)
		}
	}

	if count == 0 {
		return nil, nil, nil
	}

	if full || len(e.prev) != len(f.Pix) {
		e.prev = make([]byte, len(f.Pix))
	}
	copy(e.prev, f.Pix)
	e.w, e.h = f.Width, f.Height

	begin := make([]byte, BeginHeaderLen+len(bitmap))
	binary.BigEndian.PutUint16(begin[0:2], uint16(f.Width))
	binary.BigEndian.PutUint16(begin[2:4], uint16(f.Height))
	begin[4] = byte(e.tile)
	binary.BigEndian.PutUint16(begin[5:7], uint16(cols))
	binary.BigEndian.PutUint16(begin[7:9], uint16(rows))
	begin[9] = byte(quality)
	binary.BigEndian.PutUint16(begin[10:12], uint16(count))
	copy(begin[BeginHeaderLen:], bitmap)
	return begin, tiles, nil
}

func (e *Encoder) dirty(f *capture.Frame, x0, y0, tw, th int) bool {
	rowBytes := tw * 4
	for y := y0; y < y0+th; y++ {
		off := y*f.Stride + x0*4
		if !bytes.Equal(f.Pix[off:off+rowBytes], e.prev[off:off+rowBytes]) {
			return true
		}
	}
	return false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
