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

// minFileClipboardVersion 支持文件剪贴板与拖拽上传的 agent 最低版本
const minFileClipboardVersion = 9

// SupportFileClipboard 判断 agent 版本是否支持文件剪贴板与拖拽上传。
// 旧 agent 会把 clipup/drop 当成普通上传写到进程目录，必须在发起前拦截。
func SupportFileClipboard(agentVersion string) bool {
	parts := strings.SplitN(strings.TrimSpace(agentVersion), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return major > 0 || minor >= minFileClipboardVersion
}

const nonceSize = 32

// Hello 握手首包：agent 上报自身信息
type Hello struct {
	Proto     int    `json:"proto"`
	OS        string `json:"os"`
	Hostname  string `json:"hostname"`
	Agent     string `json:"agent"`
	Transport string `json:"transport"`
}

// SessionInfo 握手成功后下发的会话参数
type SessionInfo struct {
	Proto    int `json:"proto"`
	DataPort int `json:"dataPort,omitempty"` // 文件传输旁路数据端口（agent 反向拨号）
}

func authMAC(password string, nonce []byte) []byte {
	m := hmac.New(sha256.New, []byte(password))
	m.Write(nonce)
	return m.Sum(nil)
}

// ServerHandshake 主控端握手：读取 HELLO，下发挑战，校验应答
func ServerHandshake(c FrameConn, password string, dataPort int) (*Hello, error) {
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

	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	if err := c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlAuthChallenge, Payload: nonce}); err != nil {
		return nil, fmt.Errorf("发送挑战失败: %w", err)
	}

	f, err = c.ReadFrame()
	if err != nil {
		return nil, fmt.Errorf("读取认证应答失败: %w", err)
	}
	if f.Chan != ChanCtrl || f.Type != CtrlAuthResponse {
		return nil, fmt.Errorf("认证应答非法: chan=%d type=%d", f.Chan, f.Type)
	}
	if !hmac.Equal(f.Payload, authMAC(password, nonce)) {
		_ = sendErr(c, "连接密码错误")
		return nil, fmt.Errorf("连接密码错误")
	}

	info, _ := json.Marshal(SessionInfo{Proto: ProtocolVersion, DataPort: dataPort})
	if err := c.WriteFrame(&Frame{Chan: ChanCtrl, Type: CtrlOK, Payload: info}); err != nil {
		return nil, fmt.Errorf("发送 OK 失败: %w", err)
	}
	return &hello, nil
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
