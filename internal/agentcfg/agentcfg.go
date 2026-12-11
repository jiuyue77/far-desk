// Package agentcfg 把本次会话的连接参数附加在受控端 exe 文件末尾。
//
// 主控端 HTTP 下载服务在返回 agent.exe 时追加一段配置块，目标机用户双击
// 下载到的 exe 即可自动连接，无需输入地址或密码。PE 加载器会忽略文件尾部
// 的附加数据，因此不影响 exe 正常运行。直接推送时仍使用命令行参数。
package agentcfg

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
)

// marker 配置块起始标记（前面带换行，避免与二进制内容偶然重合）。
const marker = "\n@@FARDESK-CFG@@"

// tailLen 从 exe 末尾读取的字节数，足够容纳配置块。
const tailLen = 4096

// Config 受控端连接参数
type Config struct {
	Server   string `json:"server"`            // 主控端地址 host:port
	Password string `json:"password"`          // 配对密码
	Mode     string `json:"mode,omitempty"`    // 传输协议：tcp / udp / quic / auto
	FPS      int    `json:"fps,omitempty"`     // 目标帧率
	Quality  int    `json:"quality,omitempty"` // JPEG 质量
	// Bootstrap 引导版标记：下载地址没有匹配的会话参数时下发，
	// 启动后直接打开「本机无人值守」让目标机设置配对密码。
	Bootstrap bool `json:"bootstrap,omitempty"`
}

// Append 在 exe 末尾追加配置块。序列化失败时原样返回。
func Append(exe []byte, c Config) []byte {
	data, err := json.Marshal(c)
	if err != nil {
		return exe
	}
	out := make([]byte, 0, len(exe)+len(marker)+len(data)+1)
	out = append(out, exe...)
	out = append(out, marker...)
	out = append(out, data...)
	out = append(out, '\n')
	return out
}

// Parse 从一段文件尾部数据中解析配置块。
func Parse(tail []byte) (Config, bool) {
	i := bytes.LastIndex(tail, []byte(marker))
	if i < 0 {
		return Config{}, false
	}
	line := tail[i+len(marker):]
	if n := bytes.IndexByte(line, '\n'); n >= 0 {
		line = line[:n]
	}
	var c Config
	if err := json.Unmarshal(line, &c); err != nil || (c.Server == "" && !c.Bootstrap) {
		return Config{}, false
	}
	return c, true
}

// FromSelf 读取当前进程 exe 尾部内嵌的配置。
func FromSelf() (Config, bool) {
	exe, err := os.Executable()
	if err != nil {
		return Config{}, false
	}
	f, err := os.Open(exe)
	if err != nil {
		return Config{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Config{}, false
	}
	off := st.Size() - tailLen
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return Config{}, false
	}
	return Parse(buf)
}
