// Package store 提供本地 JSON 持久化与 DPAPI 凭据加密。
//
// 所有数据保存在 %APPDATA%\FarDesk 下：
//   - devices.json    设备与分组
//   - settings.json   界面与连接设置
//   - connections.json 连接历史（见 internal/history）
package store

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
	// PairKey 本机配对密码：对方连接本机时必须输入的固定密码，可查看、复制与修改
	PairKey string `json:"pairKey"`
	// DeviceCode 本机设备码（9 位数字）：对方输入它即可找到并连接本机
	DeviceCode string `json:"deviceCode"`
	// DevicePort 设备端口：接受对方直连的监听端口，默认 48733
	DevicePort int `json:"devicePort"`
	// LastConnectCode 上次在连接窗口选择记住的设备码，下次打开自动填入
	LastConnectCode  string `json:"lastConnectCode,omitempty"`
	MaxSessions      int    `json:"maxSessions"` // 并发会话上限，默认 4
	ProbeIntervalSec int    `json:"probeIntervalSec"`
	// AutoStart 登录 Windows 时自动启动 FarDesk，使本机保持可被连接
	AutoStart bool `json:"autoStart"`
	// SharePort 下载服务端口（目标机访问 http://IP:端口），默认 8010
	SharePort      int  `json:"sharePort"`
	SaveCredential bool `json:"saveCredential"`
	// PermMask 新会话的默认权限位
	PermMask uint32 `json:"perm"`
	// RateKBps 文件传输限速（KB/s），0 表示不限
	RateKBps int `json:"rateKBps"`
	// Conflict 同名冲突策略：rename（默认）/ overwrite / skip
	Conflict string `json:"conflict"`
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
		Quality:          BalanceQualityCap,
		Resolution:       "native",
		AudioEnabled:     true,
		ClipTextEnabled:  true,
		ClipFilesEnabled: true,
		ClipImageEnabled: true,
		MaxSessions:      4,
		ProbeIntervalSec: 10,
		DevicePort:       proto.DefaultControlPort,
		SharePort:        8010,
		SaveCredential:   true,
		PermMask:         proto.PermAll,
		Conflict:         "rename",
		EncoderMode:      "auto",
	}
}

// BalanceQualityCap 均衡模式的画质上限：JPEG 质量再往上主要增加码率与
// 编解码耗时，在无独立显卡的目标机上会直接拖低帧率，画质提升却很有限。
const BalanceQualityCap = 80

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
		if s.Quality > BalanceQualityCap {
			return BalanceQualityCap
		}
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
	// 0.9.1 及更早的配置文件没有 perm 字段，需补默认值而非零值。
	if path, err := Path("settings.json"); err == nil {
		if data, err := os.ReadFile(path); err == nil {
			var raw map[string]json.RawMessage
			if json.Unmarshal(data, &raw) == nil {
				if _, ok := raw["perm"]; !ok {
					s.PermMask = proto.PermAll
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
		s.Quality = BalanceQualityCap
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
	// 设备端口与其它监听端口必须互不相同，否则被连接方会与服务监听抢端口。
	if s.DevicePort <= 0 || s.DevicePort > 65535 ||
		s.DevicePort == s.ListenPort || s.DevicePort == s.DataPort || s.DevicePort == s.SharePort {
		s.DevicePort = proto.DefaultControlPort
	}
	// 设备码非法时按未生成处理，由启动流程重新生成，避免留一个无法输入的码。
	if _, ok := NormalizeDeviceCode(s.DeviceCode); !ok {
		s.DeviceCode = ""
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
	return s
}

// SaveSettings 保存设置
func SaveSettings(s Settings) error {
	return SaveJSON("settings.json", s)
}

// DeviceCodeLen 设备码位数：9 位数字便于口头告知与手工输入。
const DeviceCodeLen = 9

// NormalizeDeviceCode 规范化用户输入的设备码：允许带空格或连字符，其余字符非法。
func NormalizeDeviceCode(code string) (string, bool) {
	var b strings.Builder
	for _, r := range code {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '\t':
		default:
			return "", false
		}
	}
	out := b.String()
	if len(out) != DeviceCodeLen {
		return "", false
	}
	return out, true
}

// GroupDeviceCode 把设备码按 3 位分组，便于阅读与口头核对；非法输入原样返回。
func GroupDeviceCode(code string) string {
	norm, ok := NormalizeDeviceCode(code)
	if !ok {
		return code
	}
	return norm[:3] + " " + norm[3:6] + " " + norm[6:]
}

// NewDeviceCode 生成 9 位随机设备码；首位非 0，与电话号码等既有编号区分。
func NewDeviceCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(900000000))
	if err != nil {
		return fmt.Sprintf("%09d", time.Now().UnixNano()%900000000+100000000)
	}
	return strconv.Itoa(100000000 + int(n.Int64()))
}
