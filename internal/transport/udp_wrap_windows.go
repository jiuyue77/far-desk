//go:build windows

package transport

import (
	"errors"
	"net"
	"syscall"
	"time"
)

// wsaeNoBufs 是 Windows 的 WSAENOBUFS(10055)：UDP 发送缓冲区或发送队列暂时耗尽。
const wsaeNoBufs = syscall.Errno(10055)

// udpRetryConn 包装 *net.UDPConn，吸收 Windows 下瞬时出现的 WSAENOBUFS。
// quic-go 会把任何底层发送错误当作致命错误关闭整条连接；而对 QUIC 来说
// 单个 UDP 包发送失败只相当于丢包，重试一次后交给 QUIC 自身重传即可。
// 不实现 ReadMsgUDP/SyscallConn，强制 quic-go 走通用的 ReadFrom/WriteTo 路径。
type udpRetryConn struct {
	conn *net.UDPConn
}

func wrapUDPConn(c *net.UDPConn) net.PacketConn {
	return &udpRetryConn{conn: c}
}

func (c *udpRetryConn) ReadFrom(p []byte) (int, net.Addr, error) {
	return c.conn.ReadFrom(p)
}

func (c *udpRetryConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := c.conn.WriteTo(p, addr)
	if err == nil || !errors.Is(err, wsaeNoBufs) {
		return n, err
	}
	time.Sleep(time.Millisecond)
	if n, err = c.conn.WriteTo(p, addr); err == nil || !errors.Is(err, wsaeNoBufs) {
		return n, err
	}
	// 连续失败时按丢包处理，让 QUIC 稍后重传，避免直接断开整个会话。
	return len(p), nil
}

func (c *udpRetryConn) Close() error                       { return c.conn.Close() }
func (c *udpRetryConn) LocalAddr() net.Addr                { return c.conn.LocalAddr() }
func (c *udpRetryConn) SetDeadline(t time.Time) error      { return c.conn.SetDeadline(t) }
func (c *udpRetryConn) SetReadDeadline(t time.Time) error  { return c.conn.SetReadDeadline(t) }
func (c *udpRetryConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }
func (c *udpRetryConn) SetReadBuffer(n int) error          { return c.conn.SetReadBuffer(n) }
func (c *udpRetryConn) SetWriteBuffer(n int) error         { return c.conn.SetWriteBuffer(n) }
