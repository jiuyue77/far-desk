package session

import (
	"bytes"
	"io"
	"net"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

// SetDataListener 设置文件传输旁路监听器（须在 AcceptData 之前调用）
func (v *Viewer) SetDataListener(dl *transport.TCPListener, port int) {
	v.dataLn = dl
	v.dataPort = port
}

// AcceptData 持续接受 agent 反向拨号的数据连接，阻塞直到监听关闭
func (v *Viewer) AcceptData() {
	if v.dataLn == nil {
		return
	}
	for {
		c, err := v.dataLn.AcceptRaw()
		if err != nil {
			return
		}
		go v.attachDataConn(c)
	}
}

// attachDataConn 读取 MAGIC + token，把连接挂到对应传输
func (v *Viewer) attachDataConn(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	hdr := make([]byte, 4+xfer.TokenLen)
	if _, err := io.ReadFull(c, hdr); err != nil {
		_ = c.Close()
		return
	}
	if !bytes.Equal(hdr[:4], xfer.Magic[:]) {
		_ = c.Close()
		return
	}
	token := string(hdr[4:])
	_ = c.SetDeadline(time.Time{})
	v.tokenMu.Lock()
	ch := v.tokens[token]
	v.tokenMu.Unlock()
	if ch == nil {
		_ = c.Close()
		return
	}
	select {
	case ch <- transport.WrapTCP(c):
	default:
		_ = c.Close()
	}
}

// RegisterToken 在发出传输协商前注册令牌通道，避免 agent 拨号过快导致连接被丢弃
func (v *Viewer) RegisterToken(token string, streams int) chan proto.FrameConn {
	if streams < 1 {
		streams = 1
	}
	ch := make(chan proto.FrameConn, streams)
	v.tokenMu.Lock()
	if v.tokens == nil {
		v.tokens = make(map[string]chan proto.FrameConn)
	}
	v.tokens[token] = ch
	v.tokenMu.Unlock()
	return ch
}

// DropToken 移除令牌
func (v *Viewer) DropToken(token string) {
	v.tokenMu.Lock()
	delete(v.tokens, token)
	v.tokenMu.Unlock()
}

func (v *Viewer) clearTokens() {
	v.tokenMu.Lock()
	v.tokens = nil
	v.tokenMu.Unlock()
}

// NewTransfer 创建传输并复用已注册的令牌通道，结束后自动清理令牌
func (v *Viewer) NewTransfer(id uint32, token string, role xfer.Role, files []proto.XferFile, streams int, ch chan proto.FrameConn) *xfer.Transfer {
	t := xfer.NewWithChan(id, token, role, files, streams, ch)
	go func() {
		<-t.Done()
		v.DropToken(token)
	}()
	return t
}

// IsActive 当前是否有已建立的会话
func (v *Viewer) IsActive() bool { return v.active.Load() }
