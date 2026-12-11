//go:build windows

package deploy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"fardesk/internal/agentcfg"
)

// Share 主控端内网下载服务：自动推送失败时，目标机可用浏览器直接下载
// 带本次会话参数的 FarDesk.exe（与主控端同一个 exe，双击即自动连接），
// 无需任何命令行操作。
type Share struct {
	mu   sync.Mutex
	srv  *http.Server
	ln   net.Listener
	port int
	cfgs map[string]agentcfg.Config
	// byIP 按目标机 IP 记住下载参数：目标机用短地址 /d 下载时靠来源 IP 匹配会话；
	// 匹配不到时下发引导版，不回退上一次会话配置。
	byIP  map[string]agentcfg.Config
	amd64 []byte
	i386  []byte
}

// DefaultSharePort 下载服务默认端口（设置里可改）。
const DefaultSharePort = 8010

// NewShare 创建下载服务（Start 时才真正监听端口）。
func NewShare() *Share { return &Share{cfgs: make(map[string]agentcfg.Config)} }

// SetSession 设置某个会话的下载参数。
// targetIP 用于按下载方 IP 匹配会话，key 保留给下载页的显式链接（?s=key）。
func (s *Share) SetSession(targetIP, key, server, password, mode string, fps, quality int) {
	if mode != "udp" && mode != "quic" && mode != "auto" {
		mode = "tcp"
	}
	cfg := agentcfg.Config{Server: server, Password: password, Mode: mode, FPS: fps, Quality: quality}
	s.mu.Lock()
	if s.cfgs == nil {
		s.cfgs = make(map[string]agentcfg.Config)
	}
	if s.byIP == nil {
		s.byIP = make(map[string]agentcfg.Config)
	}
	s.cfgs[key] = cfg
	if targetIP != "" {
		s.byIP[targetIP] = cfg
	}
	s.mu.Unlock()
}

// Start 启动下载服务并常驻监听。port 为设置中的下载端口；
// 端口被占用时顺延最多 9 个，仍失败则返回错误。
func (s *Share) Start(port int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil {
		return s.port, nil
	}
	s.loadAgentsLocked()
	if len(s.amd64) == 0 && len(s.i386) == 0 {
		return 0, fmt.Errorf("主控端程序自身不可读，无法提供下载")
	}
	if port <= 0 || port > 65535 {
		port = DefaultSharePort
	}
	var (
		ln  net.Listener
		err error
	)
	for p := port; p <= port+9 && p <= 65535; p++ {
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err == nil {
			s.port = p
			break
		}
	}
	if ln == nil {
		return 0, fmt.Errorf("下载端口 %d 起连续 10 个端口均被占用: %w", port, err)
	}
	s.ln = ln
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.serve)
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s.port, nil
}

// Started 下载服务是否已在监听。
func (s *Share) Started() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srv != nil
}

// Port 返回当前监听端口，未启动时返回 0。
func (s *Share) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		return 0
	}
	return s.port
}

// URL 返回目标机可访问的短下载地址：/d 直接下发带本次会话参数的 64 位程序。
// 会话参数由下载请求的来源 IP 匹配，短地址无需携带随机 key，方便手工输入。
func (s *Share) URL(ip string) string {
	s.mu.Lock()
	port := s.port
	s.mu.Unlock()
	return fmt.Sprintf("http://%s:%d/d", ip, port)
}

// URLs 返回本机所有局域网 IPv4 的下载地址，便于多网卡时逐个尝试。
func (s *Share) URLs() []string {
	s.mu.Lock()
	port := s.port
	s.mu.Unlock()
	if port == 0 {
		return nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP.To4()
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, fmt.Sprintf("http://%s:%d/d", ip.String(), port))
		}
	}
	return out
}

// Close 停止下载服务。
func (s *Share) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil {
		_ = s.srv.Close()
		s.srv = nil
		s.ln = nil
		s.port = 0
	}
}

// loadAgentsLocked 读取当前 exe 与内嵌的另一架构版本，调用方需持锁。
// 下载页给出的就是主控端同一个程序，只是尾部追加了本次会话配置。
func (s *Share) loadAgentsLocked() {
	if len(s.amd64) > 0 || len(s.i386) > 0 {
		return
	}
	if exe, err := os.Executable(); err == nil {
		if data, rerr := os.ReadFile(exe); rerr == nil {
			if runtime.GOARCH == "386" {
				s.i386 = data
			} else {
				s.amd64 = data
			}
		}
	}
	if len(s.amd64) == 0 {
		s.amd64 = BuiltinBytes("amd64")
	}
	if len(s.i386) == 0 {
		s.i386 = BuiltinBytes("386")
	}
	// 当前架构一定可用；另一架构缺失时页面会隐藏对应链接。
	if runtime.GOARCH == "386" && len(s.i386) == 0 {
		s.i386 = s.amd64
	}
}

