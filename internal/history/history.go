// Package history 记录本机主控端的连接历史（%APPDATA%\FarDesk\connections.json）。
package history

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Record 一条连接记录
type Record struct {
	DeviceID    string    `json:"deviceId,omitempty"`
	Name        string    `json:"name"`
	Hostname    string    `json:"hostname,omitempty"`
	IP          string    `json:"ip"`
	Protocol    string    `json:"protocol"`
	OS          string    `json:"os,omitempty"`
	Agent       string    `json:"agent,omitempty"`
	StartedAt   time.Time `json:"startedAt"`
	EndedAt     time.Time `json:"endedAt"`
	DurationSec float64   `json:"durationSec"`
	AvgFPS      float64   `json:"avgFps"`
	AvgKBps     float64   `json:"avgKBps"`
	TotalBytes  int64     `json:"totalBytes"`
	Reason      string    `json:"reason"`
}

// Path 返回连接记录文件路径（目录不存在时创建）。
func Path() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "FarDesk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(dir, "connections.json"), nil
}

// Append 追加一条记录，仅保留最近 limit 条（limit<=0 时默认 500）。
func Append(rec Record, limit int) error {
	if limit <= 0 {
		limit = 500
	}
	path, err := Path()
	if err != nil {
		return err
	}
	var records []Record
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, &records)
	}
	records = append(records, rec)
	if len(records) > limit {
		records = records[len(records)-limit:]
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// Load 读取连接记录（按时间正序，最多 limit 条；limit<=0 表示全部）。
func Load(limit int) ([]Record, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var records []Record
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	if limit > 0 && len(records) > limit {
		records = records[len(records)-limit:]
	}
	return records, nil
}

// Clear 清空连接记录。
func Clear() error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
