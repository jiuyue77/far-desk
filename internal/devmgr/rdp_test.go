package devmgr

import "testing"

func TestParseRDP(t *testing.T) {
	data := "\ufeffscreen mode id:i:2\r\n" +
		"use multimon:i:1\r\n" +
		"full address:s:10.0.0.8:3389\r\n" +
		"username:s:CONTOSO\\admin\r\n" +
		"audiomode:i:0\r\n" +
		"redirectclipboard:i:1\r\n" +
		"drivestoredirect:s:*\r\n" +
		"password 51:b:0102030405\r\n"
	host, user, err := parseRDP([]byte(data))
	if err != nil {
		t.Fatalf("解析 RDP 失败: %v", err)
	}
	if host != "10.0.0.8:3389" {
		t.Fatalf("full address 解析错误: %q", host)
	}
	if user != "CONTOSO\\admin" {
		t.Fatalf("username 解析错误: %q", user)
	}
	if got := normalizeHost(host); got != "10.0.0.8" {
		t.Fatalf("目标地址归一化错误: %q", got)
	}
}

func TestImportRDP(t *testing.T) {
	m := &Manager{}
	m.lib.Devices = []Device{{ID: "d0", Name: "旧设备", IP: "10.0.0.9"}}

	if st, err := m.importRDP("同机", "10.0.0.9", ""); err != nil {
		t.Fatalf("导入 .rdp 失败: %v", err)
	} else if st.Devices != 0 || st.Skipped != 1 {
		t.Fatalf("同 IP 且无新信息应跳过: %+v", st)
	}
	if m.lib.Devices[0].Name != "旧设备" {
		t.Fatalf("跳过时不应改动已有设备: %+v", m.lib.Devices[0])
	}

	if st, err := m.importRDP("同机", "10.0.0.9", "admin"); err != nil {
		t.Fatalf("导入 .rdp 失败: %v", err)
	} else if st.Devices != 1 || st.Skipped != 0 {
		t.Fatalf("同 IP 设备应补全用户名: %+v", st)
	}
	if m.lib.Devices[0].AdminUser != "admin" {
		t.Fatalf("同 IP 设备未补全用户名: %+v", m.lib.Devices[0])
	}

	st, err := m.importRDP("研发机", "10.0.0.10", "administrator")
	if err != nil {
		t.Fatalf("导入 .rdp 失败: %v", err)
	}
	if st.Devices != 1 || st.Skipped != 0 {
		t.Fatalf("导入统计不符: %+v", st)
	}
	last := m.lib.Devices[len(m.lib.Devices)-1]
	if last.IP != "10.0.0.10" || last.Name != "研发机" || last.AdminUser != "administrator" {
		t.Fatalf("设备字段未正确映射: %+v", last)
	}
	if last.PasswordEnc != "" || last.EmptyPassword {
		t.Fatalf(".rdp 导入不应带密码: %+v", last)
	}
}

func TestRDPDeviceName(t *testing.T) {
	if got := rdpDeviceName(`C:\Users\me\Desktop\机房-Jump.rdp`, "10.0.0.2"); got != "机房-Jump" {
		t.Fatalf("文件名应作为设备名: %q", got)
	}
	if got := rdpDeviceName(`C:\Users\me\Desktop\Default.rdp`, "10.0.0.2"); got != "10.0.0.2" {
		t.Fatalf("Default.rdp 应退回主机地址: %q", got)
	}
}
