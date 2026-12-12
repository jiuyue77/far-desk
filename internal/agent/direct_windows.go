//go:build windows

package agent

// 被连接端：FarDesk 主界面监听设备端口，对方用「本机设备码 + 配对密码」直连进来。
// 校验通过后在本机拉起一个无界面的会话进程回连主控端，复用既有会话链路。
// 因此同一份程序既可以是发起连接的一方，也可以被对方连接，不需要区分角色安装。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/transport"
)

const (
	// directMaxFails 单个来源 IP 连续输错配对密码的次数上限，超过后临时拒绝该 IP。
	directMaxFails = 5
	// directBlock 连续输错后的封禁时长。
	directBlock = 10 * time.Minute
)

// directFail 某个来源 IP 的失败记录。
type directFail struct {
	count int
	until time.Time
}

// DirectServer 设备端口监听：接受主控端直连并拉起会话进程。
type DirectServer struct {
	ln   *transport.TCPListener
	port int
	key  string // 本机配对密码
	code string // 本机设备码，握手时回给主控端用于核对

	mu       sync.Mutex
	child    *exec.Cmd
	fails    map[string]directFail
	closed   bool
	onAccept func(string)
}

// StartDirect 在 port 上监听主控端直连；端口被占用时返回错误，
// 由界面提示用户修改设备端口或关闭占用该端口的实例。
// onAccept 用于向界面反馈「已接受某台机器连接」，可为 nil。
func StartDirect(port int, key, code string, onAccept func(string)) (*DirectServer, error) {
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	ln, err := transport.ListenTCP(fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, fmt.Errorf("监听设备端口 %d 失败（可能已被其它程序或本程序的另一个实例占用）: %w", port, err)
	}
	s := &DirectServer{
		ln:       ln,
		port:     port,
		key:      key,
		code:     code,
		fails:    make(map[string]directFail),
		onAccept: onAccept,
	}
	go s.serve()
	return s, nil
}

// Port 返回设备端口实际监听端口。
func (s *DirectServer) Port() int { return s.port }

// Close 停止监听并结束已拉起的会话进程。
func (s *DirectServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	child := s.child
	s.child = nil
	s.mu.Unlock()
	_ = s.ln.Close()
	if child != nil && child.Process != nil {
		_ = child.Process.Kill()
	}
}

func (s *DirectServer) serve() {
	for {
		c, err := s.ln.AcceptRaw()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

// blockedFor 返回该来源剩余封禁时长；未封禁时返回 0。
func (s *DirectServer) blockedFor(ip string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.fails[ip]
	if time.Now().Before(b.until) {
		return time.Until(b.until)
	}
	return 0
}

// fail 记录一次配对密码错误，单 IP 连续输错达到上限后封禁一段时间。
func (s *DirectServer) fail(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.fails[ip]
	b.count++
	if b.count >= directMaxFails {
		b.count = 0
		b.until = time.Now().Add(directBlock)
	}
	s.fails[ip] = b
}

// handle 处理一次主控端直连：校验配对密码 → 拉起会话进程 → 回执。
func (s *DirectServer) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	remote := c.RemoteAddr().String()
	ip, _, _ := net.SplitHostPort(remote)
	conn := transport.WrapTCP(c)
	hello, err := proto.ReadHello(conn)
	if err != nil {
		log.Printf("直连握手失败（%s）: %v", remote, err)
		return
	}
	if hello.Role != "viewer" {
		log.Printf("直连来源 %s 角色非法（%q），已拒绝", remote, hello.Role)
		return
	}
	// 连续输错配对密码的来源在封禁期内直接拒绝，但先回一帧说明原因：
	// 否则主控端只能看到连接被重置，无法判断是密码错还是对方没响应。
	if wait := s.blockedFor(ip); wait > 0 {
		mins := int(wait.Minutes()) + 1
		log.Printf("来源 %s 认证失败次数过多，%d 分钟后可再试", remote, mins)
		_ = conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlErr,
			Payload: []byte(fmt.Sprintf("配对密码错误次数过多，请 %d 分钟后再试；重启对方 FarDesk 可立即解除", mins))})
		return
	}
	hostname, _ := os.Hostname()
	info := proto.SessionInfo{
		Hostname:    hostname,
		OS:          fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		Agent:       agentVersion,
		DeviceCode:  s.code,
		ControlPort: s.port,
		// 能力位图取交集：主控端未上报（旧版本）时为 0，对方回退版本门控。
		Caps: hello.Caps & proto.AgentCaps(),
	}
	if err := proto.ServerHandshake(conn, s.key, info); err != nil {
		s.fail(ip)
		log.Printf("直连认证失败（%s）: %v", remote, err)
		return
	}
	f, err := conn.ReadFrame()
	if err != nil || f.Chan != proto.ChanCtrl || f.Type != proto.CtrlDirectOffer {
		log.Printf("直连缺少会话参数（%s），已拒绝", remote)
		return
	}
	var offer proto.DirectOffer
	if err := json.Unmarshal(f.Payload, &offer); err != nil || offer.ViewerAddr == "" || offer.Password == "" {
		writeDirectResult(conn, proto.DirectResult{Message: "会话参数不完整"})
		return
	}
	if err := s.spawn(offer); err != nil {
		log.Printf("已通过认证但拉起会话失败（%s）: %v", remote, err)
		writeDirectResult(conn, proto.DirectResult{Message: err.Error()})
		return
	}
	log.Printf("已接受 %s 的连接，会话进程正在回连 %s", remote, offer.ViewerAddr)
	writeDirectResult(conn, proto.DirectResult{OK: true})
	if s.onAccept != nil {
		s.onAccept(fmt.Sprintf("%s 已连接本机", remote))
	}
}

