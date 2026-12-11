// Package devmgr 管理本地设备库：多级分组、自定义名称、在线状态探测。
//
// 数据保存在 %APPDATA%\FarDesk\devices.json；密码以 DPAPI 密文保存。
package devmgr

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"fardesk/internal/store"
)

// 在线状态
const (
	StatusConnected = "connected" // 已连接
	StatusOnline    = "online"    // 在线（探测成功）
	StatusOffline   = "offline"   // 离线
	StatusUnknown   = "unknown"   // 未探测
)

// Group 设备分组（parentId 为空表示根级）
type Group struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parentId"`
}

// 设备连接方式
const (
	// ModeDirect 自研方式（配对码直连或自动推送后回连）
	ModeDirect = ""
	// ModeRDP Windows 远程桌面（外部 mstsc 窗口，目标机需开启 3389）
	ModeRDP = "rdp"
)

// Device 设备
type Device struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	IP             string `json:"ip"`
	AdminUser      string `json:"adminUser,omitempty"`
	GroupID        string `json:"groupId,omitempty"`
	SaveCredential bool   `json:"saveCredential"`
	// EmptyPassword 已确认该设备使用空密码（SaveCredential 时才会置位）
	EmptyPassword bool   `json:"emptyPassword,omitempty"`
	PasswordEnc   string `json:"passwordEnc,omitempty"`
	Note          string `json:"note,omitempty"`
	LastConnected int64  `json:"lastConnected,omitempty"`
	// Prepared 目标机已由受控端完成远程登录策略设置，直接推送应可成功
	Prepared bool `json:"prepared,omitempty"`
	// Hostname 目标机计算机名，多会话时用它关联回连的 agent（多网卡时出口 IP 可能不同）
	Hostname string `json:"hostname,omitempty"`
	// DeviceCode 受控端上报的设备码，用于核对目标机；空表示尚未连接或旧版 agent
	DeviceCode string `json:"deviceCode,omitempty"`
	// DisplayIndex 上次使用的显示器序号，连接时自动切到该显示器
	DisplayIndex int `json:"displayIndex,omitempty"`
	// ConnectKeyEnc 无人值守配对密码（目标机本机配对密码）密文，DPAPI 加密
	ConnectKeyEnc string `json:"connectKeyEnc,omitempty"`
	// CtrlPort 目标机无人值守控制端口，0 表示默认 48733
	CtrlPort int `json:"ctrlPort,omitempty"`
	// ConnMode 连接方式：空为自研方式，rdp 为 Windows 远程桌面（外部 mstsc）
	ConnMode string `json:"connMode,omitempty"`
	// Edition 目标机 Windows 版本标识（如 Core 家庭版 / Professional 专业版），由受控端上报
	Edition string `json:"edition,omitempty"`
	// LastCheckAt/Summary/Advice 最近一次连接前自检的时间、结论与修复建议
	LastCheckAt      string `json:"lastCheckAt,omitempty"`
	LastCheckSummary string `json:"lastCheckSummary,omitempty"`
	LastCheckAdvice  string `json:"lastCheckAdvice,omitempty"`
	// ConnectKey 运行时明文，不持久化
	ConnectKey string `json:"-"`

	// Status 运行时状态，不持久化
	Status string `json:"-"`
}

// Library 设备库根结构
type Library struct {
	Groups  []Group  `json:"groups"`
	Devices []Device `json:"devices"`
}

// Manager 设备库管理器（并发安全）
type Manager struct {
	mu  sync.RWMutex
	lib Library
}

const fileName = "devices.json"

// Load 读取设备库；文件不存在时返回空库。
func Load() (*Manager, error) {
	m := &Manager{}
	if err := store.LoadJSON(fileName, &m.lib); err != nil {
		// 文件不存在属正常情况
		m.lib = Library{}
	}
	for i := range m.lib.Devices {
		m.lib.Devices[i].Status = StatusUnknown
	}
	return m, nil
}

// Snapshot 返回设备库副本
func (m *Manager) Snapshot() Library {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := Library{
		Groups:  append([]Group(nil), m.lib.Groups...),
		Devices: append([]Device(nil), m.lib.Devices...),
	}
	return out
}

func (m *Manager) save() error {
	return store.SaveJSON(fileName, m.lib)
}

// GroupByID 查找分组
func (l Library) GroupByID(id string) (Group, bool) {
	for _, g := range l.Groups {
		if g.ID == id {
			return g, true
		}
	}
	return Group{}, false
}

// DeviceByID 查找设备
func (l Library) DeviceByID(id string) (Device, bool) {
	for _, d := range l.Devices {
		if d.ID == id {
			return d, true
		}
	}
	return Device{}, false
}

// Children 返回某分组的直接子分组；parentID 为空表示根级。
func (l Library) Children(parentID string) []Group {
	var out []Group
	for _, g := range l.Groups {
		if g.ParentID == parentID {
			out = append(out, g)
		}
	}
	return out
}

