// Package build 提供构建标识。
// build.bat 通过 -ldflags "-X fardesk/internal/build.Stamp=..." 写入打包时间，
// 会话日志里因此可以看出对端跑的是不是同一份构建，避免「改了没生效」的误判。
package build

// Stamp 构建标识（形如 1212-1530），直接用 go build 时为 dev。
var Stamp = "dev"
