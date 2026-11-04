//go:build windows

// Package deploy 自动推送受控端 agent：SMB 拷贝 + schtasks 交互式启动 + 退出清理。
//
// 流程：
//  1. WNetAddConnection2 以管理员凭据连接 \\<ip>\C$；
//  2. 拷贝 agent exe 与启动脚本到 C:\ProgramData\FarDesk；
//  3. schtasks 创建 /IT 任务（交互式会话，能采集桌面）并立即运行；
//  4. 删除任务、断开 SMB 连接；会话结束后由 Cleanup 删除远端文件。
package deploy

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	remoteRoot   = `C:\ProgramData\FarDesk`
	taskName     = "FarDeskAgent"
	agentAMD64   = "fardesk-agent-amd64.exe"
	agent386     = "fardesk-agent-386.exe"
	launcherName = "start-agent.bat"

	resourcetypeDisk = 0x00000001
)

var (
	mpr                 = windows.NewLazySystemDLL("mpr.dll")
	procWNetAddConn2    = mpr.NewProc("WNetAddConnection2W")
	procWNetCancelConn2 = mpr.NewProc("WNetCancelConnection2W")
)

// Target 目标电脑
type Target struct {
	IP       string
	User     string
	Password string
}

// Options 推送参数
type Options struct {
	LocalIP  string // 主控端在目标网络中的 IP（agent 回连地址）
	Port     int    // 主控端监听端口
	Password string // 会话密码（agent 侧从环境变量读取）
	FPS      int
	Quality  int
	AgentDir string // 本地 agent 所在目录
}

// Result 推送结果
type Result struct {
	RemoteDir  string
	ViewerAddr string
	Agents     []string
}

type netResource struct {
	Scope       uint32
	Type        uint32
	DisplayType uint32
	Usage       uint32
	LocalName   *uint16
	RemoteName  *uint16
	Comment     *uint16
	Provider    *uint16
}

