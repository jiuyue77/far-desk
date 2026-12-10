package recording

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestWriterProducesValidAVI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rec.avi")
	w, err := Create(path, 640, 360, 10)
	if err != nil {
		t.Fatalf("创建录制失败: %v", err)
	}
	if w.Width() != 640 || w.Height() != 360 {
		t.Fatalf("尺寸不符: %dx%d", w.Width(), w.Height())
	}
	frames := [][]byte{
		bytes.Repeat([]byte{0xFF}, 100),
		bytes.Repeat([]byte{0xAA}, 101), // 奇数长度，需补 1 字节对齐
		bytes.Repeat([]byte{0x55}, 64),
	}
	for _, f := range frames {
		if err := w.WriteJPEG(f); err != nil {
			t.Fatalf("写入帧失败: %v", err)
		}
	}
	if w.Frames() != len(frames) {
		t.Fatalf("帧数不符: %d", w.Frames())
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭录制失败: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("重复关闭应无副作用: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取录制文件失败: %v", err)
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "AVI " {
		t.Fatalf("RIFF/AVI 标识错误")
	}
	if got := int(binary.LittleEndian.Uint32(data[4:])); got != len(data)-8 {
		t.Fatalf("RIFF 长度未回填: %d，实际 %d", got, len(data)-8)
	}

	avih := bytes.Index(data, []byte("avih"))
	if avih < 0 {
		t.Fatalf("缺少 avih")
	}
	ac := avih + 8
	if got := binary.LittleEndian.Uint32(data[ac+16:]); got != uint32(len(frames)) {
		t.Fatalf("avih 总帧数未回填: %d", got)
	}
	if got := binary.LittleEndian.Uint32(data[ac+32:]); got != 640 {
		t.Fatalf("avih 宽度错误: %d", got)
	}
	if got := binary.LittleEndian.Uint32(data[ac+36:]); got != 360 {
		t.Fatalf("avih 高度错误: %d", got)
	}

	strh := bytes.Index(data, []byte("strh"))
	if strh < 0 {
		t.Fatalf("缺少 strh")
	}
	sc := strh + 8
	if string(data[sc:sc+4]) != "vids" || string(data[sc+4:sc+8]) != "MJPG" {
		t.Fatalf("编码标识错误")
	}
	if got := binary.LittleEndian.Uint32(data[sc+32:]); got != uint32(len(frames)) {
		t.Fatalf("strh 帧数未回填: %d", got)
	}

	movi := bytes.Index(data, []byte("movi"))
	if movi < 0 {
		t.Fatalf("缺少 movi")
	}
	idx1 := bytes.Index(data, []byte("idx1"))
	if idx1 < 0 {
		t.Fatalf("缺少 idx1")
	}
	idxSize := int(binary.LittleEndian.Uint32(data[idx1+4:]))
	if idxSize != len(frames)*16 {
		t.Fatalf("索引条目数不符: %d", idxSize/16)
	}
	for i, f := range frames {
		e := idx1 + 8 + i*16
		if string(data[e:e+4]) != "00dc" {
			t.Fatalf("第 %d 条索引块标识错误", i)
		}
		off := int(binary.LittleEndian.Uint32(data[e+8:]))
		size := int(binary.LittleEndian.Uint32(data[e+12:]))
		if size != len(f) {
			t.Fatalf("第 %d 条索引长度错误: %d", i, size)
		}
		chunk := movi + off
		if string(data[chunk:chunk+4]) != "00dc" {
			t.Fatalf("第 %d 条索引偏移未指向数据块", i)
		}
		if got := int(binary.LittleEndian.Uint32(data[chunk+4:])); got != len(f) {
			t.Fatalf("第 %d 帧块长度错误: %d", i, got)
		}
	}
	// movi 列表长度应覆盖所有块（含奇数字节补位）。
	moviSize := int(binary.LittleEndian.Uint32(data[movi-4:]))
	if got := idx1 - movi; moviSize != got {
		t.Fatalf("movi 长度未回填: %d，实际 %d", moviSize, got)
	}
}

func TestCreateRejectsBadSize(t *testing.T) {
	if _, err := Create(filepath.Join(t.TempDir(), "bad.avi"), 0, 100, 10); err == nil {
		t.Fatalf("尺寸为 0 应报错")
	}
}
