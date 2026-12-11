// Package transport 向上暴露统一的帧连接接口。
// TCP 承载：兼容性最好，默认传输方式；数据统一走 TLS 1.3，无明文回退。
package transport

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"fardesk/internal/proto"
)

// tcpFrameConn TCP 帧连接（客户端与服务端共用）
type tcpFrameConn struct {
	c  net.Conn
	mu sync.Mutex
}

func newTCPFrameConn(c net.Conn) *tcpFrameConn { return &tcpFrameConn{c: c} }

// WrapTCP 把已建立的 TCP 连接包装为帧连接（用于文件传输旁路连接完成令牌握手后）。
func WrapTCP(c net.Conn) proto.FrameConn { return newTCPFrameConn(c) }

func (t *tcpFrameConn) ReadFrame() (*proto.Frame, error) { return proto.ReadFrame(t.c) }

func (t *tcpFrameConn) WriteFrame(f *proto.Frame) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return proto.WriteFrameTo(t.c, f)
}

func (t *tcpFrameConn) SetDeadline(d time.Time) error { return t.c.SetDeadline(d) }
func (t *tcpFrameConn) Close() error                  { return t.c.Close() }
func (t *tcpFrameConn) RemoteAddr() net.Addr          { return t.c.RemoteAddr() }
func (t *tcpFrameConn) Method() string                { return "tcp" }

// TCPListener TCP 监听器
type TCPListener struct {
	ln net.Listener
}

// ListenTCP 监听 TCP（TLS 1.3）。
// 强制加密不提供明文回退：旧版受控端若以明文接入会在此后的 TLS 握手阶段失败。
func ListenTCP(addr string) (*TCPListener, error) {
	tlsCfg, err := generateTLSConfig()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &TCPListener{ln: tls.NewListener(ln, tlsCfg)}, nil
}

// Accept 接受一个 TCP 连接
func (l *TCPListener) Accept() (proto.FrameConn, error) {
	c, err := l.AcceptRaw()
	if err != nil {
		return nil, err
	}
	return newTCPFrameConn(c), nil
}

// AcceptRaw 接受原始 TLS 连接（数据旁路连接需先读取令牌握手）。
// TLS 握手是惰性的，在首次读写时完成。
func (l *TCPListener) AcceptRaw() (net.Conn, error) {
	c, err := l.ln.Accept()
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*tls.Conn); ok {
		if ntc, ok := tc.NetConn().(*net.TCPConn); ok {
			_ = ntc.SetNoDelay(true)
		}
	}
	return c, nil
}

// Close 关闭监听
func (l *TCPListener) Close() error { return l.ln.Close() }

// Addr 监听地址
func (l *TCPListener) Addr() net.Addr { return l.ln.Addr() }

// DialTCP 拨号 TCP
func DialTCP(addr string, timeout time.Duration) (proto.FrameConn, error) {
	c, err := DialRawTCP(addr, timeout)
	if err != nil {
		return nil, err
	}
	return newTCPFrameConn(c), nil
}

// DialRawTCP 拨号并返回已完成 TLS 握手的连接（数据旁路连接用）。
func DialRawTCP(addr string, timeout time.Duration) (net.Conn, error) {
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: timeout}, "tcp", addr, clientTLSConfig())
	if err != nil {
		// 对端明文应答 TLS 记录头（旧版主控端/受控端）时给出可操作的提示。
		var rhe tls.RecordHeaderError
		if errors.As(err, &rhe) {
			return nil, fmt.Errorf("%w（对端未启用加密传输，版本可能过旧）", err)
		}
		return nil, err
	}
	if tc, ok := c.NetConn().(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return c, nil
}
