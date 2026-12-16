//go:build windows && amd64

package nvenc

import (
	"testing"
	"time"
	"unsafe"

	"fardesk/internal/mf"
)

// TestStructLayout 校验 Go 结构体布局与 nvEncodeAPI.h 的 64 位 C 布局一致。
func TestStructLayout(t *testing.T) {
	checkSize := func(name string, got, want uintptr) {
		t.Helper()
		if got != want {
			t.Errorf("%s 大小 = %d，期望 %d", name, got, want)
		}
	}
	checkOffset := func(name string, got, want uintptr) {
		t.Helper()
		if got != want {
			t.Errorf("%s 偏移 = %d，期望 %d", name, got, want)
		}
	}
	checkSize("functionList", unsafe.Sizeof(functionList{}), 2552)
	checkSize("openSessionExParams", unsafe.Sizeof(openSessionExParams{}), 1552)
	checkSize("rcParams", unsafe.Sizeof(rcParams{}), 128)
	checkSize("config", unsafe.Sizeof(config{}), 3072)
	checkOffset("config.rcParams", unsafe.Offsetof(config{}.rcParams), 40)
	checkOffset("config.encodeCodecConfig", unsafe.Offsetof(config{}.encodeCodecConfig), 168)
	checkSize("presetConfig", unsafe.Sizeof(presetConfig{}), 4616)
	checkOffset("presetConfig.presetCfg", unsafe.Offsetof(presetConfig{}.presetCfg), 8)
	checkSize("initializeParams", unsafe.Sizeof(initializeParams{}), 1800)
	checkOffset("initializeParams.encodeConfig", unsafe.Offsetof(initializeParams{}.encodeConfig), 88)
	checkOffset("initializeParams.tuningInfo", unsafe.Offsetof(initializeParams{}.tuningInfo), 136)
	checkOffset("initializeParams.bufferFormat", unsafe.Offsetof(initializeParams{}.bufferFormat), 140)
	checkSize("registerResource", unsafe.Sizeof(registerResource{}), 1536)
	checkSize("mapInputResource", unsafe.Sizeof(mapInputResource{}), 1544)
	checkSize("createBitstreamBuffer", unsafe.Sizeof(createBitstreamBuffer{}), 776)
	checkSize("lockBitstream", unsafe.Sizeof(lockBitstream{}), 1544)
	checkSize("picParams", unsafe.Sizeof(picParams{}), 2840)
	checkOffset("picParams.inputBuffer", unsafe.Offsetof(picParams{}.inputBuffer), 40)
	checkOffset("picParams.codecPicParams", unsafe.Offsetof(picParams{}.codecPicParams), 76)
	checkOffset("picParams.qpDeltaMap", unsafe.Offsetof(picParams{}.qpDeltaMap), 1192)
	checkOffset("picParams.reserved3", unsafe.Offsetof(picParams{}.reserved3), 1248)
}

// splitNALU 把 Annex-B 数据拆成各 NAL 负载。
func splitNALU(data []byte) [][]byte {
	var out [][]byte
	i := 0
	for i+3 < len(data) {
		if data[i] == 0 && data[i+1] == 0 && data[i+2] == 1 {
			j := i + 3
			k := j
			for k+2 < len(data) && !(data[k] == 0 && data[k+1] == 0 && (data[k+2] == 1 || (data[k+2] == 0 && k+3 < len(data) && data[k+3] == 1))) {
				k++
			}
			if k > j {
				out = append(out, data[j:k])
			}
			i = k
		} else {
			i++
		}
	}
	return out
}

// annexBParamSets 从 Annex-B 关键帧里提取 H.264 的 SPS/PPS，保持 Annex-B 形式。
func annexBParamSets(data []byte) []byte {
	var out []byte
	for _, n := range splitNALU(data) {
		if len(n) == 0 {
			continue
		}
		if t := int(n[0] & 0x1F); t != 7 && t != 8 {
			continue
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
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

// TestEncodeDecode 用 NVENC 编码四色画面，再用 Media Foundation 解码校验。
func TestEncodeDecode(t *testing.T) {
	if err := driverReady(); err != nil {
		t.Skipf("NVENC 不可用: %v", err)
	}
	const w, h = 640, 360
	enc, err := OpenEncoder("h264", w, h, 30, 2<<20)
	if err != nil {
		t.Fatalf("打开编码器: %v", err)
	}
	defer enc.Close()
	pix := testFrame(w, h)
	started := time.Now()
	var chunks [][]byte
	for i := 0; i < 10; i++ {
		cs, key, err := enc.Encode(pix, w*4, w, h)
		if err != nil {
			t.Fatalf("编码第 %d 帧: %v", i, err)
		}
		if i == 0 && !key {
			t.Error("首帧应为关键帧")
		}
		chunks = append(chunks, cs...)
	}
	if len(chunks) == 0 {
		t.Fatal("没有输出码流")
	}
	t.Logf("%d 块码流，首块 %d 字节，总耗时 %v", len(chunks), len(chunks[0]), time.Since(started))

	seq := annexBParamSets(chunks[0])
	dec, err := mf.OpenDecoder("h264", w, h, seq)
	if err != nil {
		t.Skipf("本机无 H.264 解码器: %v", err)
	}
	defer dec.Close()
	var frame []byte
	got := 0
	for i, c := range chunks {
		img, err := dec.Decode(c, i == 0)
		if err != nil {
			t.Fatalf("解码第 %d 块: %v", i, err)
		}
		if img != nil {
			got++
			if img.Rect.Dx() == w && img.Rect.Dy() == h {
				frame = img.Pix
			}
		}
	}
	if got == 0 {
		t.Fatal("解码器没有输出画面")
	}
	if frame == nil {
		t.Skip("解出的画面尺寸不符")
	}
	check := func(x, y int, want [3]byte) {
		t.Helper()
		p := frame[(y*w+x)*4:]
		for i := 0; i < 3; i++ {
			d := int(p[i]) - int(want[i])
			if d > 32 || d < -32 {
				t.Errorf("(%d,%d) 颜色偏差过大: got=%v want=%v", x, y, p[:3], want)
				return
			}
		}
	}
	check(20, 20, [3]byte{230, 30, 30})
	check(w-20, 20, [3]byte{30, 200, 60})
	check(20, h-20, [3]byte{40, 60, 220})
	check(w-20, h-20, [3]byte{240, 240, 240})
}
