package transport

// 可靠 UDP 传输（FDUDP v1）：在 UDP 之上实现握手、按序交付、ACK 与重传，
// 并用配对密码派生 AES-256-GCM 密钥，保证画面、键鼠与剪贴板不以明文上网。
//
// 设计定位：局域网 / 可控网络下的低延迟承载（无拥塞控制）。可靠性与加密
// 不依赖内核 TCP 栈，主控端与 agent 之间仍是点对点直连（P2P 组网模型）。
//
// 端口规则：可靠 UDP 使用主控端口 + UDPPortOffset（默认 48731 → 48733），
// 与 QUIC 的 UDP 端口错开，避免两个监听器争抢同一 UDP 端口。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"fardesk/internal/proto"
)

// UDPPortOffset 可靠 UDP 端口相对主控端口的偏移。
const UDPPortOffset = 2

const (
	udpMagic       uint16 = 0x4644 // "FD"
	udpVersion     byte   = 1
	udpHeaderLen          = 16
	udpMaxChunk           = 1100 // 单包明文分片（加密后仍小于常见 MTU）
	udpWindow             = 256  // 发送窗口（未确认包上限）
	udpRTOBase            = 150 * time.Millisecond
	udpMaxRetries         = 10
	udpIdleTimeout        = 120 * time.Second
	udpSynRetry           = 300 * time.Millisecond
)

const (
	udpSyn    byte = 1
	udpSynAck byte = 2
	udpData   byte = 3
	udpAck    byte = 4
	udpFin    byte = 5
)

// udpPacket 解析后的 UDP 包
type udpPacket struct {
	typ     byte
	session uint32
	seq     uint32
	payload []byte
}

// UDPAddr 由主控端地址推导可靠 UDP 地址（端口 + UDPPortOffset）。
func UDPAddr(server string) (string, error) {
	host, portStr, err := net.SplitHostPort(server)
	if err != nil {
		return "", fmt.Errorf("主控端地址应为 host:port: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return "", fmt.Errorf("主控端端口无效: %s", portStr)
	}
	if port+UDPPortOffset > 65535 {
		return "", fmt.Errorf("端口 %d + %d 超出范围，无法使用 UDP 传输", port, UDPPortOffset)
	}
	return net.JoinHostPort(host, strconv.Itoa(port+UDPPortOffset)), nil
}

func buildUDPPacket(typ byte, session, seq uint32, payload []byte) []byte {
	b := make([]byte, udpHeaderLen+len(payload))
	binary.BigEndian.PutUint16(b[0:2], udpMagic)
	b[2] = udpVersion
	b[3] = typ
	binary.BigEndian.PutUint32(b[4:8], session)
	binary.BigEndian.PutUint32(b[8:12], seq)
	binary.BigEndian.PutUint16(b[12:14], uint16(len(payload)))
	copy(b[udpHeaderLen:], payload)
	return b
}

func parseUDPPacket(b []byte) (udpPacket, bool) {
	if len(b) < udpHeaderLen {
		return udpPacket{}, false
	}
	if binary.BigEndian.Uint16(b[0:2]) != udpMagic || b[2] != udpVersion {
		return udpPacket{}, false
	}
	n := int(binary.BigEndian.Uint16(b[12:14]))
	if len(b) < udpHeaderLen+n {
		return udpPacket{}, false
	}
	return udpPacket{
		typ:     b[3],
		session: binary.BigEndian.Uint32(b[4:8]),
		seq:     binary.BigEndian.Uint32(b[8:12]),
		payload: b[udpHeaderLen : udpHeaderLen+n],
	}, true
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 在 Windows 上不会失败；兜底避免返回全零密钥。
		for i := range b {
			b[i] = byte(time.Now().UnixNano() >> (uint(i) % 8 * 8))
		}
	}
	return b
}

// deriveUDPKey 由配对密码与双方随机盐派生会话密钥。
func deriveUDPKey(password string, clientSalt, serverSalt []byte) []byte {
	h := sha256.New()
	h.Write([]byte("fardesk-udp-v1"))
	h.Write([]byte(password))
	h.Write(clientSalt)
	h.Write(serverSalt)
	return h.Sum(nil)
}

