//go:build windows

// Package startup 管理当前用户登录 Windows 时自动启动 FarDesk。
//
// 登录自启是「本机随时可被连接」的实现方式：FarDesk 主界面本身就是监听者，
// 只要它随登录启动，对方用设备码与配对密码即可连进来，不需要额外的系统服务。
package startup

import (
	"os"

	"golang.org/x/sys/windows/registry"
)

const (
	// runKey 当前用户的登录启动项，改注册表不需要管理员权限。
	runKey = `Software\Microsoft\Windows\CurrentVersion\Run`
	// valueName 启动项名称，同一用户只保留一条。
	valueName = "FarDesk"
)

// Set 按 enabled 写入或删除登录自启项；开启时始终指向当前程序路径，
// 因此程序换目录后再次启动会自动纠正旧路径。
func Set(enabled bool) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if !enabled {
		if err := key.DeleteValue(valueName); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 路径可能含空格，启动项必须带引号才不会被系统按空格拆成命令与参数。
	return key.SetStringValue(valueName, `"`+exe+`"`)
}