// Push 推送 agent 到目标电脑并启动。
func Push(t Target, opt Options) (Result, error) {
	ip := strings.TrimSpace(t.IP)
	if ip == "" {
		return Result{}, fmt.Errorf("目标 IP 为空")
	}
	if opt.Port <= 0 {
		opt.Port = 48731
	}
	if opt.FPS != 30 && opt.FPS != 60 {
		opt.FPS = 30
	}
	if opt.Quality < 50 || opt.Quality > 95 {
		opt.Quality = 90
	}
	if opt.LocalIP == "" {
		opt.LocalIP = LocalIPFor(ip)
	}
	if opt.LocalIP == "" {
		return Result{}, fmt.Errorf("无法确定本机在目标网络中的 IP")
	}

	agents, err := FindAgents(opt.AgentDir)
	if err != nil {
		return Result{}, err
	}

	if err := connectSMB(ip, t.User, t.Password); err != nil {
		return Result{}, err
	}
	defer disconnectSMB(ip)

	remoteDir := `\\` + ip + `\C$\ProgramData\FarDesk`
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("创建远端目录失败（请确认目标已开启 C$ 共享）: %w", err)
	}

	copied := make([]string, 0, len(agents))
	for _, src := range agents {
		dst := filepath.Join(remoteDir, filepath.Base(src))
		if err := copyFile(src, dst); err != nil {
			return Result{}, fmt.Errorf("拷贝 %s 失败: %w", filepath.Base(src), err)
		}
		copied = append(copied, filepath.Base(src))
	}

	viewerAddr := net.JoinHostPort(opt.LocalIP, fmt.Sprintf("%d", opt.Port))
	script := buildLauncher(viewerAddr, opt, copied)
	if err := os.WriteFile(filepath.Join(remoteDir, launcherName), []byte(script), 0o644); err != nil {
		return Result{}, fmt.Errorf("写入启动脚本失败: %w", err)
	}

	if err := runTask(ip, t.User, t.Password, remoteRoot+`\`+launcherName); err != nil {
		return Result{}, err
	}

	// 脚本已启动 agent，删除脚本避免密码长期留在磁盘
	go func() {
		time.Sleep(5 * time.Second)
		_ = os.Remove(filepath.Join(remoteDir, launcherName))
	}()

	return Result{RemoteDir: remoteDir, ViewerAddr: viewerAddr, Agents: copied}, nil
}

// Cleanup 删除目标电脑上的 agent 文件（需管理员凭据）。
func Cleanup(t Target, files []string) {
	ip := strings.TrimSpace(t.IP)
	if ip == "" {
		return
	}
	if err := connectSMB(ip, t.User, t.Password); err != nil {
		return
	}
	defer disconnectSMB(ip)

	for _, name := range files {
		path := `\\` + ip + `\C$\ProgramData\FarDesk\` + name
		for i := 0; i < 3; i++ {
			if err := os.Remove(path); err == nil || os.IsNotExist(err) {
				break
			}
			time.Sleep(2 * time.Second)
		}
	}
}

// FindAgents 在目录中查找可用的 agent exe（amd64 / 386）。
func FindAgents(dir string) ([]string, error) {
	if dir == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		dir = filepath.Dir(exe)
	}
	var found []string
	seen := map[string]bool{}
	for _, d := range []string{dir, filepath.Join(dir, "dist")} {
		for _, name := range []string{agentAMD64, agent386} {
			if seen[name] {
				continue
			}
			p := filepath.Join(d, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				found = append(found, p)
				seen[name] = true
			}
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("未找到 %s / %s", agentAMD64, agent386)
	}
	// amd64 优先
	if len(found) == 2 && strings.Contains(found[0], agent386) {
		found[0], found[1] = found[1], found[0]
	}
	return found, nil
}

// LocalIPFor 通过 UDP 路由查询本机到目标的可达 IP（不实际发包）。
func LocalIPFor(target string) string {
	c, err := net.Dial("udp", net.JoinHostPort(target, "48731"))
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

func buildLauncher(viewerAddr string, opt Options, agents []string) string {
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("setlocal\r\n")
	b.WriteString("set \"FARDESK_PASS=" + opt.Password + "\"\r\n")
	b.WriteString("cd /d \"%~dp0\"\r\n")
	has64, has32 := false, false
	for _, a := range agents {
		switch strings.ToLower(a) {
		case agentAMD64:
			has64 = true
		case agent386:
			has32 = true
		}
	}
	args := fmt.Sprintf("-c %s -fps %d -quality %d -mode tcp", viewerAddr, opt.FPS, opt.Quality)
	if has64 {
		b.WriteString("if /I \"%PROCESSOR_ARCHITECTURE%\"==\"AMD64\" if exist \"%~dp0" + agentAMD64 + "\" (\r\n")
		b.WriteString("  start \"\" \"%~dp0" + agentAMD64 + "\" " + args + "\r\n")
		b.WriteString("  goto :eof\r\n")
		b.WriteString(")\r\n")
	}
	if has32 {
		b.WriteString("if exist \"%~dp0" + agent386 + "\" start \"\" \"%~dp0" + agent386 + "\" " + args + "\r\n")
	}
	b.WriteString("endlocal\r\n")
	return b.String()
}

func connectSMB(ip, user, password string) error {
	remote, err := windows.UTF16PtrFromString(`\\` + ip + `\C$`)
	if err != nil {
		return err
	}
	var userPtr, passPtr *uint16
	if user != "" {
		userPtr, _ = windows.UTF16PtrFromString(user)
	}
	if password != "" {
		passPtr, _ = windows.UTF16PtrFromString(password)
	}
	nr := netResource{Type: resourcetypeDisk, RemoteName: remote}
	ret, _, _ := procWNetAddConn2.Call(
		uintptr(unsafe.Pointer(&nr)),
		uintptr(unsafe.Pointer(passPtr)),
		uintptr(unsafe.Pointer(userPtr)),
		0,
	)
	// 85 = ERROR_ALREADY_ASSIGNED，视为已连接
	if ret != 0 && ret != 85 {
		return fmt.Errorf("SMB 连接失败（%s）: %s", ip, errnoText(uint32(ret)))
	}
	return nil
}

func disconnectSMB(ip string) {
	remote, err := windows.UTF16PtrFromString(`\\` + ip + `\C$`)
	if err != nil {
		return
	}
	_, _, _ = procWNetCancelConn2.Call(uintptr(unsafe.Pointer(remote)), 0, 0)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Remove(dst)
	return os.Rename(tmp, dst)
}

func errnoText(code uint32) string {
	return windows.Errno(code).Error()
}

// runTask 通过 schtasks 在目标机创建交互式任务并立即运行，成功后删除任务定义。
func runTask(ip, user, password, scriptPath string) error {
	taskUser := user
	if taskUser != "" && !strings.Contains(taskUser, `\`) && !strings.Contains(taskUser, "@") {
		taskUser = `.\` + taskUser
	}

	createArgs := []string{
		"/create", "/s", ip,
		"/tn", taskName,
		"/tr", `cmd.exe /c "` + scriptPath + `"`,
		"/sc", "once", "/st", "23:59",
		"/it", "/rl", "HIGHEST", "/f",
	}
	if user != "" {
		createArgs = append(createArgs, "/u", user, "/p", password)
	}
	if taskUser != "" {
		createArgs = append(createArgs, "/ru", taskUser)
		if password != "" {
			createArgs = append(createArgs, "/rp", password)
		}
	}
	if out, err := schtasks(createArgs...); err != nil {
		return fmt.Errorf("创建计划任务失败: %w（%s）", err, out)
	}

	runArgs := []string{"/run", "/s", ip, "/tn", taskName}
	if user != "" {
		runArgs = append(runArgs, "/u", user, "/p", password)
	}
	if out, err := schtasks(runArgs...); err != nil {
		deleteTask(ip, user, password)
		return fmt.Errorf("启动计划任务失败: %w（%s）", err, out)
	}

	// 任务已启动，立即删除定义
	deleteTask(ip, user, password)
	return nil
}

func deleteTask(ip, user, password string) {
	args := []string{"/delete", "/s", ip, "/tn", taskName, "/f"}
	if user != "" {
		args = append(args, "/u", user, "/p", password)
	}
	_, _ = schtasks(args...)
}

func schtasks(args ...string) (string, error) {
	cmd := exec.Command("schtasks.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(decodeOEM(out)), err
}

// decodeOEM 将 schtasks 的 OEM 代码页输出转为 UTF-8。
func decodeOEM(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	n, err := windows.MultiByteToWideChar(1 /*CP_OEMCP*/, 0, &b[0], int32(len(b)), nil, 0)
	if err != nil || n <= 0 {
		return string(b)
	}
	buf := make([]uint16, n)
	if _, err := windows.MultiByteToWideChar(1, 0, &b[0], int32(len(b)), &buf[0], n); err != nil {
		return string(b)
	}
	return windows.UTF16ToString(buf)
}