// spawn 拉起无界面会话进程，复用「受控端回连主控端」的既有链路。
func (s *DirectServer) spawn(offer proto.DirectOffer) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("监听已关闭")
	}
	if s.child != nil {
		s.mu.Unlock()
		return errors.New("本机已有会话进行中，请先在对方结束上一次会话")
	}
	s.mu.Unlock()

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	mode := offer.Mode
	if mode != "tcp" && mode != "udp" && mode != "quic" && mode != "auto" {
		mode = "auto"
	}
	args := []string{
		"-c", offer.ViewerAddr,
		"-pass", offer.Password,
		"-noelevate",
		"-approve", "always",
		"-retry", "3",
		"-mode", mode,
		"-fps", strconv.Itoa(offer.FPS),
		"-quality", strconv.Itoa(offer.Quality),
	}
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.mu.Lock()
	s.child = cmd
	s.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		s.mu.Lock()
		if s.child == cmd {
			s.child = nil
		}
		s.mu.Unlock()
	}()
	return nil
}

func writeDirectResult(conn proto.FrameConn, res proto.DirectResult) {
	payload, _ := json.Marshal(res)
	_ = conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlDirectResult, Payload: payload})
}

// DirectConnect 主控端直连对方的设备端口。成功后对方会拉起会话进程回连本机，
// 调用方继续等待既有回连即可。code 为本机输入的目标设备码，对方上报的设备码
// 不一致说明连到了错误的机器，直接中止；对方未上报时跳过核对。
func DirectConnect(ip string, port int, key, code, viewerAddr, sessPass, mode string, fps, quality int) error {
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	conn, err := transport.DialTCP(addr, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	hostname, _ := os.Hostname()
	hello := proto.Hello{
		OS:       fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		Hostname: hostname,
		Agent:    agentVersion,
		Role:     "viewer",
		Caps:     proto.ViewerCaps(),
	}
	info, err := proto.ClientHandshake(conn, hello, key)
	if err != nil {
		return err
	}
	if code != "" && info.DeviceCode != "" && info.DeviceCode != code {
		return fmt.Errorf("设备码不匹配：该地址是 %s，不是 %s", info.DeviceCode, code)
	}
	offer := proto.DirectOffer{
		ViewerAddr: viewerAddr,
		Password:   sessPass,
		Mode:       mode,
		FPS:        fps,
		Quality:    quality,
	}
	payload, _ := json.Marshal(offer)
	if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlDirectOffer, Payload: payload}); err != nil {
		return fmt.Errorf("发送会话参数失败: %w", err)
	}
	f, err := conn.ReadFrame()
	if err != nil {
		return fmt.Errorf("读取直连结果失败: %w", err)
	}
	switch {
	case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlDirectResult:
		var res proto.DirectResult
		if err := json.Unmarshal(f.Payload, &res); err != nil {
			return fmt.Errorf("解析直连结果失败: %w", err)
		}
		if !res.OK {
			return fmt.Errorf("对方拒绝: %s", res.Message)
		}
		return nil
	case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlErr:
		return fmt.Errorf("对方拒绝: %s", strings.TrimSpace(string(f.Payload)))
	default:
		return fmt.Errorf("直连应答非法: chan=%d type=%d", f.Chan, f.Type)
	}
}