// DevicesIn 返回某分组内的设备；groupID 为空表示未分组。
func (l Library) DevicesIn(groupID string) []Device {
	var out []Device
	for _, d := range l.Devices {
		if d.GroupID == groupID {
			out = append(out, d)
		}
	}
	return out
}

func newID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// AddGroup 新增分组
func (m *Manager) AddGroup(name, parentID string) (Group, error) {
	name = trim(name)
	if name == "" {
		return Group{}, fmt.Errorf("分组名称不能为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if parentID != "" {
		if _, ok := m.lib.GroupByID(parentID); !ok {
			return Group{}, fmt.Errorf("上级分组不存在")
		}
	}
	g := Group{ID: newID("g"), Name: name, ParentID: parentID}
	m.lib.Groups = append(m.lib.Groups, g)
	return g, m.save()
}

// RenameGroup 重命名分组
func (m *Manager) RenameGroup(id, name string) error {
	name = trim(name)
	if name == "" {
		return fmt.Errorf("分组名称不能为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Groups {
		if m.lib.Groups[i].ID == id {
			m.lib.Groups[i].Name = name
			return m.save()
		}
	}
	return fmt.Errorf("分组不存在")
}

// DeleteGroup 删除分组及其子分组；组内设备变为未分组。
func (m *Manager) DeleteGroup(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.lib.GroupByID(id); !ok {
		return fmt.Errorf("分组不存在")
	}
	remove := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for _, g := range m.lib.Groups {
			if g.ParentID != "" && remove[g.ParentID] && !remove[g.ID] {
				remove[g.ID] = true
				changed = true
			}
		}
	}
	groups := m.lib.Groups[:0]
	for _, g := range m.lib.Groups {
		if !remove[g.ID] {
			groups = append(groups, g)
		}
	}
	m.lib.Groups = groups
	for i := range m.lib.Devices {
		if remove[m.lib.Devices[i].GroupID] {
			m.lib.Devices[i].GroupID = ""
		}
	}
	return m.save()
}

// AddDevice 新增设备；password 非空时按 SaveCredential 决定是否加密保存。
func (m *Manager) AddDevice(d Device, password string) (Device, error) {
	d.IP = trim(d.IP)
	if d.IP == "" {
		return Device{}, fmt.Errorf("IP 地址不能为空")
	}
	if trim(d.Name) == "" {
		d.Name = d.IP
	}
	if d.ID == "" {
		d.ID = newID("d")
	}
	d.Status = StatusUnknown
	if err := applyPassword(&d, password); err != nil {
		return Device{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if d.GroupID != "" {
		if _, ok := m.lib.GroupByID(d.GroupID); !ok {
			d.GroupID = ""
		}
	}
	m.lib.Devices = append(m.lib.Devices, d)
	return d, m.save()
}

// UpdateDevice 更新设备；passwordChanged 为 true 时用新密码覆盖保存的凭据。
func (m *Manager) UpdateDevice(d Device, password string, passwordChanged bool) error {
	d.IP = trim(d.IP)
	if d.IP == "" {
		return fmt.Errorf("IP 地址不能为空")
	}
	if trim(d.Name) == "" {
		d.Name = d.IP
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := -1
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == d.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("设备不存在")
	}
	old := m.lib.Devices[idx]
	d.Status = old.Status
	d.LastConnected = old.LastConnected
	if passwordChanged {
		if err := applyPassword(&d, password); err != nil {
			return err
		}
	} else {
		d.PasswordEnc = old.PasswordEnc
		d.EmptyPassword = old.EmptyPassword
		if !d.SaveCredential {
			d.PasswordEnc = ""
			d.EmptyPassword = false
		}
	}
	if d.GroupID != "" {
		if _, ok := m.lib.GroupByID(d.GroupID); !ok {
			d.GroupID = ""
		}
	}
	m.lib.Devices[idx] = d
	return m.save()
}

func applyPassword(d *Device, password string) error {
	if !d.SaveCredential {
		d.PasswordEnc = ""
		d.EmptyPassword = false
		return nil
	}
	if password == "" {
		// 空密码也是有效凭据（目标机允许空密码网络登录时），单独记一个标记，
		// 避免下次连接又被当成「未保存密码」重新弹框。
		d.PasswordEnc = ""
		d.EmptyPassword = true
		return nil
	}
	enc, err := store.Protect(password)
	if err != nil {
		return err
	}
	d.PasswordEnc = enc
	d.EmptyPassword = false
	return nil
}

// DeleteDevice 删除设备
func (m *Manager) DeleteDevice(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	devices := m.lib.Devices[:0]
	found := false
	for _, d := range m.lib.Devices {
		if d.ID == id {
			found = true
			continue
		}
		devices = append(devices, d)
	}
	if !found {
		return fmt.Errorf("设备不存在")
	}
	m.lib.Devices = devices
	return m.save()
}

// MoveDevice 移动设备到指定分组（空字符串表示未分组）
func (m *Manager) MoveDevice(id, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if groupID != "" {
		if _, ok := m.lib.GroupByID(groupID); !ok {
			return fmt.Errorf("分组不存在")
		}
	}
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == id {
			m.lib.Devices[i].GroupID = groupID
			return m.save()
		}
	}
	return fmt.Errorf("设备不存在")
}

// SetStatus 更新运行时状态（不落盘）
func (m *Manager) SetStatus(id, status string) {
	m.mu.Lock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == id {
			m.lib.Devices[i].Status = status
			break
		}
	}
	m.mu.Unlock()
}

// SetHostname 记录目标机计算机名。
func (m *Manager) SetHostname(id, hostname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == id {
			if m.lib.Devices[i].Hostname == hostname {
				return nil
			}
			m.lib.Devices[i].Hostname = hostname
			return m.save()
		}
	}
	return fmt.Errorf("设备不存在")
}

