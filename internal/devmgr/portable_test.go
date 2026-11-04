package devmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortableExportAndMerge(t *testing.T) {
	src := &Manager{}
	src.lib = Library{
		Groups: []Group{
			{ID: "g1", Name: "总部"},
			{ID: "g2", Name: "机房", ParentID: "g1"},
		},
		Devices: []Device{
			{ID: "d1", Name: "PC1", IP: "10.0.0.1", GroupID: "g2", SaveCredential: true, PasswordEnc: "SECRET"},
			{ID: "d2", Name: "PC2", IP: "10.0.0.2"},
		},
	}

	path := filepath.Join(t.TempDir(), "devices.json")
	st, err := src.ExportTo(path)
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if st.Groups != 2 || st.Devices != 2 {
		t.Fatalf("导出条目数不符: %+v", st)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SECRET") {
		t.Fatal("导出文件不应包含密码密文")
	}

	var p Portable
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("导出文件不是合法 JSON: %v", err)
	}

	dst := &Manager{}
	st = dst.merge(p)
	if st.Groups != 2 || st.Devices != 2 || st.Skipped != 0 {
		t.Fatalf("合并条目数不符: %+v", st)
	}

	lib := dst.Snapshot()
	var parent, child Group
	for _, g := range lib.Groups {
		switch g.Name {
		case "总部":
			parent = g
		case "机房":
			child = g
		}
	}
	if child.ParentID != parent.ID {
		t.Fatalf("分组层级未正确重映射: parent=%q child.ParentID=%q", parent.ID, child.ParentID)
	}
	for _, d := range lib.Devices {
		if d.PasswordEnc != "" {
			t.Fatalf("导入后不应带密码密文: %+v", d)
		}
		if d.Name == "PC1" && d.GroupID != child.ID {
			t.Fatalf("设备分组未重映射: %q", d.GroupID)
		}
		if d.ID == "d1" || d.Status != StatusUnknown {
			t.Fatalf("设备 ID/状态未重置: %+v", d)
		}
	}

	// 重复导入应跳过已存在的设备
	st = dst.merge(p)
	if st.Devices != 0 || st.Skipped != 2 {
		t.Fatalf("重复导入统计不符: %+v", st)
	}
}
