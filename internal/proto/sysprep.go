package proto

// SysPrepResult 受控端执行一次性系统设置（解锁空密码网络登录、关闭远程 UAC
// 令牌过滤、恢复管理共享）后的结果。
type SysPrepResult struct {
	Computer string `json:"computer"` // 计算机名
	User     string `json:"user"`     // 受控端当前登录用户名
	// Admin 当前账号是否在管理员组
	Admin bool `json:"admin"`
	// EmptyPassword 已确认该账号可用空密码进行网络登录
	EmptyPassword bool     `json:"emptyPassword"`
	Applied       []string `json:"applied"` // 已完成的设置项
	Errors        []string `json:"errors"`  // 失败项及原因
}