// udpOutPkt 已发送但未确认的分片。
type udpOutPkt struct {
	data  []byte
	sent  time.Time
	tries int
}

// udpConn 实现 proto.FrameConn 的可靠 UDP 连接。
type udpConn struct {
	socket     *net.UDPConn // 客户端独享 socket；服务端为 nil（由 listener 共用）
	listener   *UDPListener
	remote     *net.UDPAddr
	local      net.Addr
	session    uint32
	key        string // 服务端会话索引
	dir        byte   // 0=客户端→服务端 1=服务端→客户端（nonce 方向）
	aead       cipher.AEAD
	sendFn     func([]byte) error
	serverSalt []byte

	writeMu  sync.Mutex // 串行化整帧写入，避免帧头与负载交错
	mu       sync.Mutex
	sendSeq  uint32
	unacked  map[uint32]*udpOutPkt
	recvNext uint32
	recvBuf  map[uint32][]byte
	readBuf  []byte
	closed   bool
	err      error
	notify   chan struct{}
	deadline time.Time
	lastRx   time.Time
	stop     chan struct{}

	stopOnce sync.Once
}

func newUDPConn(socket *net.UDPConn, l *UDPListener, remote *net.UDPAddr, session uint32,
	dir byte, password string, clientSalt, serverSalt []byte, sendFn func([]byte) error) (*udpConn, error) {
	block, err := aes.NewCipher(deriveUDPKey(password, clientSalt, serverSalt))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return &udpConn{
		socket:   socket,
		listener: l,
		remote:   remote,
		session:  session,
		dir:      dir,
		aead:     aead,
		sendFn:   sendFn,
		sendSeq:  1,
		unacked:  map[uint32]*udpOutPkt{},
		recvNext: 1,
		recvBuf:  map[uint32][]byte{},
		notify:   make(chan struct{}),
		lastRx:   now,
		stop:     make(chan struct{}),
	}, nil
}

func (c *udpConn) start() {
	go c.resendLoop()
	if c.socket != nil {
		go c.readLoop()
	}
}

// Method 返回实际承载方式。
func (c *udpConn) Method() string { return "udp" }

// ReadFrame 读取一个协议帧。
func (c *udpConn) ReadFrame() (*proto.Frame, error) { return proto.ReadFrame(c) }

// WriteFrame 写出一个协议帧（整帧串行，避免并发写入交错）。
func (c *udpConn) WriteFrame(f *proto.Frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return proto.WriteFrameTo(c, f)
}

// RemoteAddr 对端地址。
func (c *udpConn) RemoteAddr() net.Addr { return c.remote }

// LocalAddr 本端地址。
func (c *udpConn) LocalAddr() net.Addr {
	if c.local != nil {
		return c.local
	}
	if c.socket != nil {
		return c.socket.LocalAddr()
	}
	return c.remote
}

// SetDeadline 设置读写超时；零值表示不限时。
func (c *udpConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

// Read 从有序字节流读取；无数据时阻塞到数据到达、超时或连接关闭。
func (c *udpConn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		if len(c.readBuf) > 0 {
			n := copy(p, c.readBuf)
			c.readBuf = c.readBuf[n:]
			if len(c.readBuf) == 0 {
				c.readBuf = nil
			}
			c.mu.Unlock()
			return n, nil
		}
		if c.closed {
			err := c.err
			c.mu.Unlock()
			if err == nil {
				err = net.ErrClosed
			}
			return 0, err
		}
		notify := c.notify
		deadline := c.deadline
		c.mu.Unlock()

		if err := waitUDPNotify(notify, deadline); err != nil {
			return 0, err
		}
	}
}

// Write 把字节流分片写入可靠 UDP。
func (c *udpConn) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > udpMaxChunk {
			n = udpMaxChunk
		}
		if err := c.writeChunk(p[:n]); err != nil {
			return written, err
		}
		p = p[n:]
		written += n
	}
	return written, nil
}

