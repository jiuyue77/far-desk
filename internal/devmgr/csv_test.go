package devmgr

import "testing"

func TestImportCSV(t *testing.T) {
	m := &Manager{}
	m.lib.Groups = []Group{{ID: "g0", Name: "总部"}}
	m.lib.Devices = []Device{{ID: "d0", Name: "PC0", IP: "10.0.0.1"}}

	data := "\ufeffName,Hostname,Username,Group,Note,Protocol\n" +
		"PC1,10.0.0.2,Administrator,总部/机房,研发机,RDP\n" +
		",10.0.0.3,,总部,,\n" +
		"PC1,10.0.0.2,Administrator,总部/机房,重复,RDP\n" +
		"VNC1,10.0.0.4,,,,VNC\n"
	st, err := m.importCSV([]byte(data))
	if err != nil {
		t.Fatalf("导入 CSV 失败: %v", err)
	}
	if st.Groups != 1 || st.Devices != 2 || st.Skipped != 2 {
		t.Fatalf("导入统计不符: %+v", st)
	}

	var pc1 Device
	for _, d := range m.lib.Devices {
		if d.Name == "PC1" {
			pc1 = d
		}
		if d.PasswordEnc != "" || d.EmptyPassword {
			t.Fatalf("CSV 导入不应带密码: %+v", d)
		}
	}
	if pc1.IP != "10.0.0.2" || pc1.AdminUser != "Administrator" || pc1.Note != "研发机" {
		t.Fatalf("设备字段未正确映射: %+v", pc1)
	}
	var lab Group
	for _, g := range m.lib.Groups {
		if g.Name == "机房" {
			lab = g
		}
	}
	if lab.ParentID != "g0" || pc1.GroupID != lab.ID {
		t.Fatalf("分组路径未正确建立: lab=%+v pc1.GroupID=%q", lab, pc1.GroupID)
	}

	// 重复导入：分组按名称复用，设备全部跳过。
	st, err = m.importCSV([]byte(data))
	if err != nil {
		t.Fatalf("重复导入失败: %v", err)
	}
	if st.Groups != 0 || st.Devices != 0 || st.Skipped != 4 {
		t.Fatalf("重复导入统计不符: %+v", st)
	}
}

func TestImportCSVSemicolonAndFullAddress(t *testing.T) {
	m := &Manager{}
	data := "名称;Full Address;用户名\nPC2;10.0.0.5:3389;admin\n"
	st, err := m.importCSV([]byte(data))
	if err != nil {
		t.Fatalf("导入失败: %v", err)
	}
	if st.Devices != 1 {
		t.Fatalf("导入统计不符: %+v", st)
	}
	d := m.lib.Devices[0]
	if d.IP != "10.0.0.5" || d.AdminUser != "admin" {
		t.Fatalf("字段解析不符: %+v", d)
	}
}

func TestImportCSVMissingHostColumn(t *testing.T) {
	m := &Manager{}
	if _, err := m.importCSV([]byte("Name,Note\nPC1,test\n")); err == nil {
		t.Fatal("缺少主机列时应返回错误")
	}
}
