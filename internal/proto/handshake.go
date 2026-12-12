package proto

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ProtocolVersion 协议版本，双方必须一致
const ProtocolVersion = 1

// SupportFileClipboard 判断 agent 版本是否支持文件剪贴板与拖拽上传。
// 旧 agent 会把 clipup/drop 当成普通上传写到进程目录，必须在发起前拦截。
func SupportFileClipboard(agentVersion string) bool {
	return versionAtLeast(agentVersion, 0, 9, 0)
}

// SupportClipboardImage 判断 agent 版本是否支持图片剪贴板。
func SupportClipboardImage(agentVersion string) bool {
	return versionAtLeast(agentVersion, 0, 9, 0)
}

// SupportAudio 判断 agent 版本是否支持系统声音环回转发。
func SupportAudio(agentVersion string) bool {
	return versionAtLeast(agentVersion, 0, 9, 4)
}

// SupportFileChannel 文件通道自首个版本即存在，未上报能力位图的旧端按支持处理。
func SupportFileChannel(string) bool { return true }

// SupportClipboardText 文本剪贴板自首个版本即存在，未上报能力位图的旧端按支持处理。
func SupportClipboardText(string) bool { return true }

// SupportMultiDisplay 判断 agent 版本是否支持多显示器枚举与切换。
func SupportMultiDisplay(agentVersion string) bool {
	return versionAtLeast(agentVersion, 0, 9, 1)
}

// SupportResident 判断 agent 版本是否支持常驻模式标记（HELLO.resident）与固定配对密码。
func SupportResident(agentVersion string) bool {
	return versionAtLeast(agentVersion, 0, 9, 2)
}

// SupportPrivacy 判断 agent 版本是否支持目标机隐私屏。
func SupportPrivacy(agentVersion string) bool {
	return versionAtLeast(agentVersion, 0, 9, 10)
}

// SupportTools 判断 agent 版本是否支持远程工具箱（终端/进程/服务/电源等）。
func SupportTools(agentVersion string) bool {
	return versionAtLeast(agentVersion, 1, 0, 0)
}

// SupportHardwareCodec 判断 agent 版本是否支持 H.264/H.265 硬件编码推流。
func SupportHardwareCodec(agentVersion string) bool {
	return versionAtLeast(agentVersion, 1, 1, 0)
}

// versionAtLeast 判断 agent 版本是否不低于指定版本，缺失的段按 0 处理。
func versionAtLeast(agentVersion string, major, minor, patch int) bool {
	parts := strings.SplitN(strings.TrimSpace(agentVersion), ".", 3)
	if len(parts) == 0 {
		return false
	}
	want := []int{major, minor, patch}
	for i := 0; i < 3; i++ {
		got := 0
		if i < len(parts) {
			v, err := strconv.Atoi(parts[i])
			if err != nil {
				return false
			}
			got = v
		}
		if got != want[i] {
			return got > want[i]
		}
	}
	return true
}

const nonceSize = 32

// Hello 握手首包：agent 上报自身信息
type Hello struct {
	Proto     int    `json:"proto"`
	OS        string `json:"os"`
	Hostname  string `json:"hostname"`
	Agent     string `json:"agent"`
	Transport string `json:"transport"`
	// Resident 由登录自启动/手工安装的常驻 agent 置位，主控端据此用固定配对密码校验
	Resident bool `json:"resident,omitempty"`
	// DeviceCode 受控端设备码，主控端记录后用于核对目标机；连接仍按 IP 进行
	DeviceCode string `json:"deviceCode,omitempty"`
	// Role 标识本次连接的角色：agent（受控端回连）或 viewer（主控端直连）。
	// 旧版本不携带，按 agent 处理。
	Role string `json:"role,omitempty"`
	// Caps 受控端能力位图；旧版本不携带（0），主控端回退版本门控。
	Caps Caps `json:"caps,omitempty"`
}

// SessionInfo 握手成功后下发的会话参数
type SessionInfo struct {
	Proto    int `json:"proto"`
	DataPort int `json:"dataPort,omitempty"` // 文件传输旁路数据端口（agent 反向拨号）
	// Perm 会话权限位；PermSet 为 false 表示旧主控端未携带，agent 按全部允许处理
	Perm    uint32 `json:"perm,omitempty"`
	PermSet bool   `json:"permSet,omitempty"`
	// RateKBps 传输限速（KB/s），0 表示不限速
	RateKBps int `json:"rateKBps,omitempty"`
	// 以下字段仅在无人值守直连时由受控端回填，主控端可用于核对目标机。
	Hostname    string `json:"hostname,omitempty"`
	OS          string `json:"os,omitempty"`
	Agent       string `json:"agent,omitempty"`
	DeviceCode  string `json:"deviceCode,omitempty"`
	ControlPort int    `json:"controlPort,omitempty"`
	// Caps 双方能力交集；0 表示旧受控端未上报能力位图。
	Caps Caps `json:"caps,omitempty"`
	// 媒体旁路：视频与音频各自反向拨号到 MediaPort，用令牌区分会话与流类型。
	// 仅在能力位图含 CapsMediaStream 时下发；旧受控端忽略这些字段。
	MediaPort  int    `json:"mediaPort,omitempty"`
	VideoToken string `json:"videoToken,omitempty"`
	AudioToken string `json:"audioToken,omitempty"`
}

