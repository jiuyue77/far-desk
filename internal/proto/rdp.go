package proto

// RDPPrepResult 受控端修正 Windows 远程桌面配置后的结果。
// 修正项：开启远程桌面、启用 NLA、放行 3389、把当前用户加入 Remote Desktop Users，
// 必要时重启终端服务让端口立即监听。
type RDPPrepResult struct {
	OK      bool   `json:"ok"`      // 修正后 3389 已可连接（或全部步骤成功）
	Edition string `json:"edition"` // Windows 版本标识，如 Core / Professional / Enterprise
	Home    bool   `json:"home"`    // Windows 家庭版不支持远程桌面被控
	// PortOpen 修正后 3389 端口是否已在监听
	PortOpen bool     `json:"portOpen"`
	Applied  []string `json:"applied"` // 已完成的修正项
	Errors   []string `json:"errors"`  // 失败项及原因
}
