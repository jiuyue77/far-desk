//go:build windows

package deploy

import (
	"embed"
	"runtime"
)

// agentbin 目录由 build.bat 在打包时写入 32 位主控端 exe，
// 下面这条 go:embed 把它编进当前 exe：下载页因此始终能提供一个
// 32/64 位 Windows 通用的受控端，用户侧始终只有一个软件。
// 直接 go build（未经过 build.bat）时该目录只有 .gitkeep，退回使用当前 exe。
//
//go:embed all:agentbin
var agentFS embed.FS

// builtinName 返回内嵌文件的规范名；保留旧 agent 名称以兼容历史构建产物。
func builtinName(arch string) string {
	if arch == "386" {
		return "FarDesk-x86.exe"
	}
	return "FarDesk-" + arch + ".exe"
}

// BuiltinBytes 返回内嵌的另一架构 exe 内容，供 HTTP 下载直接输出。
func BuiltinBytes(arch string) []byte {
	for _, name := range []string{builtinName(arch), "FarDesk.exe"} {
		if name == "FarDesk.exe" && arch != runtime.GOARCH {
			continue
		}
		if data, err := agentFS.ReadFile("agentbin/" + name); err == nil {
			return data
		}
	}
	return nil
}
