package session

import (
	"bytes"
	"io"
	"net"
	"sync"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

// DataHub 全部会话共用的文件传输旁路监听与令牌分发。
// 数据连接上只有传输令牌没有会话标识，令牌必须集中登记，按令牌找到所属会话。
type DataHub struct {
	ln   *transport.TCPListener
	port int

	mu     sync.Mutex
	tokens map[string]chan proto.FrameConn
}

// NewDataHub 创建数据连接分发器。
func NewDataHub() *DataHub { return &DataHub{} }

// SetListener 设置旁路监听器与对端可见的数据端口（须在 AcceptData 之前调用）。
func (h *DataHub) SetListener(ln *transport.TCPListener, port int) {
	h.ln = ln
	h.port = port
}

// Port 返回下发给 agent 的数据端口。
func (h *DataHub) Port() int { return h.port }

// AcceptData 持续接受 agent 反向拨号的数据连接，阻塞直到监听关闭。
func (h *DataHub) AcceptData() {
	if h.ln == nil {
		return
	}
	for {
		c, err := h.ln.AcceptRaw()
		if err != nil {
			return
		}
		go h.attach(c)
	}
}

// attach 读取 MAGIC + 令牌，把连接交给等待它的会话传输。
func (h *DataHub) attach(c net.Conn) {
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
	h.mu.Lock()
	ch := h.tokens[token]
	h.mu.Unlock()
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

// RegisterToken 在发出传输协商前注册令牌通道，避免 agent 拨号过快导致连接被丢弃。
func (h *DataHub) RegisterToken(token string, streams int) chan proto.FrameConn {
	if streams < 1 {
		streams = 1
	}
	ch := make(chan proto.FrameConn, streams)
	h.mu.Lock()
	if h.tokens == nil {
		h.tokens = make(map[string]chan proto.FrameConn)
	}
	h.tokens[token] = ch
	h.mu.Unlock()
	return ch
}

// DropToken 移除令牌。
func (h *DataHub) DropToken(token string) {
	h.mu.Lock()
	delete(h.tokens, token)
	h.mu.Unlock()
}
