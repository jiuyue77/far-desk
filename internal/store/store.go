// Package store 提供本地 JSON 持久化与 DPAPI 凭据加密。
//
// 所有数据保存在 %APPDATA%\FarDesk 下：
//   - devices.json    设备与分组
//   - settings.json   界面与连接设置
//   - connections.json 连接历史（见 internal/history）
package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fardesk/internal/proto"
)

// Dir 返回 %APPDATA%\FarDesk（目录不存在时创建）
func Dir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "FarDesk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// Path 返回指定数据文件的完整路径
func Path(name string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// LoadJSON 读取 JSON 文件到 v；文件不存在时返回 os.ErrNotExist。
func LoadJSON(name string, v interface{}) error {
	path, err := Path(name)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// SaveJSON 原子写入 JSON 文件（先写临时文件再重命名）。
func SaveJSON(name string, v interface{}) error {
	path, err := Path(name)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存 %s 失败: %w", path, err)
	}
	return nil
}

// Settings 主控端设置（%APPDATA%\FarDesk\settings.json）
type Settings struct {
	Language         string `json:"language"`
	Theme            string `json:"theme"` // system / light / dark
	ListenPort       int    `json:"listenPort"`
	DataPort         int    `json:"dataPort"`
	Transport        string `json:"transport"` // auto（默认：QUIC → UDP → TCP）/ tcp / udp / quic
	FPS              int    `json:"fps"`
	QualityMode      string `json:"qualityMode"` // clear / balanced / smooth
	Quality          int    `json:"quality"`
	Resolution       string `json:"resolution"`   // native / 1920x1080 / 1280x720 / 1024x768（输出分辨率）
	AudioEnabled     bool   `json:"audioEnabled"` // 连接后自动转发受控端声音
	ClipTextEnabled  bool   `json:"clipTextEnabled"`
	ClipFilesEnabled bool   `json:"clipFilesEnabled"`
	ClipImageEnabled bool   `json:"clipImageEnabled"`
	PairKey          string `json:"pairKey"`     // 固定配对密码：手动安装的常驻 agent 使用
	MaxSessions      int    `json:"maxSessions"` // 并发会话上限，默认 4
	ProbeIntervalSec int    `json:"probeIntervalSec"`
	// SharePort 受控端下载服务端口（目标机访问 http://IP:端口/d），默认 8010
	SharePort int `json:"sharePort"`
	// FirewallPort 已提示过为下载端口放行防火墙的端口号，避免每次启动重复弹 UAC
	FirewallPort   int  `json:"firewallPort"`
	SaveCredential bool `json:"saveCredential"`
	AutoCleanup    bool `json:"autoCleanup"`
	// PermMask 新会话的默认权限位；ApprovalRequired 连接前是否要求目标机确认
	PermMask         uint32 `json:"perm"`
	ApprovalRequired bool   `json:"approvalRequired"`
	// RateKBps 文件传输限速（KB/s），0 表示不限
	RateKBps int `json:"rateKBps"`
	// Conflict 同名冲突策略：rename（默认）/ overwrite / skip
	Conflict string `json:"conflict"`
	// InstallDir 受控端在目标机的安装/落地目录，默认 D:\app\FarDesk
	InstallDir string `json:"installDir"`
	// EncoderMode 视频编码方式：auto（默认，H.264/H.265 硬件优先，失败回退）/ jpeg（强制 JPEG）
	EncoderMode string `json:"encoderMode"`
}

// DefaultSettings 返回默认设置
func DefaultSettings() Settings {
	return Settings{
		Language:         "zh-CN",
		Theme:            "system",
		ListenPort:       48731,
		DataPort:         48732,
		Transport:        "auto",
		FPS:              30,
		QualityMode:      "balanced",
		Quality:          90,
		Resolution:       "native",
		AudioEnabled:     true,
		ClipTextEnabled:  true,
		ClipFilesEnabled: true,
		ClipImageEnabled: true,
		MaxSessions:      4,
		ProbeIntervalSec: 10,
		SharePort:        8010,
		SaveCredential:   true,
		AutoCleanup:      true,
		PermMask:         proto.PermAll,
		ApprovalRequired: true,
		Conflict:         "rename",
		InstallDir:       `D:\app\FarDesk`,
		EncoderMode:      "auto",
	}
}

// EffectiveQuality 按画质模式返回实际 JPEG 质量
func (s Settings) EffectiveQuality() int {
	switch s.QualityMode {
	case "clear":
		if s.Quality < 90 {
			return 90
		}
		return s.Quality
	case "smooth":
		if s.Quality > 65 {
			return 65
		}
		return s.Quality
	default:
		return s.Quality
	}
}

// ResolutionSize 把设置中的输出分辨率转换为宽高，0,0 表示跟随受控端原始分辨率。
func ResolutionSize(v string) (int, int) {
	switch v {
	case "1920x1080":
		return 1920, 1080
	case "1280x720":
		return 1280, 720
	case "1024x768":
		return 1024, 768
	}
	return 0, 0
}

// LoadSettings 读取设置，缺失字段用默认值补齐。
func LoadSettings() Settings {
	s := DefaultSettings()
	_ = LoadJSON("settings.json", &s)
	// 0.9.1 及更早的配置文件没有 perm / approvalRequired 字段，需补默认值而非零值。
	if path, err := Path("settings.json"); err == nil {
		if data, err := os.ReadFile(path); err == nil {
			var raw map[string]json.RawMessage
			if json.Unmarshal(data, &raw) == nil {
				if _, ok := raw["perm"]; !ok {
					s.PermMask = proto.PermAll
				}
				if _, ok := raw["approvalRequired"]; !ok {
					s.ApprovalRequired = true
				}
			}
		}
	}
	if s.Language == "" {
		s.Language = "zh-CN"
	}
	switch s.Theme {
	case "system", "light", "dark":
	default:
		s.Theme = "system"
	}
	if s.ListenPort <= 0 || s.ListenPort > 65535 {
		s.ListenPort = 48731
	}
	if s.DataPort <= 0 || s.DataPort > 65535 {
		s.DataPort = 48732
	}
	switch s.Transport {
	case "tcp", "udp", "quic", "auto":
	default:
		s.Transport = "auto"
	}
	if s.FPS != 30 && s.FPS != 60 {
		s.FPS = 30
	}
	switch s.QualityMode {
	case "clear", "balanced", "smooth":
	default:
		s.QualityMode = "balanced"
	}
	if s.Quality < 50 || s.Quality > 95 {
		s.Quality = 90
	}
	switch s.Resolution {
	case "native", "1920x1080", "1280x720", "1024x768":
	default:
		s.Resolution = "native"
	}
	if s.MaxSessions < 1 || s.MaxSessions > 8 {
		s.MaxSessions = 4
	}
	if s.ProbeIntervalSec < 3 || s.ProbeIntervalSec > 600 {
		s.ProbeIntervalSec = 10
	}
	// 下载端口固定由设置决定：非法或与控制/传输端口冲突时回退默认 8010。
	if s.SharePort <= 0 || s.SharePort > 65535 ||
		s.SharePort == s.ListenPort || s.SharePort == s.DataPort {
		s.SharePort = 8010
	}
	if s.FirewallPort < 0 || s.FirewallPort > 65535 {
		s.FirewallPort = 0
	}
	s.PermMask &= proto.PermAll
	if s.RateKBps < 0 || s.RateKBps > 1<<20 {
		s.RateKBps = 0
	}
	switch s.Conflict {
	case "rename", "overwrite", "skip":
	default:
		s.Conflict = "rename"
	}
	switch s.EncoderMode {
	case "auto", "jpeg":
	default:
		s.EncoderMode = "auto"
	}
	s.InstallDir = NormalizeInstallDir(s.InstallDir)
	return s
}

// NormalizeInstallDir 规范化受控端安装目录：只接受盘符绝对路径，非法值回退 D:\app\FarDesk。
func NormalizeInstallDir(dir string) string {
	dir = strings.Trim(strings.TrimSpace(dir), `"`)
	dir = strings.TrimRight(dir, `\/`)
	if len(dir) < 2 || dir[1] != ':' {
		return `D:\app\FarDesk`
	}
	c := dir[0]
	if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
		return `D:\app\FarDesk`
	}
	return dir
}

// SaveSettings 保存设置
func SaveSettings(s Settings) error {
	return SaveJSON("settings.json", s)
}
