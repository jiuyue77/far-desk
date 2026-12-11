package proto

// RDP 配置修复项位掩码：主控端只下发用户在确认框中勾选的项目。
// 0 或未携带请求体时按全部处理，兼容旧版主控端。
const (
	RDPFixRemoteDesktop uint8 = 1 << iota // 开启远程桌面（fDenyTSConnections=0）
	RDPFixNLA                             // 启用网络级身份验证
	RDPFixFirewall                        // 防火墙放行 TCP 3389
	RDPFixUsers                           // 当前用户加入 Remote Desktop Users
	RDPFixService                         // 启动/重启终端服务，让 3389 立即生效
	RDPFixAll           = RDPFixRemoteDesktop | RDPFixNLA | RDPFixFirewall | RDPFixUsers | RDPFixService
)

// RDPPrepRequest 主控端下发的修复范围。
type RDPPrepRequest struct {
	Fix uint8 `json:"fix"`
}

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
	Skipped  []string `json:"skipped"` // 用户未勾选、本次未修改的项
}
