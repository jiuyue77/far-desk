// Package proto 定义 FarDesk 的帧格式、通道与消息类型。
//
// 帧格式（大端）：
//
//	┌────────┬────────┬──────────┬─────────┐
//	│ Chan(1)│ Type(1)│ Len(4)   │ Payload │
//	└────────┴────────┴──────────┴─────────┘
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// HeaderSize 帧头长度：Chan(1) + Type(1) + Len(4)
const HeaderSize = 6

// MaxPayload 单帧负载上限（防止恶意长度导致内存分配）
const MaxPayload = 32 << 20

// 通道定义
const (
	ChanCtrl   uint8 = 0
	ChanVideo  uint8 = 1
	ChanInput  uint8 = 2
	ChanFile   uint8 = 3
	ChanClip   uint8 = 4
	ChanCursor uint8 = 5
	ChanAudio  uint8 = 6
	// ChanDyn 动态通道承载，Payload 子头为 ChannelID(2) + Type(1) + 数据。
	ChanDyn uint8 = 7
)

// ctrl 通道消息类型
const (
	CtrlHello         uint8 = 1
	CtrlAuthChallenge uint8 = 2
	CtrlAuthResponse  uint8 = 3
	CtrlOK            uint8 = 4
	CtrlErr           uint8 = 5
	CtrlPing          uint8 = 6
	CtrlPong          uint8 = 7
	CtrlStats         uint8 = 8  // agent → viewer，JSON：编码耗时/帧率/码率
	CtrlSetFPS        uint8 = 9  // viewer → agent，fps(2)：调整采集帧率，0 表示暂停
	CtrlSetAudio      uint8 = 10 // viewer → agent，on(1)：开启/关闭系统声音环回采集
	CtrlSetQuality    uint8 = 11 // viewer → agent，quality(1)：运行时切换基础 JPEG 质量
	CtrlSysPrep       uint8 = 12 // viewer → agent：一次性解锁空密码网络登录/远程 UAC/管理共享
	CtrlSysPrepResult uint8 = 13 // agent → viewer，JSON：目标机设置结果
	CtrlSetResolution uint8 = 14 // viewer → agent，w(2) h(2)：输出分辨率，0 0 表示原始分辨率
	CtrlDisplays      uint8 = 15 // agent → viewer，JSON：显示器列表与当前采集目标
	CtrlSetDisplay    uint8 = 16 // viewer → agent，index(1)：切换采集显示器
	CtrlSetPerms      uint8 = 17 // viewer → agent，bits(1)：运行时收回/恢复会话权限
	CtrlSetRate       uint8 = 18 // viewer → agent，KB/s(4)：文件传输限速，0 表示不限
	CtrlDirectOffer   uint8 = 19 // viewer → 被连接端设备端口，JSON DirectOffer：直连会话参数
	CtrlDirectResult  uint8 = 20 // 被连接端 → viewer，JSON DirectResult：是否已拉起会话
	CtrlSetPrivacy    uint8 = 21 // viewer → agent，on(1)：开启/关闭目标机隐私屏
	CtrlPrivacyResult uint8 = 22 // agent → viewer，JSON PrivacyResult：隐私屏开关结果
	CtrlTool          uint8 = 23 // viewer → agent，JSON ToolRequest：远程工具箱操作
	CtrlToolResult    uint8 = 24 // agent → viewer，JSON ToolResponse：工具箱执行结果
	CtrlSetEncoder    uint8 = 25 // viewer → agent，mode(1) decoders(1)：0=JPEG 1=自动，decoders 为解码能力掩码
	CtrlEncoderInfo   uint8 = 26 // agent → viewer，JSON EncoderInfo：最终采用的编码方式
	// 27/28 为已废弃的 RDP 前置消息，29 预留给 CtrlCapabilities。
	CtrlDynOpen   uint8 = 30 // 发起方 → 对端，JSON DynOpen：申请打开动态通道
	CtrlDynAccept uint8 = 31 // 对端 → 发起方，JSON DynReply：接受
	CtrlDynReject uint8 = 32 // 对端 → 发起方，JSON DynReply：拒绝并附原因
	CtrlDynClose  uint8 = 33 // 双向，JSON DynReply：关闭通道
)

// DefaultControlPort 被连接端默认设备端口（直连入口，与主动连接方的回连端口区分）。
const DefaultControlPort = 48733

// video 通道消息类型
//
//	VideoFrameBegin   : JPEG 分块帧头
//	VideoFrameTile    : JPEG 瓦片
//	VideoStreamConfig : codec(1) w(2) h(2)，切换到 H.264/H.265 码流
//	VideoStreamChunk  : flags(1) + Annex-B 数据；flags bit0=关键帧
const (
	VideoFrameBegin   uint8 = 1
	VideoFrameTile    uint8 = 2
	VideoStreamConfig uint8 = 3
	VideoStreamChunk  uint8 = 4
)

