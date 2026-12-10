// Package audit 记录主控端安全与操作审计事件（%APPDATA%\FarDesk\audit.jsonl）。
package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"fardesk/internal/store"
)

// maxSize 超过该大小后轮转为 audit.jsonl.1，避免无限增长。
const maxSize = 20 << 20

// Event 一条审计事件。
type Event struct {
	Time     time.Time `json:"time"`
	Type     string    `json:"type"` // connect / disconnect / authFail / file / clipboard / permission
	Device   string    `json:"device,omitempty"`
	Hostname string    `json:"hostname,omitempty"`
	IP       string    `json:"ip,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}

// Path 返回审计文件路径。
func Path() (string, error) {
	return store.Path("audit.jsonl")
}

// Append 追加一条审计事件。
func Append(ev Event) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if st, statErr := os.Stat(path); statErr == nil && st.Size() > maxSize {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	return err
}

// Export 把审计文件复制到 dst；没有审计记录时写出空文件。
func Export(dst string) error {
	path, err := Path()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取审计日志失败: %w", err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return fmt.Errorf("写入审计日志失败: %w", err)
	}
	return nil
}
