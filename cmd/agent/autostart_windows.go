//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// installAutostart 把 agent 复制到用户目录，并在“启动”文件夹写入隐藏启动脚本。
// 只写入当前用户（HKCU/启动目录），不需要管理员权限；下次登录由 wscript 静默拉起。
func installAutostart(server, pass, mode string, fps, quality int) (string, error) {
	if mode != "udp" && mode != "quic" && mode != "auto" {
		mode = "tcp"
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	local, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(local, "FarDesk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, "FarDeskAgent.exe")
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
	script := fmt.Sprintf("Set sh = CreateObject(\"WScript.Shell\")\r\nsh.Run \"\"\"%s\"\" -c %s -pass %s -fps %d -quality %d -mode %s -resident\", 0, False\r\n",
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
