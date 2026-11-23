package transport

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"time"

	"fardesk/internal/proto"

	"github.com/quic-go/quic-go"
)

// quicFrameConn 一条 QUIC 流上的帧连接（M1 单流承载全部通道，后续可拆分多流）
type quicFrameConn struct {
	stream quic.Stream
	conn   quic.Connection
	mu     sync.Mutex
}

func newQUICFrameConn(conn quic.Connection, stream quic.Stream) *quicFrameConn {
	return &quicFrameConn{stream: stream, conn: conn}
}

func (q *quicFrameConn) ReadFrame() (*proto.Frame, error) { return proto.ReadFrame(q.stream) }

func (q *quicFrameConn) WriteFrame(f *proto.Frame) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return proto.WriteFrameTo(q.stream, f)
}

func (q *quicFrameConn) SetDeadline(t time.Time) error { return q.stream.SetDeadline(t) }

func (q *quicFrameConn) Close() error {
	_ = q.stream.Close()
	return q.conn.CloseWithError(0, "")
}

func (q *quicFrameConn) RemoteAddr() net.Addr { return q.conn.RemoteAddr() }
func (q *quicFrameConn) Method() string       { return "quic" }

// QUICListener QUIC 监听器
type QUICListener struct {
	ln *quic.Listener
}

func quicConfig() *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIdleTimeout:       60 * time.Second,
		KeepAlivePeriod:      20 * time.Second,
	}
}

// ListenQUIC 监听 UDP/QUIC。
// 显式使用 udp4 套接字：Windows 下双栈 socket 在部分环境会返回
// "The requested address is not valid in its context"，且局域网工具以 IPv4 为主。
func ListenQUIC(addr string) (*QUICListener, error) {
	tlsCfg, err := generateTLSConfig()
	if err != nil {
		return nil, err
	}
	uaddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", uaddr)
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(4 << 20)
	ln, err := quic.Listen(conn, tlsCfg, quicConfig())
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &QUICListener{ln: ln}, nil
}

// Accept 接受一个 QUIC 连接及其首条双向流。
// 连接等待不设超时（由 Close 解除阻塞），流等待 10 秒防止空连接占住接入协程。
func (l *QUICListener) Accept() (proto.FrameConn, error) {
	conn, err := l.ln.Accept(context.Background())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		_ = conn.CloseWithError(1, "no stream")
		return nil, err
	}
	return newQUICFrameConn(conn, stream), nil
}

// Close 关闭监听
func (l *QUICListener) Close() error { return l.ln.Close() }

// Addr 监听地址
func (l *QUICListener) Addr() net.Addr { return l.ln.Addr() }

// DialQUIC 拨号 QUIC（udp4）。
// 自签证书且跳过证书校验：QUIC 提供传输加密，对端身份由密码挑战应答认证。
func DialQUIC(addr string, timeout time.Duration) (proto.FrameConn, error) {
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil, err
	}
	_ = udpConn.SetReadBuffer(4 << 20)
	_ = udpConn.SetWriteBuffer(4 << 20)

	tlsCfg := &tls.Config{
		InsecureSkipVerify: true, // 自签证书，身份由应用层 HMAC 挑战保证
		NextProtos:         []string{NextProto},
		MinVersion:         tls.VersionTLS13,
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := quic.Dial(ctx, udpConn, raddr, tlsCfg, quicConfig())
	if err != nil {
		_ = udpConn.Close()
		return nil, err
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(1, "open stream")
		return nil, err
	}
	return newQUICFrameConn(conn, stream), nil
}
