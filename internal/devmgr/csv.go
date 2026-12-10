package devmgr

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"os"
	"strings"
)

// csvColumn 地址簿 CSV 的语义列。不同软件导出的表头不同，按别名统一映射。
type csvColumn int

const (
	csvName csvColumn = iota
	csvHost
	csvUser
	csvGroup
	csvNote
	csvProtocol
)

// csvAliases 表头别名，键为去掉空格/下划线/连字符后的小写表头。
var csvAliases = map[string]csvColumn{
	"name": csvName, "名称": csvName, "设备名": csvName, "connectionname": csvName,
	"hostname": csvHost, "host": csvHost, "ip": csvHost, "ipaddress": csvHost,
	"fulladdress": csvHost, "地址": csvHost, "主机": csvHost, "主机名": csvHost, "ip地址": csvHost,
	"username": csvUser, "user": csvUser, "用户名": csvUser, "账号": csvUser,
	"group": csvGroup, "folder": csvGroup, "parent": csvGroup,
	"分组": csvGroup, "组": csvGroup, "目录": csvGroup,
	"note": csvNote, "notes": csvNote, "description": csvNote, "备注": csvNote, "描述": csvNote,
	"protocol": csvProtocol, "协议": csvProtocol,
}

// ImportCSV 从通用地址簿 CSV 导入设备与分组：按表头识别列，未识别的列忽略，
// 密码列不导入。支持 mRemoteNG / RDP 管理器等导出的 CSV。
func (m *Manager) ImportCSV(path string) (PortableStats, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PortableStats{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := m.importCSV(data)
	if err != nil {
		return PortableStats{}, err
	}
	if st.Groups == 0 && st.Devices == 0 && st.Skipped == 0 {
		return st, nil
	}
	if err := m.save(); err != nil {
		return PortableStats{}, err
	}
	return st, nil
}

// importCSV 解析并合并 CSV，调用方需持写锁。
func (m *Manager) importCSV(data []byte) (PortableStats, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.Comma = detectSeparator(data)
	rows, err := r.ReadAll()
	if err != nil {
		return PortableStats{}, fmt.Errorf("解析 CSV 失败: %w", err)
	}
	if len(rows) < 2 {
		return PortableStats{}, fmt.Errorf("CSV 没有数据行")
	}

	cols := make(map[csvColumn]int, len(csvAliases))
	for i, head := range rows[0] {
		if c, ok := csvAliases[normalizeHeader(head)]; ok {
			if _, exists := cols[c]; !exists {
				cols[c] = i
			}
		}
	}
	hostIdx, ok := cols[csvHost]
	if !ok {
		return PortableStats{}, fmt.Errorf("CSV 缺少主机 / IP 列")
	}

	var st PortableStats
	existing := m.deviceIndex()
	groupIDs := make(map[string]string)
	for _, row := range rows[1:] {
		host := normalizeHost(cell(row, hostIdx))
		if host == "" {
			continue
		}
		if idx, ok := cols[csvProtocol]; ok {
			proto := strings.ToUpper(strings.TrimSpace(cell(row, idx)))
			if proto != "" && !strings.HasPrefix(proto, "RDP") {
				st.Skipped++
				continue
			}
		}
		d := Device{IP: host}
		if idx, ok := cols[csvName]; ok {
			d.Name = strings.TrimSpace(cell(row, idx))
		}
		if idx, ok := cols[csvUser]; ok {
			d.AdminUser = strings.TrimSpace(cell(row, idx))
		}
		if idx, ok := cols[csvNote]; ok {
			d.Note = strings.TrimSpace(cell(row, idx))
		}
		if !m.addDevice(d, existing) {
			st.Skipped++
			continue
		}
		st.Devices++
		if idx, ok := cols[csvGroup]; ok {
			path := strings.TrimSpace(cell(row, idx))
			if path != "" {
				id, created := m.ensureGroupPath(path, groupIDs)
				m.lib.Devices[len(m.lib.Devices)-1].GroupID = id
				st.Groups += created
			}
		}
	}
	return st, nil
}

// ensureGroupPath 按 "总部/机房" 形式查找或创建分组，返回末级分组 ID 与新建数量。
func (m *Manager) ensureGroupPath(path string, cache map[string]string) (string, int) {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	parentID, created := "", 0
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		key := parentID + "\x00" + strings.ToLower(name)
		if id, ok := cache[key]; ok {
			parentID = id
			continue
		}
		id := ""
		for _, g := range m.lib.Groups {
			if g.ParentID == parentID && strings.EqualFold(g.Name, name) {
				id = g.ID
				break
			}
		}
		if id == "" {
			g := Group{ID: newID("g"), Name: name, ParentID: parentID}
			m.lib.Groups = append(m.lib.Groups, g)
			id = g.ID
			created++
		}
		cache[key] = id
		parentID = id
	}
	return parentID, created
}

// detectSeparator 统计首行引号外的逗号/分号/制表符，取出现最多的一种，默认逗号。
func detectSeparator(data []byte) rune {
	line := data
	if i := bytes.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	counts := map[rune]int{}
	quoted := false
	for _, r := range string(line) {
		switch {
		case r == '"':
			quoted = !quoted
		case !quoted && (r == ',' || r == ';' || r == '\t'):
			counts[r]++
		}
	}
	best, max := ',', counts[',']
	for _, r := range []rune{';', '\t'} {
		if counts[r] > max {
			best, max = r, counts[r]
		}
	}
	return best
}

// normalizeHeader 去掉表头中的空格、下划线与连字符并转小写，便于匹配别名。
func normalizeHeader(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer(" ", "", "_", "", "-", "", "\u3000", "").Replace(s)
}

// normalizeHost 去掉主机列可能携带的端口与方括号。
func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.Trim(host, "[]")
	if strings.Count(host, ":") == 1 {
		if i := strings.IndexByte(host, ':'); i > 0 {
			host = host[:i]
		}
	}
	return strings.TrimSpace(host)
}

func cell(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return row[idx]
}
