//go:build windows

package agent

// 无人值守：固定配对密码（PairKey）鉴权 + 开机自启监听。
//
// 目标机在界面里开启「开机自启」后，会写入系统级计划任务（SYSTEM，开机启动），
// 由本程序以 -listen 模式常驻监听控制端口。主控端用设备里保存的配对密码直连，
// 校验通过后监听进程在控制台会话（登录界面或已登录用户）内拉起一个反向回连的
// agent，复用既有会话链路，实现「没人登录、没人点确认也能连」。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"fardesk/internal/proto"
	"fardesk/internal/store"
	"fardesk/internal/transport"
)

const (
	// unattendedTask 系统计划任务名（开机启动，SYSTEM 身份）
	unattendedTask = "FarDeskUnattended"
	// unattendedRule 控制端口的防火墙规则名
	unattendedRule = "FarDesk-Agent-Control"
	// unattendedFileName 无人值守配置文件名（%ProgramData%\FarDesk）
	unattendedFileName = "unattended.json"
	// unattendedExeName 安装到 ProgramData 的程序名
	unattendedExeName = "FarDesk.exe"
	// pairKeyAlphabet 去掉易混淆的 I/L/O/U/0/1，便于人工输入。
	pairKeyAlphabet = "23456789ABCDEFGHJKMNPQRSTVWXYZ"
	pairKeyLength   = 8
	// waitTimeout WaitForSingleObject 的超时返回值
	waitTimeout = 0x00000102
)

// UnattendedConfig 本机无人值守配置
type UnattendedConfig struct {
	Enabled bool
	PairKey string
	Port    int
}

// UnattendedStatus 供界面展示的本机无人值守状态
type UnattendedStatus struct {
	Enabled bool
	Running bool
	PairKey string
	Port    int
	ExePath string
}

// unattendedFile 配置文件的持久化结构
type unattendedFile struct {
	Enabled    bool   `json:"enabled"`
	PairKeyEnc string `json:"pairKeyEnc,omitempty"`
	Port       int    `json:"port,omitempty"`
	UpdatedAt  int64  `json:"updatedAt,omitempty"`
}

// unattendedDir 返回 %ProgramData%\FarDesk（不存在时创建；普通用户无写权限）。
func unattendedDir() (string, error) {
	base := strings.TrimSpace(os.Getenv("ProgramData"))
	if base == "" {
		base = `C:\ProgramData`
	}
	dir := filepath.Join(base, "FarDesk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建 %s 失败: %w", dir, err)
	}
	return dir, nil
}

// loadUnattendedConfig 读取本机无人值守配置；不存在或损坏时返回未启用。
func loadUnattendedConfig() UnattendedConfig {
	dir, err := unattendedDir()
	if err != nil {
		return UnattendedConfig{Port: proto.DefaultControlPort}
	}
	cfg := UnattendedConfig{Port: proto.DefaultControlPort}
	data, err := os.ReadFile(filepath.Join(dir, unattendedFileName))
	if err != nil {
		return cfg
	}
	var f unattendedFile
	if err := json.Unmarshal(data, &f); err != nil {
		return cfg
	}
	cfg.Enabled = f.Enabled
	if f.Port > 0 && f.Port <= 65535 {
		cfg.Port = f.Port
	}
	if f.PairKeyEnc != "" {
		if key, err := store.UnprotectMachine(f.PairKeyEnc); err == nil {
			cfg.PairKey = key
		}
	}
	return cfg
}