// EncoderInfo 受控端编码方式切换结果，Codec 为 h264 / hevc / jpeg。
type EncoderInfo struct {
	Codec    string `json:"codec"`
	Hardware bool   `json:"hardware"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Bitrate  int    `json:"bitrate,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// DynOpen 动态通道打开请求：ChannelID 由发起方分配（主控端奇数、受控端偶数），
// Name 是通道的唯一语义标识，Attrs 由具体通道类型解释。
type DynOpen struct {
	ID    uint16            `json:"id"`
	Name  string            `json:"name"`
	Attrs map[string]string `json:"attrs,omitempty"`
}

// DynReply 动态通道接受/拒绝/关闭响应，Reason 仅在拒绝时携带。
type DynReply struct {
	ID     uint16 `json:"id"`
	Reason string `json:"reason,omitempty"`
}

// DynHeaderSize 动态通道数据子头：ChannelID(2) + Type(1)。
const DynHeaderSize = 3

// EncodeDyn 组装动态通道数据负载。
func EncodeDyn(id uint16, typ uint8, data []byte) []byte {
	p := make([]byte, DynHeaderSize+len(data))
	binary.BigEndian.PutUint16(p[0:2], id)
	p[2] = typ
	copy(p[DynHeaderSize:], data)
	return p
}

// DecodeDyn 解析动态通道数据负载。
func DecodeDyn(p []byte) (id uint16, typ uint8, data []byte, ok bool) {
	if len(p) < DynHeaderSize {
		return 0, 0, nil, false
	}
	return binary.BigEndian.Uint16(p[0:2]), p[2], p[DynHeaderSize:], true
}

// 媒体旁路连接握手标识：MAGIC(4) + 令牌(32)，与文件数据旁路共用数据端口。
// 视频与音频各自独占一条连接，避免大视频帧拖慢音频与统计回传。
var (
	MediaMagicVideo = [4]byte{'F', 'D', 'M', 'V'}
	MediaMagicAudio = [4]byte{'F', 'D', 'M', 'A'}
)

// input 通道消息类型（viewer → agent）
//
//	MouseMove   : x(2) y(2)                     图像坐标
//	MouseButton : button(1) down(1) x(2) y(2)    button: 0=左 1=右 2=中
//	MouseWheel  : delta(2, 有符号) x(2) y(2)
//	Key         : vk(2) down(1) extended(1)
//	SAS         : 空负载，目标机触发 Ctrl+Alt+Del
//	ReleaseAll  : 空负载，释放当前连接注入的按键与鼠标按钮
const (
	InputMouseMove   uint8 = 1
	InputMouseButton uint8 = 2
	InputMouseWheel  uint8 = 3
	InputKey         uint8 = 4
	InputSAS         uint8 = 5
	InputReleaseAll  uint8 = 6
)

// clip 通道消息类型
const (
	ClipText       uint8 = 1 // UTF-8 文本，空负载表示文本被清空
	ClipFilesOffer uint8 = 2 // JSON ClipFiles（agent → viewer，远端剪贴板文件清单）
	ClipImage      uint8 = 3 // PNG 图片
	ClipEmpty      uint8 = 4 // 空负载，清空对端剪贴板
)

// ClipFile 剪贴板文件项：Path 为 agent 本机绝对路径，Size 为顶层项大小（目录为 0）
type ClipFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// ClipFiles 远端剪贴板文件清单，Total 为全部文件字节数
type ClipFiles struct {
	Files []ClipFile `json:"files"`
	Total int64      `json:"total"`
}

// cursor 通道消息类型
//
//	CursorPos : x(2) y(2) visible(1) flags(1，可选)
const (
	CursorPos uint8 = 1

	// CursorFlagEcho 该位置变化由主控端下发的鼠标注入引起，不是目标机本地操作。
	CursorFlagEcho uint8 = 1
)

// audio 通道消息类型
//
//	AudioFormat : rate(4) channels(2) bits(2)   采集开始时的 PCM 格式
//	AudioPCM    : 小端 PCM16 交织数据，长度为帧对齐的整数倍
const (
	AudioFormat uint8 = 1
	AudioPCM    uint8 = 2
)

// Frame 一个协议帧
type Frame struct {
	Chan    uint8
	Type    uint8
	Payload []byte
}

// FrameConn 传输层抽象：TCP / UDP / QUIC 均实现该接口
type FrameConn interface {
	ReadFrame() (*Frame, error)
	WriteFrame(f *Frame) error
	SetDeadline(t time.Time) error
	Close() error
	RemoteAddr() net.Addr
	// Method 返回传输方式："tcp" / "udp" / "quic"
	Method() string
}

// ReadFrame 从 r 读取一个完整帧
func ReadFrame(r io.Reader) (*Frame, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(hdr[2:6])
	if length > MaxPayload {
		return nil, fmt.Errorf("帧负载过大: %d", length)
	}
	f := &Frame{Chan: hdr[0], Type: hdr[1]}
	if length > 0 {
		f.Payload = make([]byte, length)
		if _, err := io.ReadFull(r, f.Payload); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// WriteFrameTo 向 w 写出一个完整帧（一次 Write，避免多次系统调用）
func WriteFrameTo(w io.Writer, f *Frame) error {
	buf := make([]byte, HeaderSize+len(f.Payload))
	buf[0] = f.Chan
	buf[1] = f.Type
	binary.BigEndian.PutUint32(buf[2:6], uint32(len(f.Payload)))
	copy(buf[HeaderSize:], f.Payload)
	_, err := w.Write(buf)
	return err
}

// ErrPeerClosed 对端主动关闭
var ErrPeerClosed = errors.New("对端已断开")
