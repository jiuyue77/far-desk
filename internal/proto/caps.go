package proto

// Caps 能力位图：HELLO 与 SessionInfo 各携带一份，双方按位取交集作为本次会话能力。
// 位段划分见 FDP 规范 §5.3；未识别的位一律忽略，保证新旧版本可以互通。
type Caps uint64

// 编码 0–7
const (
	CapsJPEG          Caps = 1 << 0 // 分块脏区 JPEG
	CapsH264          Caps = 1 << 1 // H.264 码流
	CapsH265          Caps = 1 << 2 // H.265 码流
	CapsHardwareCodec Caps = 1 << 3 // 硬件编码码流会话
	CapsLossless      Caps = 1 << 4 // 无损编码（规划）
	CapsHDR           Caps = 1 << 5 // HDR（规划）
)

// 媒体 8–15
const (
	CapsMultiDisplay  Caps = 1 << 8  // 多显示器枚举与切换
	CapsCursorShape   Caps = 1 << 9  // 光标形状下发（规划）
	CapsAudio         Caps = 1 << 10 // 音频重定向
	CapsAudioCompress Caps = 1 << 11 // 音频压缩（规划）
	CapsPrivacy       Caps = 1 << 12 // 目标机隐私屏
)

// 通道 16–23
const (
	CapsFile           Caps = 1 << 16 // 文件通道（浏览与传输）
	CapsClipboardText  Caps = 1 << 17 // 剪贴板文本
	CapsClipboardFiles Caps = 1 << 18 // 剪贴板文件与拖拽上传
	CapsClipboardImage Caps = 1 << 19 // 剪贴板图片
	CapsDynamicChannel Caps = 1 << 20 // 动态虚拟通道
	CapsMediaStream    Caps = 1 << 21 // 视频/音频独立媒体连接
)

// 重定向 24–31
const (
	CapsDrive     Caps = 1 << 24 // 驱动器重定向（规划）
	CapsPrinter   Caps = 1 << 25 // 打印机重定向（规划）
	CapsSmartCard Caps = 1 << 26 // 智能卡重定向（规划）
	CapsRemoteApp Caps = 1 << 27 // 单应用重定向（规划）
)

// 会话 32–39
const (
	CapsSessionResume Caps = 1 << 32 // 会话恢复（规划）
	CapsSessionKeep   Caps = 1 << 33 // 断线保持（基础已有）
	CapsPermRevoke    Caps = 1 << 34 // 会话中收回权限（规划）
	CapsApproval      Caps = 1 << 35 // 连接审批
	CapsResident      Caps = 1 << 36 // 常驻模式与固定配对密码
	CapsTools         Caps = 1 << 37 // 远程工具箱
	CapsDirect        Caps = 1 << 38 // 无人值守直连
)

// 输入 40–47
const (
	CapsInputKeyboard Caps = 1 << 40 // 键盘注入
	CapsInputMouse    Caps = 1 << 41 // 鼠标注入
	CapsInputTouch    Caps = 1 << 42 // 触摸（规划）
	CapsInputPen      Caps = 1 << 43 // 手写笔（规划）
)

// Has 判断能力位图是否包含 bit。
func (c Caps) Has(bit Caps) bool { return c&bit != 0 }

// Supports 判断远端是否具备 bit：远端上报了能力位图时以位图为准；
// 未上报（0，旧受控端）回退版本门控 fallback。
func (c Caps) Supports(bit Caps, agentVersion string, fallback func(string) bool) bool {
	if c != 0 {
		return c.Has(bit)
	}
	return fallback(agentVersion)
}

// AgentCaps 本协议版本的受控端能力集（FDP/1 实现现状）。
func AgentCaps() Caps {
	return CapsJPEG | CapsH264 | CapsH265 | CapsHardwareCodec |
		CapsMultiDisplay | CapsAudio | CapsPrivacy |
		CapsFile | CapsClipboardText | CapsClipboardFiles | CapsClipboardImage |
		CapsDynamicChannel | CapsMediaStream |
		CapsApproval | CapsResident | CapsTools | CapsDirect |
		CapsInputKeyboard | CapsInputMouse
}

// ViewerCaps 本协议版本的主控端基础能力集。
// 编码位由主控端按本机解码器另行补充，避免声明无法解码的码流。
func ViewerCaps() Caps {
	return CapsJPEG |
		CapsMultiDisplay | CapsAudio | CapsPrivacy |
		CapsFile | CapsClipboardText | CapsClipboardFiles | CapsClipboardImage |
		CapsDynamicChannel | CapsMediaStream |
		CapsResident | CapsTools | CapsDirect |
		CapsInputKeyboard | CapsInputMouse
}
