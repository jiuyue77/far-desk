//go:build windows

package agent

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// deviceCodeFile 设备码保存在本机公共目录，同一台电脑的临时 agent 与常驻 agent 共用。
const deviceCodeFile = "device-code.json"

// deviceCodeAlphabet 去掉易混淆的 I/L/O/U，便于人工比对。
var deviceCodeAlphabet = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

type deviceCodeConfig struct {
	Code string `json:"code"`
}

// DeviceCode 返回本机设备码（供主控端界面展示），未生成时生成并保存。
func DeviceCode() string { return deviceCode() }

// deviceCode 读取本机设备码；未设置或内容非法时生成稳定短码并写入。
func deviceCode() string {
	path, err := deviceCodePath()
	if err == nil {
		if code, ok := loadDeviceCode(path); ok {
			return code
		}
	}
	code := generateDeviceCode()
	if err == nil && code != "" {
		if err := saveDeviceCode(path, code); err != nil {
			log.Printf("保存设备码失败: %v", err)
		}
	}
	return code
}

// setDeviceCode 校验并保存自定义设备码，返回规范化后的值。
func setDeviceCode(code string) (string, error) {
	norm, ok := normalizeDeviceCode(code)
	if !ok {
		return "", fmt.Errorf("设备码需为 4–24 位字母、数字或连字符")
	}
	path, err := deviceCodePath()
	if err != nil {
		return "", err
	}
	if err := saveDeviceCode(path, norm); err != nil {
		return "", err
	}
	return norm, nil
}

func deviceCodePath() (string, error) {
	base := strings.TrimSpace(os.Getenv("ProgramData"))
	if base == "" {
		base = `C:\ProgramData`
	}
	dir := filepath.Join(base, "FarDesk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建 %s 失败: %w", dir, err)
	}
	return filepath.Join(dir, deviceCodeFile), nil
}

func loadDeviceCode(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var cfg deviceCodeConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", false
	}
	return normalizeDeviceCode(cfg.Code)
}

func saveDeviceCode(path, code string) error {
	data, err := json.Marshal(deviceCodeConfig{Code: code})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// generateDeviceCode 由主机名与 Windows MachineGuid 生成 8 位稳定短码（XXXX-XXXX）。
// 两项都读不到时返回空串，由调用方按无设备码处理。
func generateDeviceCode() string {
	host, _ := os.Hostname()
	guid := machineGuid()
	if strings.TrimSpace(host) == "" && guid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(host)) + "|" + guid))
	code := deviceCodeAlphabet.EncodeToString(sum[:])
	return code[:4] + "-" + code[4:8]
}

// machineGuid 读取安装系统时生成的机器唯一标识；只随系统重装变化。
func machineGuid() string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return ""
	}
	defer key.Close()
	value, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// normalizeDeviceCode 统一为大写并校验字符范围。
func normalizeDeviceCode(code string) (string, bool) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) < 4 || len(code) > 24 {
		return "", false
	}
	for _, r := range code {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return "", false
	}
	return code, true
}
