//go:build windows

package mf

import (
	"errors"
	"fmt"
	"image"
	"testing"
)

var (
	errNoOutput = errors.New("编码器没有输出")
	errNoFrame  = errors.New("未解出画面")
	errSize     = errors.New("解码尺寸与编码尺寸不一致")
)

type colorError struct {
	x, y int
	got  []byte
	want [3]byte
}

func (e *colorError) Error() string {
	return fmt.Sprintf("(%d,%d) 颜色偏差过大: got=%v want=%v", e.x, e.y, e.got, e.want)
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// TestProbe 打印本机硬件编码器与解码器，用于确认编解码测试的前提。
func TestProbe(t *testing.T) {
	t.Logf("encoders=%v decoders=%v", ProbeEncoders(), ProbeDecoders())
}

func testFrame(w, h int) []byte {
	pix := make([]byte, w*h*4)
	fill := func(x0, y0, x1, y1 int, r, g, b byte) {
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				p := pix[(y*w+x)*4:]
				p[0], p[1], p[2], p[3] = r, g, b, 255
			}
		}
	}
	fill(0, 0, w/2, h/2, 230, 30, 30)
	fill(w/2, 0, w, h/2, 30, 200, 60)
	fill(0, h/2, w/2, h, 40, 60, 220)
	fill(w/2, h/2, w, h, 240, 240, 240)
	return pix
}

func annexB(avcc []byte) []byte {
	var out []byte
	for off := 0; off+4 <= len(avcc); {
		n := int(uint32(avcc[off])<<24 | uint32(avcc[off+1])<<16 | uint32(avcc[off+2])<<8 | uint32(avcc[off+3]))
		off += 4
		if n <= 0 || off+n > len(avcc) {
			return avcc
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, avcc[off:off+n]...)
		off += n
	}
	return out
}

// TestEncodeDecode 编码一块四色画面，再用系统解码器解回并比对颜色。
func TestEncodeDecode(t *testing.T) {
	const w, h = 640, 360
	if !contains(ProbeDecoders(), "h264") {
		t.Skip("系统没有 H.264 解码器")
	}
	cases := []struct {
		name     string
		hardware bool
	}{
		{"software", false},
		{"hardware", true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			enc, err := OpenEncoder("h264", tc.hardware, w, h, 30, BitrateFor(w, h, 30, 90))
			if err != nil {
				if tc.hardware {
					t.Skipf("本机硬件编码器不可用: %v", err)
				}
				t.Fatalf("打开编码器: %v", err)
			}
			defer enc.Close()
			if err := verifyFanout(enc, w, h); err != nil {
				if tc.hardware {
					t.Skipf("本机硬件编码器无法出流: %v", err)
				}
				t.Fatal(err)
			}
		})
	}
}

// verifyFanout 跑通编码 → 解码 → 颜色校验。
func verifyFanout(enc *Encoder, w, h int) error {
	pix := testFrame(w, h)
	var chunks [][]byte
	for i := 0; i < 10; i++ {
		cs, _, err := enc.Encode(pix, w*4, w, h)
		if err != nil {
			return err
		}
		chunks = append(chunks, cs...)
	}
	if len(chunks) == 0 {
		return errNoOutput
	}
	dec, err := OpenDecoder("h264", w, h, paramSets(chunks[0]))
	if err != nil {
		return err
	}
	defer dec.Close()
	var frame *image.RGBA
	for _, c := range chunks {
		img, err := dec.Decode(c, true)
		if err != nil {
			return err
		}
		if img != nil {
			frame = img
		}
	}
	if frame == nil {
		frame = dec.flush()
	}
	if frame == nil {
		return errNoFrame
	}
	if frame.Rect.Dx() != w || frame.Rect.Dy() != h {
		return errSize
	}
	check := func(x, y int, want [3]byte) error {
		p := frame.Pix[(y*w+x)*4:]
		for i := 0; i < 3; i++ {
			if d := int(p[i]) - int(want[i]); d > 24 || d < -24 {
				return &colorError{x, y, p[:3], want}
			}
		}
		return nil
	}
	if err := check(20, 20, [3]byte{230, 30, 30}); err != nil {
		return err
	}
	if err := check(w-20, 20, [3]byte{30, 200, 60}); err != nil {
		return err
	}
	if err := check(20, h-20, [3]byte{40, 60, 220}); err != nil {
		return err
	}
	return check(w-20, h-20, [3]byte{240, 240, 240})
}

func paramSets(avcc []byte) []byte {
	var out []byte
	forEachNAL(annexB(avcc), func(nal []byte) {
		if isParamSet("h264", nal) {
			out = append(out, 0, 0, 0, 1)
			out = append(out, nal...)
		}
	})
	return out
}
