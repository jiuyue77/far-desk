//go:build windows

package deploy

import (
	"embed"
	"os"
	"path/filepath"
	"runtime"
)

// agentbin 目录由 build.bat 在打包时写入另一架构的主控端 exe，
// 下面这条 go:embed 把它编进当前 exe：64 位主控端因此可以把 32 位版本
// 推送到 32 位目标机，用户侧始终只有一个软件。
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

// BuiltinBinary 把内嵌的另一架构 exe 释放到本地缓存，返回可直接推送的路径。
// 内嵌为空（开发期 go build）或写盘失败时返回 false。
func BuiltinBinary(arch string) (string, bool) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", false
	}
	dir := filepath.Join(cache, "FarDesk", "agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false
	}
	for _, name := range []string{builtinName(arch), "FarDesk.exe"} {
		if name == "FarDesk.exe" && arch != runtime.GOARCH {
			continue
		}
		data, err := agentFS.ReadFile("agentbin/" + name)
		if err != nil {
			continue
		}
		p := filepath.Join(dir, name)
		// 大小不同说明换了版本，覆盖旧文件，避免推送过期程序。
		if st, err := os.Stat(p); err != nil || st.Size() != int64(len(data)) {
			if err := os.WriteFile(p, data, 0o755); err != nil {
				continue
			}
		}
		return p, true
	}
	return "", false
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
