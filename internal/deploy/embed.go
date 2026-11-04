//go:build windows

package deploy

import (
	"embed"
	"os"
	"path/filepath"
)

// agentbin 目录由 build.bat 在打包时写入本次构建的 agent 产物，
// 下面这条 go:embed 把它们编进 viewer，使主控端成为可直接分发的单个 exe。
// 直接 go build（未经过 build.bat）时该目录只有 .gitkeep，运行期自动退回目录查找。
//
//go:embed all:agentbin
var agentFS embed.FS

// BuiltinAgents 把内嵌的 agent 释放到本地缓存目录，返回可直接推送到目标机的本地路径。
// 内嵌为空（开发期 go build）或写盘失败时返回 nil。
func BuiltinAgents() []string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	dir := filepath.Join(cache, "FarDesk", "agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil
	}
	var out []string
	for _, name := range []string{agentAMD64, agent386} {
		data, err := agentFS.ReadFile("agentbin/" + name)
		if err != nil {
			continue
		}
		p := filepath.Join(dir, name)
		// 大小不同说明换了版本，覆盖旧文件，避免推送过期 agent。
		if st, err := os.Stat(p); err != nil || st.Size() != int64(len(data)) {
			if err := os.WriteFile(p, data, 0o755); err != nil {
				continue
			}
		}
		out = append(out, p)
	}
	return out
}