func (c *udpConn) writeChunk(chunk []byte) error {
	for {
		c.mu.Lock()
		if c.closed {
			err := c.err
			c.mu.Unlock()
			if err == nil {
				err = net.ErrClosed
			}
			return err
		}
		if len(c.unacked) < udpWindow {
			seq := c.sendSeq
			c.sendSeq++
			plain := make([]byte, len(chunk))
			copy(plain, chunk)
			data := c.sealLocked(seq, plain)
			c.unacked[seq] = &udpOutPkt{data: data, sent: time.Now()}
			c.mu.Unlock()
			if err := c.sendRaw(udpData, seq, nil, data); err != nil {
				c.closeWithErr(err)
				return err
			}
			return nil
		}
		notify := c.notify
		deadline := c.deadline
		c.mu.Unlock()
		if err := waitUDPNotify(notify, deadline); err != nil {
			return err
		}
	}
}

func waitUDPNotify(notify <-chan struct{}, deadline time.Time) error {
	var timer *time.Timer
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return os.ErrDeadlineExceeded
		}
		timer = time.NewTimer(d)
		timeout = timer.C
		defer timer.Stop()
	}
	select {
	case <-notify:
		return nil
	case <-timeout:
		return os.ErrDeadlineExceeded
	}
}

// Close 关闭连接并尽力通知对端。
func (c *udpConn) Close() error {
	c.sendRaw(udpFin, 0, nil, nil)
	c.closeWithErr(net.ErrClosed)
	return nil
}

func (c *udpConn) closeWithErr(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.err = err
	c.broadcastLocked()
	c.mu.Unlock()

	c.stopOnce.Do(func() { close(c.stop) })
	if c.socket != nil {
		_ = c.socket.Close()
	}
	if c.listener != nil && c.key != "" {
		c.listener.remove(c.key)
	}
}

func (c *udpConn) broadcastLocked() {
	close(c.notify)
	c.notify = make(chan struct{})
}

func (c *udpConn) nonce(dir byte, seq uint32) [12]byte {
	var n [12]byte
	n[0] = dir
	binary.BigEndian.PutUint32(n[8:12], seq)
	return n
}

func (c *udpConn) aad() []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], c.session)
	return b[:]
}

func (c *udpConn) sealLocked(seq uint32, plain []byte) []byte {
	n := c.nonce(c.dir, seq)
	return c.aead.Seal(nil, n[:], plain, c.aad())
}

func (c *udpConn) open(seq uint32, ciphertext []byte) ([]byte, bool) {
	// nonce 方向字节取发送方方向（本端方向的相反值）。
	n := c.nonce(1-c.dir, seq)
	plain, err := c.aead.Open(nil, n[:], ciphertext, c.aad())
	if err != nil {
		return nil, false
	}
	return plain, true
}

// sendRaw 组包并发送；body 为已加密负载。
func (c *udpConn) sendRaw(typ byte, seq uint32, payload, body []byte) error {
	data := body
	if body == nil {
		data = payload
	}
	pkt := buildUDPPacket(typ, c.session, seq, data)
	return c.sendFn(pkt)
}

func (c *udpConn) readLoop() {
	buf := make([]byte, 65535)
	for {
		n, from, err := c.socket.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-c.stop:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			if errors.Is(err, net.ErrClosed) {
				c.closeWithErr(err)
				return
			}
			// Windows 会把上一次发送触发的 ICMP 不可达（如 WSAECONNRESET、
			// WSAEADDRNOTAVAIL）报告到下一次读取，这类瞬时错误不应断开连接。
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if !from.IP.Equal(c.remote.IP) || from.Port != c.remote.Port {
			continue
		}
		p, ok := parseUDPPacket(buf[:n])
		if !ok || p.session != c.session {
			continue
		}
		c.handlePacket(p)
	}
}

func (c *udpConn) handlePacket(p udpPacket) {
	c.mu.Lock()
	c.lastRx = time.Now()
	c.mu.Unlock()

	switch p.typ {
	case udpData:
		plain, ok := c.open(p.seq, p.payload)
		if !ok {
			return
		}
		_ = c.sendRaw(udpAck, p.seq, nil, nil)
		c.deliver(p.seq, plain)
	case udpAck:
		c.mu.Lock()
		if _, ok := c.unacked[p.seq]; ok {
			delete(c.unacked, p.seq)
			c.broadcastLocked()
		}
		c.mu.Unlock()
	case udpFin:
		c.mu.Lock()
		if !c.closed {
			c.closed = true
			c.err = proto.ErrPeerClosed
			c.broadcastLocked()
		}
		c.mu.Unlock()
		c.stopOnce.Do(func() { close(c.stop) })
		if c.listener != nil && c.key != "" {
			c.listener.remove(c.key)
		}
	}
}

