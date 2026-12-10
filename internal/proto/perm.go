package proto

// 会话权限位：主控端在握手时下发，agent 端强制生效，可运行时收回。
const (
	PermControl   uint32 = 1 << 0 // 键鼠控制
	PermClipboard uint32 = 1 << 1 // 剪贴板双向同步
	PermFiles     uint32 = 1 << 2 // 文件浏览与传输
	PermAudio     uint32 = 1 << 3 // 声音转发

	PermAll = PermControl | PermClipboard | PermFiles | PermAudio
)
