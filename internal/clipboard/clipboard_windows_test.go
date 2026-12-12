//go:build windows

package clipboard

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

// readUTF16 从 data 的 off 处读出一个以 NUL 结尾的 UTF-16 字符串，返回字符串与下一项偏移。
func readUTF16(t *testing.T, data []byte, off int) (string, int) {
	t.Helper()
	var units []uint16
	for {
		if off+2 > len(data) {
			t.Fatalf("UTF-16 字符串未以 NUL 结尾: off=%d len=%d", off, len(data))
		}
		u := binary.LittleEndian.Uint16(data[off:])
		off += 2
		if u == 0 {
			return string(utf16.Decode(units)), off
		}
		units = append(units, u)
	}
}

func TestDropFilesDataLayout(t *testing.T) {
	paths := []string{`C:\Temp\a.txt`, `C:\Temp\目录 b`}
	data, err := dropFilesData(paths)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if len(data) < 20 {
		t.Fatalf("负载过短: %d", len(data))
	}
	// DROPFILES：pFiles=20、pt=(0,0)、fNC=0、fWide=1。
	if got := binary.LittleEndian.Uint32(data[0:4]); got != 20 {
		t.Errorf("pFiles = %d，期望 20", got)
	}
	if got := binary.LittleEndian.Uint32(data[16:20]); got != 1 {
		t.Errorf("fWide = %d，期望 1", got)
	}
	off := 20
	for _, want := range paths {
		got, next := readUTF16(t, data, off)
		if got != want {
			t.Errorf("第 %d 项 = %q，期望 %q", off, got, want)
		}
		off = next
	}
	// 列表末尾的双 NUL：上一项的 NUL 之后还应有一个空字符串结束列表。
	if rest := data[off:]; len(rest) != 2 || rest[0] != 0 || rest[1] != 0 {
		t.Errorf("末尾未以双 NUL 结束: % x", rest)
	}
}

func TestDropFilesDataRejectsUnencodable(t *testing.T) {
	// 含 NUL 的路径无法用 UTF16FromString 编码，必须返回错误而不是写出坏数据。
	if _, err := dropFilesData([]string{"C:\\Temp\\a\x00b"}); err == nil {
		t.Fatal("含 NUL 的路径应返回错误")
	}
}

func TestDibToImage32(t *testing.T) {
	// 2x2、32 位 BI_RGB、自下而上：首行（文件里第一行）是图像最下面一行。
	const w, h = 2, 2
	stride := w * 4
	raw := make([]byte, 40+stride*h)
	binary.LittleEndian.PutUint32(raw[0:4], 40)
	binary.LittleEndian.PutUint32(raw[4:8], w)
	binary.LittleEndian.PutUint32(raw[8:12], h)
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 32)
	// BGRA：底行左=蓝、右=绿；顶行左=红、右=白。
	pixels := []byte{
		255, 0, 0, 0, 0, 255, 0, 0, // 底行
		0, 0, 255, 0, 255, 255, 255, 0, // 顶行
	}
	copy(raw[40:], pixels)

	img, ok := dibToImage(raw)
	if !ok {
		t.Fatal("解析 32 位 DIB 失败")
	}
	if img.Rect.Dx() != w || img.Rect.Dy() != h {
		t.Fatalf("尺寸 = %v，期望 %dx%d", img.Rect, w, h)
	}
	checks := []struct {
		x, y    int
		r, g, b byte
	}{
		{0, 0, 255, 0, 0}, // 左上：红
		{1, 0, 255, 255, 255},
		{0, 1, 0, 0, 255},
		{1, 1, 0, 255, 0},
	}
	for _, c := range checks {
		off := img.PixOffset(c.x, c.y)
		if img.Pix[off] != c.r || img.Pix[off+1] != c.g || img.Pix[off+2] != c.b {
			t.Errorf("像素 (%d,%d) = % x，期望 % x", c.x, c.y, img.Pix[off:off+3], []byte{c.r, c.g, c.b})
		}
		// BI_RGB 的 alpha 未定义，统一按不透明处理。
		if img.Pix[off+3] != 0xFF {
			t.Errorf("像素 (%d,%d) alpha = %d，期望 255", c.x, c.y, img.Pix[off+3])
		}
	}
}

func TestDibToImageRejectsUnsupported(t *testing.T) {
	// 8 位调色板图不支持，应返回 false 而不是越界读取。
	raw := make([]byte, 40+4)
	binary.LittleEndian.PutUint32(raw[0:4], 40)
	binary.LittleEndian.PutUint32(raw[4:8], 2)
	binary.LittleEndian.PutUint32(raw[8:12], 2)
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 8)
	if _, ok := dibToImage(raw); ok {
		t.Fatal("8 位 DIB 应被拒绝")
	}
	// 截断的像素数据同样要拒绝。
	if _, ok := dibToImage(raw[:40]); ok {
		t.Fatal("像素数据不足应被拒绝")
	}
}