// deliver 按序交付：已到序的分片立即进入读缓冲，乱序分片等待缺口补齐。
func (c *udpConn) deliver(seq uint32, plain []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq < c.recvNext {
		return
	}
	if _, exists := c.recvBuf[seq]; exists {
		return
	}
	if seq != c.recvNext {
		if len(c.recvBuf) < 8192 {
			c.recvBuf[seq] = plain
		}
		return
	}
	c.readBuf = append(c.readBuf, plain...)
	c.recvNext++
	for {
		b, ok := c.recvBuf[c.recvNext]
		if !ok {
			break
		}
		delete(c.recvBuf, c.recvNext)
		c.readBuf = append(c.readBuf, b...)
		c.recvNext++
	}
	c.broadcastLocked()
}

// resendLoop 定时重传未确认分片，超出重试上限后关闭连接。
func (c *udpConn) resendLoop() {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case now := <-ticker.C:
			type resend struct {
				seq  uint32
				data []byte
			}
			var list []resend
			var dead bool
			c.mu.Lock()
			for seq, p := range c.unacked {
				rto := udpRTOBase << uint(minInt(p.tries, 3))
				if now.Sub(p.sent) < rto {
					continue
				}
				if p.tries >= udpMaxRetries {
					dead = true
					break
				}
				p.tries++
				p.sent = now
				list = append(list, resend{seq: seq, data: p.data})
			}
			c.mu.Unlock()

			if dead {
				c.closeWithErr(errors.New("UDP 传输重传次数超限"))
				return
			}
			for _, r := range list {
				if err := c.sendRaw(udpData, r.seq, nil, r.data); err != nil {
					c.closeWithErr(err)
					return
				}
			}
		}
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// UDPListener 可靠 UDP 监听器。
type UDPListener struct {
	socket    *net.UDPConn
	password  string
	accept    chan *udpConn
	done      chan struct{}
	closeOnce sync.Once

	mu     sync.Mutex
	conns  map[string]*udpConn
	closed bool
}

// ListenUDP 监听可靠 UDP 端口。
func ListenUDP(addr, password string) (*UDPListener, error) {
	uaddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	socket, err := net.ListenUDP("udp4", uaddr)
	if err != nil {
		return nil, err
	}
	_ = socket.SetReadBuffer(4 << 20)
	_ = socket.SetWriteBuffer(4 << 20)
	l := &UDPListener{
		socket:   socket,
		password: password,
		accept:   make(chan *udpConn, 8),
		done:     make(chan struct{}),
		conns:    map[string]*udpConn{},
	}
	go l.readLoop()
	go l.janitor()
	return l, nil
}

// Accept 接受一个握手完成的 UDP 会话。
func (l *UDPListener) Accept() (proto.FrameConn, error) {
	select {
	case c := <-l.accept:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close 关闭监听器与全部会话。
func (l *UDPListener) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		list := make([]*udpConn, 0, len(l.conns))
		for k, c := range l.conns {
			list = append(list, c)
			delete(l.conns, k)
		}
		l.mu.Unlock()

		close(l.done)
		_ = l.socket.Close()
		for _, c := range list {
			c.closeWithErr(net.ErrClosed)
		}
	})
	return nil
}

// Addr 监听地址。
func (l *UDPListener) Addr() net.Addr { return l.socket.LocalAddr() }

func (l *UDPListener) remove(key string) {
	l.mu.Lock()
	delete(l.conns, key)
	l.mu.Unlock()
}

func sessionKey(session uint32, addr *net.UDPAddr) string {
	return addr.String() + "#" + strconv.FormatUint(uint64(session), 16)
}

