package agent

import (
	"log"
	"sync"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

// mediaSink 一条独立媒体连接（视频或音频专用）。
// 媒体帧不再占用控制连接：大视频帧不会拖慢音频、光标与控制消息。
type mediaSink struct {
	addr  string
	magic [4]byte
	token string

	mu   sync.Mutex
	conn proto.FrameConn
	// everConnected 区分首次连接与断线重建：重建后需通知采集循环重发码流配置。
	everConnected bool
	// resync 媒体连接重建信号，由采集循环消费。
	resync chan struct{}
	done   chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
}

// dialMediaSink 建立媒体连接并启动断线重连。
func dialMediaSink(addr string, magic [4]byte, token string) (*mediaSink, error) {
	m := &mediaSink{
		addr: addr, magic: magic, token: token,
		resync: make(chan struct{}, 1), done: make(chan struct{}),
	}
	if err := m.dial(); err != nil {
		return nil, err
	}
	m.wg.Add(1)
	go m.reconnectLoop()
	return m, nil
}

func (m *mediaSink) dial() error {
	c, err := transport.DialRawTCP(m.addr, 2*time.Second)
	if err != nil {
		return err
	}
	hdr := make([]byte, 4+xfer.TokenLen)
	copy(hdr[:4], m.magic[:])
	copy(hdr[4:], m.token)
	if _, err := c.Write(hdr); err != nil {
		_ = c.Close()
		return err
	}
	fc := transport.WrapTCP(c)
	m.mu.Lock()
	old := m.conn
	rebuild := m.everConnected
	m.conn = fc
	m.everConnected = true
	m.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	if rebuild {
		select {
		case m.resync <- struct{}{}:
		default:
		}
	}
	return nil
}

// write 写入一帧。连接断开时丢帧并由后台重连，不阻塞采集：
// 会话期间不切回控制连接，否则两路并发会让主控端解码器看到乱序帧。
func (m *mediaSink) write(f *proto.Frame) {
	m.mu.Lock()
	c := m.conn
	m.mu.Unlock()
	if c == nil {
		return
	}
	if err := c.WriteFrame(f); err != nil {
		m.mu.Lock()
		if m.conn == c {
			m.conn = nil
			_ = c.Close()
		}
		m.mu.Unlock()
	}
}

// reconnectLoop 媒体连接断开后持续重试，直到会话结束。
func (m *mediaSink) reconnectLoop() {
	defer m.wg.Done()
	tk := time.NewTicker(500 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-tk.C:
			m.mu.Lock()
			need := m.conn == nil
			m.mu.Unlock()
			if !need {
				continue
			}
			if err := m.dial(); err == nil {
				log.Printf("媒体连接已重建：%s", m.addr)
			}
		}
	}
}

// close 停止重连并关闭当前连接。
func (m *mediaSink) close() {
	m.once.Do(func() { close(m.done) })
	m.mu.Lock()
	c := m.conn
	m.conn = nil
	m.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	m.wg.Wait()
}
