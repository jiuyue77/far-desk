package devmgr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ImportRDP 从 Windows 远程桌面连接（.rdp）文件导入一台设备。
//
// 只取目标地址（full address）与登录用户名（username）：.rdp 里的密码是 DPAPI
// 密文并绑定原账户，一律忽略；显示（screen mode id / use multimon）、音频
// （audiomode）、剪贴板与驱动器重定向等选项由 FarDesk 的会话设置控制，
// 语义与 RDP 不同，不做映射。已存在同 IP 设备时跳过。
func (m *Manager) ImportRDP(path string) (PortableStats, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PortableStats{}, err
	}
	host, user, err := parseRDP(data)
	if err != nil {
		return PortableStats{}, err
	}
	host = normalizeHost(host)
	if host == "" {
		return PortableStats{}, fmt.Errorf("RDP 文件缺少 full address（目标地址）")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := m.importRDP(rdpDeviceName(path, host), host, user)
	if err != nil || st.Devices == 0 {
		return st, err
	}
	if err := m.save(); err != nil {
		return PortableStats{}, err
	}
	return st, nil
}

// importRDP 把解析结果并入设备库，调用方需持写锁。
// .rdp 代表一台远程桌面主机，导入的设备默认为 RDP 连接方式；
// 已存在同 IP 设备时改为 RDP 方式并补全用户名，避免重复添加。
func (m *Manager) importRDP(name, host, user string) (PortableStats, error) {
	user = strings.TrimSpace(user)
	for i := range m.lib.Devices {
		if !strings.EqualFold(m.lib.Devices[i].IP, host) {
			continue
		}
		changed := m.lib.Devices[i].ConnMode != ModeRDP
		if user != "" && strings.TrimSpace(m.lib.Devices[i].AdminUser) == "" {
			m.lib.Devices[i].AdminUser = user
			changed = true
		}
		if changed {
			m.lib.Devices[i].ConnMode = ModeRDP
			return PortableStats{Devices: 1}, nil
		}
		return PortableStats{Skipped: 1}, nil
	}
	d := Device{IP: host, Name: name, AdminUser: user, ConnMode: ModeRDP}
	if !m.addDevice(d, m.deviceIndex()) {
		return PortableStats{Skipped: 1}, nil
	}
	return PortableStats{Devices: 1}, nil
}

// rdpDeviceName 设备名优先用文件名（用户通常按电脑用途命名 .rdp），
// 文件名无意义时退回主机地址。
func rdpDeviceName(path, host string) string {
	base := strings.TrimSpace(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	if base == "" || strings.EqualFold(base, "default") {
		return host
	}
	return base
}

// parseRDP 解析 .rdp 的「key:type:value」文本，返回目标地址与用户名。
// 注释、节名与空行忽略；键名大小写不敏感。
func parseRDP(data []byte) (host, user string, err error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	sawLine := false
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") ||
			strings.HasPrefix(line, "[") {
			continue
		}
		sawLine = true
		parts := strings.SplitN(line, ":", 3)
		if len(parts) < 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(parts[0]))
		value := strings.TrimSpace(parts[len(parts)-1])
		switch key {
		case "full address":
			host = value
		case "username":
			user = value
		}
	}
	if !sawLine {
		return "", "", fmt.Errorf("不是有效的 RDP 文件")
	}
	return host, user, nil
}