func (l *UDPListener) readLoop() {
	buf := make([]byte, 65535)
	for {
		n, from, err := l.socket.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-l.done:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 同上：ICMP 不可达等瞬时错误不能让监听循环退出，否则 UDP 将永久不可用。
			time.Sleep(20 * time.Millisecond)
			continue
		}
		p, ok := parseUDPPacket(buf[:n])
		if !ok {
			continue
		}
		key := sessionKey(p.session, from)

		l.mu.Lock()
		c := l.conns[key]
		closed := l.closed
		l.mu.Unlock()

		switch p.typ {
		case udpSyn:
			if len(p.payload) != 16 {
				continue
			}
			if c != nil {
				_ = c.sendRaw(udpSynAck, 0, c.serverSalt, nil)
				continue
			}
			if closed {
				continue
			}
			serverSalt := randomBytes(16)
			remote := from
			nc, err := newUDPConn(nil, l, remote, p.session, 1, l.password, p.payload, serverSalt,
				func(b []byte) error {
					_, werr := l.socket.WriteToUDP(b, remote)
					return werr
				})
			if err != nil {
				continue
			}
			nc.key = key
			nc.local = l.socket.LocalAddr()
			nc.serverSalt = serverSalt

			l.mu.Lock()
			if l.closed {
				l.mu.Unlock()
				continue
			}
			l.conns[key] = nc
			l.mu.Unlock()

			if err := nc.sendRaw(udpSynAck, 0, serverSalt, nil); err != nil {
				nc.closeWithErr(err)
				continue
			}
			nc.start()
			select {
			case l.accept <- nc:
			default:
				// 接入队列满：丢弃该握手，客户端会重试。
				_ = nc.Close()
			}
		case udpData, udpAck, udpFin:
			if c != nil {
				c.handlePacket(p)
			}
		}
	}
}

// janitor 清理长时间无收包的会话。
func (l *UDPListener) janitor() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-l.done:
			return
		case now := <-ticker.C:
			var stale []*udpConn
			l.mu.Lock()
			for k, c := range l.conns {
				c.mu.Lock()
				last := c.lastRx
				c.mu.Unlock()
				if now.Sub(last) > udpIdleTimeout {
					delete(l.conns, k)
					stale = append(stale, c)
				}
			}
			l.mu.Unlock()
			for _, c := range stale {
				c.closeWithErr(errors.New("UDP 会话空闲超时"))
			}
		}
	}
}

// DialUDP 拨号可靠 UDP：SYN/SYNACK 完成后返回可用的帧连接。
func DialUDP(addr, password string, timeout time.Duration) (proto.FrameConn, error) {
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil, err
	}
	_ = socket.SetReadBuffer(4 << 20)
	_ = socket.SetWriteBuffer(4 << 20)

	clientSalt := randomBytes(16)
	var session uint32
	for {
		b := randomBytes(4)
		session = binary.BigEndian.Uint32(b)
		if session != 0 {
			break
		}
	}

	deadline := time.Now().Add(timeout)
	buf := make([]byte, 2048)
	for {
		if time.Now().After(deadline) {
			_ = socket.Close()
			return nil, fmt.Errorf("UDP 连接 %s 超时", addr)
		}
		syn := buildUDPPacket(udpSyn, session, 0, clientSalt)
		if _, werr := socket.WriteToUDP(syn, raddr); werr != nil {
			_ = socket.Close()
			return nil, werr
		}
		wait := time.Until(deadline)
		if wait > udpSynRetry {
			wait = udpSynRetry
		}
		_ = socket.SetReadDeadline(time.Now().Add(wait))

		n, from, rerr := socket.ReadFromUDP(buf)
		if rerr != nil {
			if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
				continue
			}
			if errors.Is(rerr, net.ErrClosed) {
				_ = socket.Close()
				return nil, rerr
			}
			// 首包发出后可能收到 ICMP 不可达（主控端尚未监听），
			// 这类瞬时读取错误不应中断拨号，继续重发 SYN 直到超时。
			continue
		}
		if !from.IP.Equal(raddr.IP) || from.Port != raddr.Port {
			continue
		}
		p, ok := parseUDPPacket(buf[:n])
		if !ok || p.typ != udpSynAck || p.session != session || len(p.payload) != 16 {
			continue
		}

		c, err := newUDPConn(socket, nil, raddr, session, 0, password, clientSalt, p.payload,
			func(b []byte) error {
				_, werr := socket.WriteToUDP(b, raddr)
				return werr
			})
		if err != nil {
			_ = socket.Close()
			return nil, err
		}
		_ = socket.SetReadDeadline(time.Time{})
		c.local = socket.LocalAddr()
		c.start()
		return c, nil
	}
}
