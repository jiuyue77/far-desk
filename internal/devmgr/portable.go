// 设备库导入导出：换电脑时迁移分组与设备。
//
// 导出文件为 UTF-8 JSON，只含分组与设备的基础信息；
// 保存的密码是 Windows DPAPI 密文，与本机账户绑定，无法跨电脑使用，因此不导出。
package devmgr

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// 导出文件标识与版本
const (
	PortableFormat  = "fardesk-devices"
	PortableVersion = 1
)

// Portable 导出文件结构
type Portable struct {
	Format     string   `json:"format"`
	Version    int      `json:"version"`
	ExportedAt int64    `json:"exportedAt"`
	Groups     []Group  `json:"groups"`
	Devices    []Device `json:"devices"`
}

// PortableStats 导入/导出的条目数
type PortableStats struct {
	Groups  int
	Devices int
	Skipped int // 导入时因同 IP 同名已存在而跳过的设备数
}

// ExportTo 把设备库导出到 path。
func (m *Manager) ExportTo(path string) (PortableStats, error) {
	m.mu.RLock()
	p := Portable{
		Format:     PortableFormat,
		Version:    PortableVersion,
		ExportedAt: time.Now().Unix(),
		Groups:     append([]Group(nil), m.lib.Groups...),
		Devices:    append([]Device(nil), m.lib.Devices...),
	}
	m.mu.RUnlock()

	for i := range p.Devices {
		p.Devices[i].PasswordEnc = ""
		p.Devices[i].Status = ""
	}

	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return PortableStats{}, err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return PortableStats{}, fmt.Errorf("写入 %s 失败: %w", path, err)
	}
	return PortableStats{Groups: len(p.Groups), Devices: len(p.Devices)}, nil
}

// ImportFrom 从 path 导入设备库并合并到当前库。
//
// 分组与设备都会重新分配 ID（避免与现有条目冲突），分组层级保持不变；
// 导入的设备不含密码，首次连接时会提示输入。
func (m *Manager) ImportFrom(path string) (PortableStats, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PortableStats{}, err
	}
	var p Portable
	if err := json.Unmarshal(data, &p); err != nil {
		return PortableStats{}, fmt.Errorf("解析设备库文件失败: %w", err)
	}
	if p.Format != PortableFormat {
		return PortableStats{}, fmt.Errorf("不是 FarDesk 设备库文件")
	}
	if p.Version > PortableVersion {
		return PortableStats{}, fmt.Errorf("设备库版本 %d 高于当前支持的 %d，请升级 FarDesk", p.Version, PortableVersion)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	st := m.merge(p)
	if st.Groups == 0 && st.Devices == 0 && st.Skipped == 0 {
		return st, nil
	}
	if err := m.save(); err != nil {
		return PortableStats{}, err
	}
	return st, nil
}

// merge 把导出数据并入当前库，调用方需持写锁。
func (m *Manager) merge(p Portable) PortableStats {
	var st PortableStats

	// 第一遍：为所有合法分组分配新 ID，记录新旧映射与源父级。
	idMap := make(map[string]string, len(p.Groups))
	parents := make([]string, 0, len(p.Groups))
	start := len(m.lib.Groups)
	for _, g := range p.Groups {
		if trim(g.Name) == "" {
			continue
		}
		ng := Group{ID: newID("g"), Name: trim(g.Name)}
		idMap[g.ID] = ng.ID
		m.lib.Groups = append(m.lib.Groups, ng)
		parents = append(parents, g.ParentID)
		st.Groups++
	}
	// 第二遍：用映射修复父子关系（文件中的分组顺序不保证父级在前）。
	for i, parentID := range parents {
		if parentID == "" {
			continue
		}
		if pid, ok := idMap[parentID]; ok {
			m.lib.Groups[start+i].ParentID = pid
		}
	}

	existing := make(map[string]bool, len(m.lib.Devices))
	for _, d := range m.lib.Devices {
		existing[d.IP+"\x00"+d.Name] = true
	}
	for _, d := range p.Devices {
		d.IP = trim(d.IP)
		if d.IP == "" {
			continue
		}
		if trim(d.Name) == "" {
			d.Name = d.IP
		}
		if existing[d.IP+"\x00"+d.Name] {
			st.Skipped++
			continue
		}
		d.ID = newID("d")
		d.GroupID = idMap[d.GroupID]
		d.PasswordEnc = ""
		d.Status = StatusUnknown
		m.lib.Devices = append(m.lib.Devices, d)
		st.Devices++
	}
	return st
}