func saveUnattendedConfig(cfg UnattendedConfig) error {
	dir, err := unattendedDir()
	if err != nil {
		return err
	}
	enc, err := store.ProtectMachine(cfg.PairKey)
	if err != nil {
		return err
	}
	f := unattendedFile{
		Enabled:    cfg.Enabled,
		PairKeyEnc: enc,
		Port:       cfg.Port,
		UpdatedAt:  time.Now().Unix(),
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, unattendedFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// NewPairKey 生成一个便于人工输入的随机配对密码。
func NewPairKey() string {
	buf := make([]byte, pairKeyLength)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	out := make([]byte, pairKeyLength)
	for i, b := range buf {
		out[i] = pairKeyAlphabet[int(b)%len(pairKeyAlphabet)]
	}
	return string(out)
}

// NormalizePairKey 规范化并校验配对密码：去空格、统一大写，4–32 位字母数字或连字符。
func NormalizePairKey(key string) (string, bool) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if len(key) < 4 || len(key) > 32 {
		return "", false
	}
	for _, r := range key {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return "", false
	}
	return key, true
}

// UnattendedStatusOf 读取本机无人值守状态，并探测控制端口是否在监听。
func UnattendedStatusOf() UnattendedStatus {
	cfg := loadUnattendedConfig()
	st := UnattendedStatus{Enabled: cfg.Enabled, PairKey: cfg.PairKey, Port: cfg.Port}
	if dir, err := unattendedDir(); err == nil {
		st.ExePath = filepath.Join(dir, unattendedExeName)
	}
	if cfg.Enabled {
		st.Running = portListening(cfg.Port)
	}
	return st
}

func portListening(port int) bool {
	if port <= 0 {
		return false
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 400*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// InstallUnattended 安装无人值守：复制程序到 ProgramData、写入配置、创建开机任务并放行端口。
// 需要管理员权限。
func InstallUnattended(pairKey string, port int) error {
	key, ok := NormalizePairKey(pairKey)
	if !ok {
		return fmt.Errorf("配对密码需为 4–32 位字母、数字或连字符")
	}
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	dir, err := unattendedDir()
	if err != nil {
		return err
	}
	dest := filepath.Join(dir, unattendedExeName)

	// 先停掉正在运行的旧监听，避免程序文件被占用、旧监听继续占着端口。
	runTimed("schtasks.exe", "/End", "/TN", unattendedTask)
	_ = saveUnattendedConfig(UnattendedConfig{Enabled: false, Port: port})
	waitPortFree(port, 5*time.Second)
	if err := copySelfTo(dest); err != nil {
		return fmt.Errorf("更新程序文件失败: %w", err)
	}
	if err := saveUnattendedConfig(UnattendedConfig{Enabled: true, PairKey: key, Port: port}); err != nil {
		return fmt.Errorf("写入配置失败: %w", err)
	}
	removeLegacyAutostart()

	// 用任务 XML 创建：关闭「仅交流电运行」并在 72 小时后停机的默认限制，
	// 否则笔记本电池供电或长期运行时会自动停止监听。
	xmlPath := filepath.Join(dir, "unattended-task.xml")
	if err := writeTaskXML(xmlPath, dest); err != nil {
		_ = saveUnattendedConfig(UnattendedConfig{Enabled: false, Port: port})
		return fmt.Errorf("生成开机任务配置失败: %w", err)
	}
	out, err := runTimed("schtasks.exe", "/Create", "/TN", unattendedTask, "/XML", xmlPath, "/F")
	_ = os.Remove(xmlPath)
	if err != nil {
		// 任务没建成功就回滚配置，避免界面显示「已启用」但实际不会被开机拉起。
		_ = saveUnattendedConfig(UnattendedConfig{Enabled: false, Port: port})
		return fmt.Errorf("创建开机自启任务失败: %v（%s）", err, out)
	}
	allowControlPort(port)
	runTimed("schtasks.exe", "/Run", "/TN", unattendedTask)
	return nil
}

// writeTaskXML 生成 UTF-16LE（带 BOM）的任务 XML，schtasks 只稳定接受这种编码。
func writeTaskXML(path, exe string) error {
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>FarDesk 无人值守监听（开机启动）</Description>
  </RegistrationInfo>
  <Triggers>
    <BootTrigger>
      <Enabled>true</Enabled>
      <Delay>PT10S</Delay>
    </BootTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>S-1-5-18</UserId>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>5</Priority>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>3</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>-listen -noelevate</Arguments>
    </Exec>
  </Actions>
</Task>`, html.EscapeString(exe))
	var buf bytes.Buffer
	buf.Write([]byte{0xFF, 0xFE})
	for _, r := range utf16.Encode([]rune(xml)) {
		buf.WriteByte(byte(r))
		buf.WriteByte(byte(r >> 8))
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// UninstallUnattended 关闭无人值守并清理全部相关残留：
// 计划任务、配置、程序副本、日志、防火墙规则，以及旧版本的启动脚本与临时服务。
func UninstallUnattended() error {
	runTimed("schtasks.exe", "/End", "/TN", unattendedTask)
	runTimed("schtasks.exe", "/Delete", "/TN", unattendedTask, "/F")

	var firstErr error
	if dir, err := unattendedDir(); err == nil {
		// 先删配置：监听进程发现配置消失后会自行退出，随后才能删除程序文件。
		if err := os.Remove(filepath.Join(dir, unattendedFileName)); err != nil && !os.IsNotExist(err) {
			firstErr = err
		}
		exe := filepath.Join(dir, unattendedExeName)
		if err := removeWithRetry(exe, 8*time.Second); err != nil && !os.IsNotExist(err) {
			// 当前进程就是 ProgramData 里的副本时无法自删：改名后登记重启删除。
			old := exe + ".del"
			_ = os.Remove(old)
			if rerr := os.Rename(exe, old); rerr == nil {
				if derr := deleteOnReboot(old); derr != nil && firstErr == nil {
					firstErr = derr
				}
			} else if firstErr == nil {
				firstErr = err
			}
		}
		_ = os.Remove(exe + ".old")
		_ = os.Remove(filepath.Join(dir, "unattended-task.xml"))
		if logPath := filepath.Join(dir, "agent.log"); os.Remove(logPath) != nil {
			_ = deleteOnReboot(logPath)
		}
		_ = os.Remove(filepath.Join(dir, deviceCodeFile))
		_ = os.Remove(dir)
		if _, statErr := os.Stat(dir); statErr == nil {
			_ = deleteOnReboot(dir)
		}
	}

	runTimed("netsh", "advfirewall", "firewall", "delete", "rule", "name="+unattendedRule)
	removeLegacyAutostart()
	removeLegacyApproval()
	return firstErr
}

// removeLegacyAutostart 清理旧版本可能留下的登录启动脚本与常驻服务。
func removeLegacyAutostart() {
	if cfg, err := os.UserConfigDir(); err == nil {
		vbs := filepath.Join(cfg, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", "FarDeskAgent.vbs")
		_ = os.Remove(vbs)
	}
	runTimed("sc.exe", "stop", "FarDeskAgentSvc")
	runTimed("sc.exe", "delete", "FarDeskAgentSvc")
}

// removeLegacyApproval 清理「始终允许」标记（属于无人值守相关配置）。
func removeLegacyApproval() {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return
	}
	_ = os.Remove(filepath.Join(cfg, "FarDesk", "approved"))
}

// copySelfTo 把当前程序复制到安装位置；旧进程仍占用目标文件时改名后写入。
func copySelfTo(dest string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Clean(src), filepath.Clean(dest)) {
		return nil
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = copyFile(src, dest)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	old := dest + ".old"
	_ = os.Remove(old)
	if rerr := os.Rename(dest, old); rerr != nil {
		return err
	}
	if err := copyFile(src, dest); err != nil {
		return err
	}
	_ = os.Remove(old)
	return nil
}

func removeWithRetry(path string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// deleteOnReboot 登记系统重启时删除目标（用于正在被自身进程占用的文件/目录）。
func deleteOnReboot(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(p, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT)
}

// waitPortFree 等待控制端口释放（旧监听进程退出需要一点时间）。
func waitPortFree(port int, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for portListening(port) && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
}

// allowControlPort 放行控制端口的入站访问（域/专用/公用网络都放行，便于异地组网）。
func allowControlPort(port int) {
	runTimed("netsh", "advfirewall", "firewall", "delete", "rule", "name="+unattendedRule)
	runTimed("netsh", "advfirewall", "firewall", "add", "rule",
		"name="+unattendedRule, "dir=in", "action=allow", "protocol=TCP",
		fmt.Sprintf("localport=%d", port), "profile=any")
}

// runTimed 静默执行系统命令（不弹控制台窗口），超时后放弃。
func runTimed(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// serveUnattended 无人值守监听主循环：校验配对密码后把直连转成反向回连的会话 agent。
func serveUnattended(passOverride string) {
	cfg := loadUnattendedConfig()
	if !cfg.Enabled {
		log.Printf("无人值守未启用，监听进程退出")
		return
	}
	key := cfg.PairKey
	if passOverride != "" {
		key = passOverride
	}
	if key == "" {
		log.Printf("无人值守缺少配对密码，监听进程退出")
		return
	}
	port := cfg.Port
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	// 与控制连接同一条安全基线：无人值守直连也走 TLS 1.3，无明文回退。
	ln, err := transport.ListenTCP(fmt.Sprintf(":%d", port))
	if err != nil {
		log.Printf("无人值守监听端口 %d 失败: %v", port, err)
		return
	}
	defer ln.Close()
	log.Printf("无人值守监听已启动：端口 %d，设备码 %s", port, deviceCode())

	// 配置被关闭或删除时自行退出，确保卸载后不残留进程。
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				if !loadUnattendedConfig().Enabled {
					log.Printf("无人值守配置已关闭，监听进程退出")
					os.Exit(0)
				}
			}
		}
	}()

	for {
		c, err := ln.AcceptRaw()
		if err != nil {
			return
		}
		go handleUnattendedConn(c, key, port)
	}
}

// handleUnattendedConn 处理一次主控端直连：握手校验配对密码 → 在控制台会话拉起会话 agent。
func handleUnattendedConn(c net.Conn, key string, port int) {
	handleUnattendedConnWith(c, key, port, spawnAgentInConsoleSession)
}

// handleUnattendedConnWith 与 handleUnattendedConn 相同，但可注入会话拉起函数（便于测试）。
func handleUnattendedConnWith(c net.Conn, key string, port int, spawn func([]string) (uint32, error)) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	remote := c.RemoteAddr().String()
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
	hostname, _ := os.Hostname()
	info := proto.SessionInfo{
		Hostname:    hostname,
		OS:          fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		Agent:       agentVersion,
		DeviceCode:  deviceCode(),
		ControlPort: port,
		// 能力位图取交集：主控端未上报（旧版本）时为 0，对方回退版本门控。
		Caps: hello.Caps & proto.AgentCaps(),
	}
	if err := proto.ServerHandshake(conn, key, info); err != nil {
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
	args := []string{
		"-c", offer.ViewerAddr,
		"-pass", offer.Password,
		"-headless", "-noelevate",
		"-approve", "always",
		"-retry", "3",
		"-fps", strconv.Itoa(offer.FPS),
		"-quality", strconv.Itoa(offer.Quality),
		"-mode", offer.Mode,
	}
	sid, err := spawn(args)
	if err != nil {
		log.Printf("无人值守拉起会话失败（%s）: %v", remote, err)
		writeDirectResult(conn, proto.DirectResult{Message: err.Error()})
		return
	}
	log.Printf("无人值守已接受 %s 的直连，会话 %d 内 agent 正在回连 %s", remote, sid, offer.ViewerAddr)
	writeDirectResult(conn, proto.DirectResult{OK: true, Message: fmt.Sprintf("已在会话 %d 启动受控端", sid)})
}

func writeDirectResult(conn proto.FrameConn, res proto.DirectResult) {
	payload, _ := json.Marshal(res)
	_ = conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlDirectResult, Payload: payload})
}

// DirectConnect 主控端直连无人值守受控端。成功后受控端会在控制台会话内拉起
// 会话 agent 并反向回连本机，调用方继续等待既有回连即可。
func DirectConnect(ip string, port int, key, viewerAddr, sessPass, mode string, fps, quality int) error {
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	addr := net.JoinHostPort(strings.TrimSpace(ip), strconv.Itoa(port))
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
	if _, err := proto.ClientHandshake(conn, hello, key); err != nil {
		return err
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
			return fmt.Errorf("受控端拒绝: %s", res.Message)
		}
		return nil
	case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlErr:
		return fmt.Errorf("受控端拒绝: %s", strings.TrimSpace(string(f.Payload)))
	default:
		return fmt.Errorf("直连应答非法: chan=%d type=%d", f.Chan, f.Type)
	}
}

// RunElevated 以管理员身份运行本程序的指定参数并等待退出码。
// 用于界面里开启/关闭无人值守（写系统任务与 ProgramData 需要提权）。
func RunElevated(args []string, timeout time.Duration) error {
	if len(args) == 0 {
		return errors.New("缺少参数")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	params, _ := windows.UTF16PtrFromString(quoteArgs(args))
	sei := shellExecuteInfo{
		CbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		FMask:        seeMaskNoCloseProcess,
		LpVerb:       verb,
		LpFile:       file,
		LpParameters: params,
		NShow:        swShowNormal,
	}
	r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r == 0 {
		return fmt.Errorf("请求管理员权限失败: %v", callErr.Error())
	}
	if sei.HProcess == 0 {
		return errors.New("未取得管理员进程句柄")
	}
	defer windows.CloseHandle(sei.HProcess)
	ms := uint32(timeout / time.Millisecond)
	event, werr := windows.WaitForSingleObject(sei.HProcess, ms)
	if werr != nil {
		return werr
	}
	if event == waitTimeout {
		return errors.New("等待管理员操作超时")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(sei.HProcess, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("管理员操作未完成（退出码 %d），详见 agent.log", code)
	}
	return nil
}
