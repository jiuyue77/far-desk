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

// MediaKind 媒体旁路连接类型
type MediaKind uint8

const (
	// MediaVideo 视频流独占连接
	MediaVideo MediaKind = iota + 1
	// MediaAudio 音频流独占连接
	MediaAudio
)

// mediaSlot 已登记的媒体令牌
type mediaSlot struct {
	kind MediaKind
	ch   chan proto.FrameConn
}

// DataHub 全部会话共用的旁路监听与令牌分发（文件数据与媒体流共用数据端口）。
// 旁路连接上只有令牌没有会话标识，令牌必须集中登记，按令牌找到所属会话。
type DataHub struct {
	ln   *transport.TCPListener
	port int

	mu     sync.Mutex
	tokens map[string]chan proto.FrameConn
	media  map[string]mediaSlot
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

// AcceptData 持续接受 agent 反向拨号的旁路连接，阻塞直到监听关闭。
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

// attach 读取 MAGIC + 令牌，按类型把连接交给等待它的会话。
func (h *DataHub) attach(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	hdr := make([]byte, 4+xfer.TokenLen)
	if _, err := io.ReadFull(c, hdr); err != nil {
		_ = c.Close()
		return
	}
	token := string(hdr[4:])
	_ = c.SetDeadline(time.Time{})
	switch {
	case bytes.Equal(hdr[:4], xfer.Magic[:]):
		h.attachFile(c, token)
	case bytes.Equal(hdr[:4], proto.MediaMagicVideo[:]):
		h.attachMedia(c, token, MediaVideo)
	case bytes.Equal(hdr[:4], proto.MediaMagicAudio[:]):
		h.attachMedia(c, token, MediaAudio)
	default:
		_ = c.Close()
	}
}

func (h *DataHub) attachFile(c net.Conn, token string) {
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

// attachMedia 交接媒体连接：令牌类型必须与 MAGIC 一致，避免视频/音频串线。
// 查询与投递都在锁内完成，确保 DropMedia 返回后不会再有连接残留在通道里。
func (h *DataHub) attachMedia(c net.Conn, token string, kind MediaKind) {
	h.mu.Lock()
	defer h.mu.Unlock()
	slot, ok := h.media[token]
	if !ok || slot.kind != kind {
		_ = c.Close()
		return
	}
	select {
	case slot.ch <- transport.WrapTCP(c):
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

// RegisterMedia 登记媒体连接令牌，返回连接交接通道。
// 通道留两个缓冲：受控端可能在会话读取协程就绪前就完成拨号。
func (h *DataHub) RegisterMedia(token string, kind MediaKind) chan proto.FrameConn {
	ch := make(chan proto.FrameConn, 2)
	h.mu.Lock()
	if h.media == nil {
		h.media = make(map[string]mediaSlot)
	}
	h.media[token] = mediaSlot{kind: kind, ch: ch}
	h.mu.Unlock()
	return ch
}

// DropMedia 注销媒体令牌并关闭尚未取走的连接。
func (h *DataHub) DropMedia(token string) {
	h.mu.Lock()
	slot, ok := h.media[token]
	delete(h.media, token)
	h.mu.Unlock()
	if !ok {
		return
	}
	for {
		select {
		case c := <-slot.ch:
			_ = c.Close()
		default:
			return
		}
	}
}
