//go:build windows

package agent

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// installAutostart 把受控端复制到安装目录，并在“启动”文件夹写入隐藏启动脚本。
// 只写入当前用户（HKCU/启动目录），不需要管理员权限；下次登录由 wscript 静默拉起。
// dir 为空时默认 D:\app\FarDesk，D 盘不存在或无写权限时回退到用户缓存目录。
func installAutostart(server, pass, mode string, fps, quality int, dir string) (string, error) {
	if mode != "udp" && mode != "quic" && mode != "auto" {
		mode = "tcp"
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir, err = installDir(dir)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(dir, "FarDesk.exe")
	if !strings.EqualFold(filepath.Clean(exe), filepath.Clean(dest)) {
		if err := copyFile(exe, dest); err != nil {
			return "", err
		}
	}

	cfg, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	startup := filepath.Join(cfg, "Microsoft", "Windows", "Start Menu", "Programs", "Startup")
	if err := os.MkdirAll(startup, 0o755); err != nil {
		return "", err
	}
	vbs := filepath.Join(startup, "FarDeskAgent.vbs")
	script := fmt.Sprintf("Set sh = CreateObject(\"WScript.Shell\")\r\nsh.Run \"\"\"%s\"\" -c %s -pass %s -fps %d -quality %d -mode %s -resident -noelevate\", 0, False\r\n",
		dest, server, pass, fps, quality, mode)
	if err := os.WriteFile(vbs, []byte(script), 0o644); err != nil {
		return "", err
	}
	// 立即静默启动一份，不必等下次登录。
	if err := exec.Command("wscript.exe", vbs).Start(); err != nil {
		return "", err
	}
	return vbs, nil
}

// installDir 解析受控端安装目录：优先用户指定，其次 D:\app\FarDesk，最后回退用户缓存。
func installDir(dir string) (string, error) {
	if dir = strings.TrimSpace(dir); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("创建安装目录 %s 失败: %w", dir, err)
		}
		return dir, nil
	}
	candidates := []string{`D:\app\FarDesk`}
	if cache, err := os.UserCacheDir(); err == nil {
		candidates = append(candidates, filepath.Join(cache, "FarDesk"))
	}
	var lastErr error
	for _, c := range candidates {
		if err := os.MkdirAll(c, 0o755); err != nil {
			lastErr = err
			continue
		}
		// 目录可能存在但不可写（例如 D:\app 由其他管理员创建），用探针文件确认。
		probe := filepath.Join(c, ".fardesk-write-test")
		if err := os.WriteFile(probe, []byte("1"), 0o644); err != nil {
			lastErr = err
			continue
		}
		_ = os.Remove(probe)
		return c, nil
	}
	return "", fmt.Errorf("没有可用的安装目录: %v", lastErr)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// uninstallAutostart 删除启动脚本；已运行的 agent 会在主控端断开后自行退出。
func uninstallAutostart() error {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	vbs := filepath.Join(cfg, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", "FarDeskAgent.vbs")
	if err := os.Remove(vbs); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
