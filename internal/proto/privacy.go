package proto

// PrivacyResult 隐私屏开关结果。OK 为 false 时 Message 给出可读原因
// （例如目标机系统不支持从截屏中排除遮罩窗口）。
type PrivacyResult struct {
	On      bool   `json:"on"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}