// DirectOffer 主控端直连无人值守受控端时提交的会话参数。
// 受控端校验固定配对密码通过后，据此在控制台会话内拉起一个反向回连的 agent。
type DirectOffer struct {
	ViewerAddr string `json:"viewerAddr"`
	Password   string `json:"password"`
	Mode       string `json:"mode,omitempty"`
	FPS        int    `json:"fps,omitempty"`
	Quality    int    `json:"quality,omitempty"`
}

// DirectResult 无人值守受控端对直连请求的处理结果。
type DirectResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

func authMAC(password string, nonce []byte) []byte {
	m := hmac.New(sha256.New, []byte(password))
	m.Write(nonce)
	return m.Sum(nil)
}

// ReadHello 读取并校验握手首包，返回受控端信息。
// 主控端需要先拿到来源信息才能把连接归属到某个待连会话，因此握手拆成两步。
func ReadHello(c FrameConn) (*Hello, error) {
	f, err := c.ReadFrame()
	if err != nil {
		return nil, fmt.Errorf("读取 HELLO 失败: %w", err)
	}
	if f.Chan != ChanCtrl || f.Type != CtrlHello {
		return nil, fmt.Errorf("握手首包非法: chan=%d type=%d", f.Chan, f.Type)
	}
	var hello Hello
	if err := json.Unmarshal(f.Payload, &hello); err != nil {
		return nil, fmt.Errorf("解析 HELLO 失败: %w", err)
	}
	if hello.Proto != ProtocolVersion {
		_ = sendErr(c, fmt.Sprintf("协议版本不兼容: 主控端 %d, 受控端 %d", ProtocolVersion, hello.Proto))
		return nil, fmt.Errorf("协议版本不兼容: 受控端=%d", hello.Proto)
	}
	return &hello, nil
}

// ServerHandshake 在 ReadHello 之后下发挑战并校验应答，成功时下发会话参数。
func ServerHandshake(c FrameConn, password string, cfg SessionInfo) error {
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	if err := c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlAuthChallenge, Payload: nonce}); err != nil {
		return fmt.Errorf("发送挑战失败: %w", err)
	}

	f, err := c.ReadFrame()
	if err != nil {
		return fmt.Errorf("读取认证应答失败: %w", err)
	}
	if f.Chan != ChanCtrl || f.Type != CtrlAuthResponse {
		return fmt.Errorf("认证应答非法: chan=%d type=%d", f.Chan, f.Type)
	}
	if !hmac.Equal(f.Payload, authMAC(password, nonce)) {
		_ = sendErr(c, "连接密码错误")
		return fmt.Errorf("连接密码错误")
	}

	cfg.Proto = ProtocolVersion
	info, _ := json.Marshal(cfg)
	if err := c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlOK, Payload: info}); err != nil {
		return fmt.Errorf("发送 OK 失败: %w", err)
	}
	return nil
}

// ClientHandshake 受控端握手：发送 HELLO，应答挑战，等待 OK，返回会话参数
func ClientHandshake(c FrameConn, hello Hello, password string) (*SessionInfo, error) {
	hello.Proto = ProtocolVersion
	payload, err := json.Marshal(hello)
	if err != nil {
		return nil, err
	}
	if err := c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlHello, Payload: payload}); err != nil {
		return nil, fmt.Errorf("发送 HELLO 失败: %w", err)
	}

	f, err := c.ReadFrame()
	if err != nil {
		return nil, fmt.Errorf("读取挑战失败: %w", err)
	}
	switch {
	case f.Chan == ChanCtrl && f.Type == CtrlErr:
		return nil, fmt.Errorf("主控端拒绝: %s", string(f.Payload))
	case f.Chan == ChanCtrl && f.Type == CtrlAuthChallenge:
	default:
		return nil, fmt.Errorf("挑战应答非法: chan=%d type=%d", f.Chan, f.Type)
	}
	if len(f.Payload) != nonceSize {
		return nil, fmt.Errorf("挑战长度非法: %d", len(f.Payload))
	}

	resp := authMAC(password, f.Payload)
	if err := c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlAuthResponse, Payload: resp}); err != nil {
		return nil, fmt.Errorf("发送认证应答失败: %w", err)
	}

	f, err = c.ReadFrame()
	if err != nil {
		return nil, fmt.Errorf("读取认证结果失败: %w", err)
	}
	if f.Chan == ChanCtrl && f.Type == CtrlOK {
		var info SessionInfo
		if err := json.Unmarshal(f.Payload, &info); err != nil {
			return nil, fmt.Errorf("解析会话参数失败: %w", err)
		}
		return &info, nil
	}
	if f.Chan == ChanCtrl && f.Type == CtrlErr {
		return nil, fmt.Errorf("主控端拒绝: %s", string(f.Payload))
	}
	return nil, fmt.Errorf("认证结果非法: chan=%d type=%d", f.Chan, f.Type)
}

func sendErr(c FrameConn, msg string) error {
	return c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlErr, Payload: []byte(msg)})
}
