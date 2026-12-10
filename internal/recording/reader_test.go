package recording

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestWriterReaderRoundTrip 写入若干帧后按索引读回，校验头部信息与帧内容。
func TestWriterReaderRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roundtrip.avi")
	w, err := Create(path, 64, 48, 10)
	if err != nil {
		t.Fatalf("创建录制失败: %v", err)
	}
	frames := [][]byte{[]byte("frame-1"), []byte("frame-2"), []byte("frame-3")}
	for _, f := range frames {
		if err := w.WriteJPEG(f); err != nil {
			t.Fatalf("写入帧失败: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭录制失败: %v", err)
	}

	r, err := Open(path)
	if err != nil {
		t.Fatalf("打开录制失败: %v", err)
	}
	defer r.Close()
	if r.FPS != 10 || r.Width != 64 || r.Height != 48 {
		t.Fatalf("头部信息不符: fps=%d %dx%d", r.FPS, r.Width, r.Height)
	}
	if r.Frames != len(frames) {
		t.Fatalf("帧数不符: %d", r.Frames)
	}
	for i, want := range frames {
		got, err := r.Frame(i)
		if err != nil {
			t.Fatalf("读取第 %d 帧失败: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("第 %d 帧内容不符: %q", i, got)
		}
	}
}

// TestReaderWithoutIndex 去掉 idx1 后应能顺序扫描 movi 块补齐帧索引。
func TestReaderWithoutIndex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "noindex.avi")
	w, err := Create(path, 32, 32, 10)
	if err != nil {
		t.Fatalf("创建录制失败: %v", err)
	}
	for _, f := range [][]byte{[]byte("a"), []byte("bb"), []byte("ccc")} {
		if err := w.WriteJPEG(f); err != nil {
			t.Fatalf("写入帧失败: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭录制失败: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取文件失败: %v", err)
	}
	// 每帧索引 16 字节，加上 idx1 的 8 字节头。
	cut := 8 + 3*16
	if len(data) <= cut {
		t.Fatalf("文件长度异常: %d", len(data))
	}
	trimmed := filepath.Join(dir, "trimmed.avi")
	if err := os.WriteFile(trimmed, data[:len(data)-cut], 0o644); err != nil {
		t.Fatalf("写入截断文件失败: %v", err)
	}

	r, err := Open(trimmed)
	if err != nil {
		t.Fatalf("打开截断录制失败: %v", err)
	}
	defer r.Close()
	if r.Frames != 3 {
		t.Fatalf("顺序扫描帧数不符: %d", r.Frames)
	}
	got, err := r.Frame(2)
	if err != nil {
		t.Fatalf("读取末帧失败: %v", err)
	}
	if string(got) != "ccc" {
		t.Fatalf("末帧内容不符: %q", got)
	}
}
