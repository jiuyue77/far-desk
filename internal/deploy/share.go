//go:build windows

package deploy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Share 内网下载服务：目标机还没有 FarDesk 时，用浏览器下载同一个程序。
// 下载到的就是完整的 FarDesk，运行后显示本机设备码，对方用设备码 + 配对密码连接。
type Share struct {
	mu      sync.Mutex
	srv     *http.Server
	ln      net.Listener
	port    int
	version string
	amd64   []byte
	i386    []byte
}

// DefaultSharePort 下载服务默认端口（设置里可改）。
const DefaultSharePort = 8010

// NewShare 创建下载服务（Start 时才真正监听端口）。
// version 显示在下载页上，让用户确认下载到的是同一版本。
func NewShare(version string) *Share { return &Share{version: version} }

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

// PageURL 返回目标机可访问的下载页地址，未启动时返回空串。
func (s *Share) PageURL(ip string) string {
	s.mu.Lock()
	port := s.port
	s.mu.Unlock()
	if port == 0 {
		return ""
	}
	return fmt.Sprintf("http://%s:%d", ip, port)
}

// Reachable 自检地址是否真的可用：从本机访问该地址的下载页。
// 监听没起来或选中了不存在的网卡地址时返回 false，避免把死地址交给用户。
func (s *Share) Reachable(ip string) bool {
	url := s.PageURL(ip)
	if url == "" {
		return false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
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
// 下载页给出的就是主程序本身，下载后直接运行即可。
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
}

func (s *Share) serve(w http.ResponseWriter, r *http.Request) {
	switch strings.ToLower(r.URL.Path) {
	case "/", "/index.html":
		s.servePage(w, r)
	case "/x64":
		s.serveAgent(w, "amd64")
	case "/x86":
		s.serveAgent(w, "386")
	default:
		http.NotFound(w, r)
	}
}

// servePage 下载页：按访问方浏览器 UA 推荐 32/64 位版本，两个版本都可手动点击下载。
func (s *Share) servePage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	has64, has32 := len(s.amd64) > 0, len(s.i386) > 0
	s.mu.Unlock()
	if !has64 && !has32 {
		http.Error(w, "FarDesk 程序不可用", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, renderSharePage(s.version, recommendedArch(r.UserAgent(), has64, has32), has64, has32))
}

// recommendedArch 依据访问方 UA 判断目标机位数，用于在下载页上标出推荐版本。
// Win64 / x64 / ARM64 表示 64 位系统；WOW64 表示 32 位浏览器跑在 64 位系统上。
func recommendedArch(ua string, has64, has32 bool) string {
	if !has32 {
		return "x64"
	}
	if !has64 {
		return "x86"
	}
	for _, tag := range []string{"Win64", "WOW64", "ARM64", "arm64", "x64"} {
		if strings.Contains(ua, tag) {
			return "x64"
		}
	}
	return "x86"
}

// renderSharePage 生成下载页；推荐版本只体现在按钮样式与提示文字上。
func renderSharePage(version, arch string, has64, has32 bool) string {
	var buttons strings.Builder
	if has64 {
		buttons.WriteString(shareButton("x64", "下载 64 位版 FarDesk", arch == "x64"))
	}
	if has32 {
		buttons.WriteString(shareButton("x86", "下载 32 位版 FarDesk", arch == "x86"))
	}
	note := "已根据访问本页的电脑推荐 <b>64 位版</b>。"
	switch {
	case !has64:
		note = "本机只提供 <b>32 位版</b>。"
	case !has32:
		note = "本机只提供 <b>64 位版</b>。"
	case arch == "x86":
		note = "已根据访问本页的电脑推荐 <b>32 位版</b>。"
	}
	ver := version
	if ver == "" {
		ver = "未知"
	}
	return strings.NewReplacer("{{NOTE}}", note, "{{BUTTONS}}", buttons.String(), "{{VERSION}}", ver).Replace(sharePage)
}

func shareButton(arch, label string, primary bool) string {
	class := "btn"
	if primary {
		class = "btn rec"
	}
	return `<a class="` + class + `" href="/` + arch + `">` + label + `</a>` + "\n"
}

func (s *Share) serveAgent(w http.ResponseWriter, arch string) {
	s.mu.Lock()
	data := s.amd64
	name := "FarDesk-x64.exe"
	if arch == "386" {
		data = s.i386
		name = "FarDesk-x86.exe"
	}
	s.mu.Unlock()
	if len(data) == 0 {
		http.Error(w, "该架构版本不可用", http.StatusNotFound)
		return
	}
	// 下载的就是完整程序：对方运行后用自己的设备码与配对密码接受连接，
	// 同一份文件既可以主动连别人，也可以被别人连，不含任何地址或密钥。
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	_, _ = w.Write(data)
}

// sharePage 下载页模板，{{NOTE}} 为推荐提示，{{BUTTONS}} 为架构下载按钮。
const sharePage = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>FarDesk 下载</title>
<style>
  body{font-family:"Microsoft YaHei UI","Segoe UI",sans-serif;background:#f3f4f6;color:#1f2328;
       display:flex;min-height:100vh;align-items:center;justify-content:center;margin:0;padding:24px}
  .card{background:#fff;border:1px solid #d8dde4;border-radius:12px;padding:32px 36px;max-width:520px;
        box-shadow:0 8px 28px rgba(20,30,50,.08)}
  h1{font-size:22px;margin:0 0 8px}
  .ver{font-size:12px;font-weight:500;color:#6b7280;background:#f3f4f6;border:1px solid #e5e7eb;
       border-radius:999px;padding:2px 9px;margin-left:8px;vertical-align:middle;white-space:nowrap}
  p{line-height:1.7;color:#4b5563;margin:10px 0}
  .note{background:#f0f5ff;border:1px solid #d3e0fb;border-radius:8px;padding:10px 12px;font-size:14px;color:#33415c}
  .btn{display:block;margin:10px 0;padding:13px 18px;border-radius:8px;text-decoration:none;font-size:16px;
       text-align:center;background:#eef2ff;color:#2f6fed;border:1px solid #c9d7fb}
  .btn:hover{background:#e2e9fd}
  .btn.rec{background:#2f6fed;color:#fff;border-color:#2f6fed}
  .btn.rec:hover{background:#255fd6}
  .alt{font-size:13px}
  .tip{font-size:12px;color:#6b7280;border-top:1px solid #e5e7eb;padding-top:14px;margin-top:18px}
</style>
</head>
<body>
<div class="card">
  <h1>FarDesk<span class="ver">v{{VERSION}}</span></h1>
  <p>两台电脑装的是同一个 FarDesk，没有主控端与被控端之分。下载后直接双击运行，无需安装。</p>
  <p class="note">{{NOTE}}</p>
  {{BUTTONS}}
  <p class="alt">不确定选哪个？64 位 Windows 选 64 位版（更高帧率与更高分辨率支持）；32 位 Windows 只能用 32 位版。</p>
  <p>运行后窗口顶栏会显示本机 <b>设备码</b>；把设备码和配对密码告诉对方，由对方输入后即可连接本机。</p>
  <p class="tip">首次运行若 Windows 防火墙询问是否允许网络访问，请允许<b>专用和公用网络</b>，否则对方无法连接本机。
  若 Windows 提示「已保护你的电脑」，点「更多信息」→「仍要运行」。</p>
</div>
</body>
</html>
`

// 本机入站放行规则名。TCP 覆盖会话回连、文件旁路、设备端口与下载页；
// UDP 覆盖 QUIC 回连、可靠 UDP 与局域网设备码发现，两者缺一都会表现为「连不上」。
const (
	FirewallRule    = "FarDesk-Listen"
	FirewallRuleUDP = "FarDesk-Listen-UDP"
)

// FirewallAllowed 判断 TCP 与 UDP 放行规则是否都已存在。
func FirewallAllowed() bool {
	return firewallRuleExists(FirewallRule) && firewallRuleExists(FirewallRuleUDP)
}

func firewallRuleExists(name string) bool {
	cmd := exec.Command("netsh", "advfirewall", "firewall", "show", "rule", "name="+name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}

// AllowFirewall 为给定的本机端口添加 TCP 与 UDP 入站放行规则（域/专用/公用网络）。
// 需要管理员权限，由主界面通过 UAC 提权调用；多个端口合并成一次提权，避免重复弹窗。
func AllowFirewall(tcpPorts, udpPorts []int) error {
	if err := applyFirewallRule(FirewallRule, "TCP", tcpPorts); err != nil {
		return err
	}
	return applyFirewallRule(FirewallRuleUDP, "UDP", udpPorts)
}

// applyFirewallRule 重建单条放行规则；旧规则可能端口更少，先删除再添加。
func applyFirewallRule(name, protocol string, ports []int) error {
	valid := make([]string, 0, len(ports))
	for _, p := range ports {
		if p > 0 && p <= 65535 {
			valid = append(valid, fmt.Sprint(p))
		}
	}
	if len(valid) == 0 {
		return fmt.Errorf("缺少有效的监听端口")
	}
	del := exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+name)
	del.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = del.Run()
	cmd := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
		"name="+name, "dir=in", "action=allow", "protocol="+protocol,
		"localport="+strings.Join(valid, ","), "profile=any")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("添加防火墙规则失败: %v（%s）", err, strings.TrimSpace(string(out)))
	}
	return nil
}