// SetDeviceCode 记录受控端上报的设备码。
func (m *Manager) SetDeviceCode(id, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == id {
			if m.lib.Devices[i].DeviceCode == code {
				return nil
			}
			m.lib.Devices[i].DeviceCode = code
			return m.save()
		}
	}
	return fmt.Errorf("设备不存在")
}

// IsHomeEdition 判断 Windows 版本标识是否为家庭版（不支持作为远程桌面被控端）。
func IsHomeEdition(edition string) bool {
	e := strings.ToLower(strings.TrimSpace(edition))
	switch e {
	case "core", "corecountryspecific", "coren", "coresinglelanguage":
		return true
	}
	return strings.Contains(e, "home")
}

// SetEdition 记录目标机 Windows 版本标识（如 Core / Professional）。
func (m *Manager) SetEdition(id, edition string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID != id {
			continue
		}
		if m.lib.Devices[i].Edition == edition {
			return nil
		}
		m.lib.Devices[i].Edition = edition
		return m.save()
	}
	return fmt.Errorf("设备不存在")
}

// SetCheckReport 保存最近一次连接前自检的结论与修复建议。
// at 为 RFC3339 时间字符串；summary/advice 为空时表示清空。
func (m *Manager) SetCheckReport(id, at, summary, advice string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID != id {
			continue
		}
		m.lib.Devices[i].LastCheckAt = at
		m.lib.Devices[i].LastCheckSummary = summary
		m.lib.Devices[i].LastCheckAdvice = advice
		return m.save()
	}
	return fmt.Errorf("设备不存在")
}

// SetDisplayIndex 记录该设备上次使用的显示器序号。
func (m *Manager) SetDisplayIndex(id string, index int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == id {
			if m.lib.Devices[i].DisplayIndex == index {
				return nil
			}
			m.lib.Devices[i].DisplayIndex = index
			return m.save()
		}
	}
	return fmt.Errorf("设备不存在")
}

// MarkConnected 记录最近连接时间
func (m *Manager) MarkConnected(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID == id {
			m.lib.Devices[i].LastConnected = time.Now().Unix()
			m.lib.Devices[i].Status = StatusConnected
			break
		}
	}
	_ = m.save()
}

// Credential 取设备保存的密码（DPAPI 解密）；未保存时返回空串。
func (m *Manager) Credential(d Device) (string, error) {
	if d.PasswordEnc == "" {
		return "", nil
	}
	return store.Unprotect(d.PasswordEnc)
}

// SetConnectKey 保存设备的无人值守配对密码；空串表示清除。
func (m *Manager) SetConnectKey(id, key string) error {
	enc, err := store.Protect(strings.TrimSpace(key))
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lib.Devices {
		if m.lib.Devices[i].ID != id {
			continue
		}
		m.lib.Devices[i].ConnectKeyEnc = enc
		return m.save()
	}
	return fmt.Errorf("设备不存在")
}

// DecodeConnectKey 解密设备保存的无人值守配对密码；旧记录或解密失败时返回空串。
func DecodeConnectKey(d Device) string {
	if d.ConnectKeyEnc == "" {
		return ""
	}
	key, err := store.Unprotect(d.ConnectKeyEnc)
	if err != nil {
		return ""
	}
	return key
}

// StartProbe 启动周期探测；间隔按设置。fn 在探测完成一轮后回调（后台协程）。
func (m *Manager) StartProbe(stop <-chan struct{}, interval time.Duration, timeout time.Duration, fn func()) {
	if interval < 3*time.Second {
		interval = 10 * time.Second
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	probeRound := func() {
		snap := m.Snapshot()
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for _, d := range snap.Devices {
			if d.Status == StatusConnected {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(dev Device) {
				defer wg.Done()
				defer func() { <-sem }()
				status := StatusOffline
				if Probe(dev.IP, timeout) {
					status = StatusOnline
				}
				m.SetStatus(dev.ID, status)
			}(d)
		}
		wg.Wait()
		if fn != nil {
			fn()
		}
	}
	probeRound()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				probeRound()
			}
		}
	}()
}

func trim(s string) string {
	return strings.TrimSpace(s)
}
