package xfer

import (
	"os"
	"path/filepath"
	"testing"

	"fardesk/internal/proto"
)

// TestChunkOffsetRoundTrip64Bit 确认分块偏移使用 64 位，可承载 4GB 以上文件。
func TestChunkOffsetRoundTrip64Bit(t *testing.T) {
	off := int64(5) << 30 // 5GB
	data := []byte("hello")
	p := encodeChunk(7, 3, off, data)
	id, idx, gotOff, sum, got, err := decodeChunk(p)
	if err != nil {
		t.Fatalf("decodeChunk: %v", err)
	}
	if id != 7 || idx != 3 || gotOff != off {
		t.Fatalf("字段不匹配: id=%d idx=%d off=%d", id, idx, gotOff)
	}
	if sum == 0 || string(got) != string(data) {
		t.Fatalf("数据或校验不一致")
	}
}

// TestApplyConflictRename 同名文件与目录在同名策略下追加序号并保持一致层级。
func TestApplyConflictRename(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := []proto.XferFile{
		{Target: filepath.Join(root, "d"), Dir: true},
		{Target: filepath.Join(root, "d", "x.txt")},
	}
	out := ApplyConflict(files, "rename")
	if out[0].Target != filepath.Join(root, "d (1)") {
		t.Fatalf("目录未改名: %s", out[0].Target)
	}
	if out[1].Target != filepath.Join(root, "d (1)", "x.txt") {
		t.Fatalf("子项未跟随目录改名: %s", out[1].Target)
	}
}

// TestApplyConflictSkip 已存在的目标标记 Skip，不覆盖原文件。
func TestApplyConflictSkip(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "a.txt")
	if err := os.WriteFile(existing, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := ApplyConflict([]proto.XferFile{{Target: existing}, {Target: filepath.Join(root, "b.txt")}}, "skip")
	if !out[0].Skip {
		t.Fatalf("同名文件未标记跳过")
	}
	if out[1].Skip {
		t.Fatalf("不存在文件不应跳过")
	}
}