func (s *Share) serve(w http.ResponseWriter, r *http.Request) {
	switch strings.ToLower(r.URL.Path) {
	case "/fardesk.exe", "/agent.exe", "/fardesk-agent-amd64.exe", "/d":
		s.serveAgent(w, r, false)
	case "/fardesk-x86.exe", "/agent32.exe", "/fardesk-agent-386.exe", "/d32":
		s.serveAgent(w, r, true)
	case "/", "/index.html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, sharePageHTML(r.URL.Query().Get("s")))
	default:
		http.NotFound(w, r)
	}
}

func (s *Share) serveAgent(w http.ResponseWriter, r *http.Request, is386 bool) {
	key := r.URL.Query().Get("s")
	s.mu.Lock()
	data := s.amd64
	name := "FarDesk.exe"
	if is386 {
		data = s.i386
		name = "FarDesk-x86.exe"
	}
	cfg, ok := s.cfgs[key]
	if !ok {
		// 短地址不带 key：按下载方 IP 找对应会话，多会话并行也能下到正确配置。
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		cfg, ok = s.byIP[host]
	}
	s.mu.Unlock()
	if len(data) == 0 {
		http.Error(w, "该架构版本不可用", http.StatusNotFound)
		return
	}
	if ok {
		data = agentcfg.Append(data, cfg)
	} else {
		// 没有匹配的会话参数时下发「引导版」：装完后在目标机设置配对密码，
		// 主控端用配对码添加即可，不再回退上一次会话配置。
		data = agentcfg.Append(data, agentcfg.Config{Bootstrap: true})
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	_, _ = w.Write(data)
}

// sharePageHTML 生成下载页并把会话参数带进下载链接，避免多会话时下错配置。
func sharePageHTML(key string) string {
	suffix := ""
	if key != "" {
		suffix = "?s=" + url.QueryEscape(key)
	}
	page := strings.ReplaceAll(sharePage, "{{AGENT64}}", "/FarDesk.exe"+suffix)
	return strings.ReplaceAll(page, "{{AGENT32}}", "/FarDesk-x86.exe"+suffix)
}

// sharePage 目标机浏览器打开下载地址时看到的说明页。
const sharePage = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>FarDesk 受控端下载</title>
<style>
  body{font-family:"Microsoft YaHei UI","Segoe UI",sans-serif;background:#f3f4f6;color:#1f2328;
       display:flex;min-height:100vh;align-items:center;justify-content:center;margin:0}
  .card{background:#fff;border:1px solid #d8dde4;border-radius:12px;padding:36px 40px;max-width:520px;
        box-shadow:0 8px 28px rgba(20,30,50,.08)}
  h1{font-size:22px;margin:0 0 8px}
  p{line-height:1.7;color:#4b5563;margin:10px 0}
  .btn{display:inline-block;margin:18px 0 6px;padding:12px 22px;background:#2f6fed;color:#fff;
       border-radius:8px;text-decoration:none;font-size:16px}
  .btn:hover{background:#255fd6}
  .alt{font-size:13px}
  .tip{font-size:12px;color:#6b7280;border-top:1px solid #e5e7eb;padding-top:14px;margin-top:20px}
  code{background:#f3f4f6;border-radius:4px;padding:1px 5px}
</style>
</head>
<body>
<div class="card">
  <h1>FarDesk 受控端</h1>
  <p>与主控端是同一个 FarDesk.exe，下载后直接双击运行，无需安装、无需输入地址或密码，会自动连回主控端。</p>
  <a class="btn" href="{{AGENT64}}">下载 FarDesk.exe（64 位）</a>
  <p class="alt">32 位系统请下载 <a href="{{AGENT32}}">FarDesk-x86.exe</a></p>
  <p class="tip">运行时若弹出用户账户控制（UAC），请选「是」以启用完整的远程控制能力。
  若 Windows 提示「已保护你的电脑」，点「更多信息」→「仍要运行」。</p>
</div>
</body>
</html>
`

// FirewallRuleName 下载服务防火墙规则名（按端口区分）。
func FirewallRuleName(port int) string { return fmt.Sprintf("FarDesk-Share-%d", port) }

// FirewallAllowed 判断下载端口的入站放行规则是否已存在。
func FirewallAllowed(port int) bool {
	cmd := exec.Command("netsh", "advfirewall", "firewall", "show", "rule",
		"name="+FirewallRuleName(port))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}

// AllowFirewall 为下载端口添加入站放行规则（域/专用/公用网络全部放行）。
// 需要管理员权限，由界面通过 UAC 提权调用。
func AllowFirewall(port int) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("端口 %d 无效", port)
	}
	name := FirewallRuleName(port)
	// 旧规则可能只放行了域/专用网络，先删除再按 any 重建。
	del := exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+name)
	del.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = del.Run()
	cmd := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
		"name="+name, "dir=in", "action=allow", "protocol=TCP",
		fmt.Sprintf("localport=%d", port), "profile=any")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("添加防火墙规则失败: %v（%s）", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// LocalIPv4 返回本机首个可用的局域网 IPv4 地址（目标网段探测失败时兜底）。
func LocalIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP.To4()
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			return ip.String()
		}
	}
	return ""
}
