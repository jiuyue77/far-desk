//go:build windows

package agent

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"fardesk/internal/capture"
	"fardesk/internal/proto"
)

// 工具箱输出的上限与命令超时：长命令（dir /s、系统信息）输出可能很大，
// 直接回传会拖慢控制通道；超时后强制结束进程，避免一条命令卡死整个会话。
const (
	toolOutputLimit = 256 << 10
	toolExecTimeout = 30 * time.Second
)

var (
	toolKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	toolNtdll    = windows.NewLazySystemDLL("ntdll.dll")

	procGlobalMemoryStatusEx = toolKernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64       = toolKernel32.NewProc("GetTickCount64")
	procRtlGetVersion        = toolNtdll.NewProc("RtlGetVersion")
)

// handleToolRequest 解析工具箱请求并在独立协程执行，结果通过 ctrl 通道回传。
// 命令可能耗时较长，不能占用读取循环，否则心跳与输入会一起卡住。
func handleToolRequest(conn proto.FrameConn, payload []byte) {
	var req proto.ToolRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		log.Printf("工具箱请求解析失败: %v", err)
		return
	}
	if !allowed(proto.PermControl) {
		sendToolResult(conn, proto.ToolResponse{Op: req.Op, Error: "会话权限不足"})
		return
	}
	go func() {
		sendToolResult(conn, runTool(req))
	}()
}

func sendToolResult(conn proto.FrameConn, res proto.ToolResponse) {
	data, _ := json.Marshal(res)
	if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlToolResult, Payload: data}); err != nil {
		log.Printf("发送工具箱结果失败: %v", err)
	}
}

// runTool 按操作名执行工具箱动作。
func runTool(req proto.ToolRequest) proto.ToolResponse {
	res := proto.ToolResponse{Op: req.Op}
	switch req.Op {
	case proto.ToolExec:
		out, err := runConsoleCommand(req.Arg)
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolProcesses:
		out, err := listProcesses()
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolKill:
		out, err := killProcess(req.Arg)
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolSvcList:
		out, err := listServices()
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolSvcStart:
		out, err := controlService(req.Arg, true)
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolSvcStop:
		out, err := controlService(req.Arg, false)
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolStartup:
		out, err := listStartup()
		res.Output, res.Error = out, err
		res.OK = err == ""
	case proto.ToolSysInfo:
		res.Output = systemInfo()
		res.OK = true
	case proto.ToolPower:
		out, err := runPower(req.Arg)
		res.Output, res.Error = out, err
		res.OK = err == ""
	default:
		res.Error = "未知操作: " + req.Op
	}
	return res
}

// runConsoleCommand 用 cmd /C 执行命令，合并标准输出与错误输出。
func runConsoleCommand(command string) (string, string) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", "命令为空"
	}
	ctx, cancel := context.WithTimeout(context.Background(), toolExecTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "cmd.exe", "/C", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	text := truncateToolOutput(decodeConsole(out))
	if err == nil {
		return text, ""
	}
	if ctx.Err() == context.DeadlineExceeded {
		return text, "命令执行超时（30 秒），已终止"
	}
	// 命令本身返回非零退出码时也把输出带回，便于定位原因。
	return text, err.Error()
}

// listProcesses 输出 PID、内存、会话与进程名，便于直接输入 PID 结束进程。
func listProcesses() (string, string) {
	out, err := exec.Command("tasklist.exe", "/FO", "CSV", "/NH").Output()
	if err != nil {
		return "", err.Error()
	}
	rd := csv.NewReader(strings.NewReader(decodeConsole(out)))
	rd.FieldsPerRecord = -1
	rows, rerr := rd.ReadAll()
	if rerr != nil && len(rows) == 0 {
		return "", rerr.Error()
	}
	var b strings.Builder
	b.WriteString("PID      内存         会话       进程\r\n")
	for _, f := range rows {
		// CSV 列：映像名称 / PID / 会话名 / 会话号 / 内存占用
		if len(f) < 5 {
			continue
		}
		b.WriteString(fmt.Sprintf("%-8s %-12s %-10s %s\r\n", f[1], f[4], f[2], f[0]))
	}
	return truncateToolOutput(b.String()), ""
}

// killProcess 强制结束指定 PID。
func killProcess(pid string) (string, string) {
	pid = strings.TrimSpace(pid)
	if pid == "" {
		return "", "缺少进程 PID"
	}
	if _, err := strconv.Atoi(pid); err != nil {
		return "", "进程 PID 非法: " + pid
	}
	out, err := exec.Command("taskkill.exe", "/PID", pid, "/F").CombinedOutput()
	text := truncateToolOutput(decodeConsole(out))
	if err != nil {
		return text, err.Error()
	}
	return text, ""
}

// listServices 列出服务名、状态与显示名。
func listServices() (string, string) {
	m, err := mgr.Connect()
	if err != nil {
		return "", err.Error()
	}
	defer m.Disconnect()
	names, err := m.ListServices()
	if err != nil {
		return "", err.Error()
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("状态        服务名              显示名\r\n")
	for _, name := range names {
		s, err := m.OpenService(name)
		if err != nil {
			continue
		}
		state, serr := s.Query()
		cfg, cerr := s.Config()
		s.Close()
		stateText := "Unknown"
		if serr == nil {
			stateText = serviceStateName(state.State)
		}
		display := name
		if cerr == nil && cfg.DisplayName != "" {
			display = cfg.DisplayName
		}
		b.WriteString(fmt.Sprintf("%-10s %-18s %s\r\n", stateText, name, display))
	}
	return truncateToolOutput(b.String()), ""
}

// controlService 启动或停止服务，并等待到达目标状态。
func controlService(name string, start bool) (string, string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "缺少服务名"
	}
	m, err := mgr.Connect()
	if err != nil {
		return "", err.Error()
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return "", err.Error()
	}
	defer s.Close()

	if start {
		if err := s.Start(); err != nil {
			return "", err.Error()
		}
		if err := waitServiceState(s, svc.Running, 15*time.Second); err != nil {
			return "", err.Error()
		}
		return "服务已启动: " + name, ""
	}
	if _, err := s.Control(svc.Stop); err != nil {
		return "", err.Error()
	}
	if err := waitServiceState(s, svc.Stopped, 15*time.Second); err != nil {
		return "", err.Error()
	}
	return "服务已停止: " + name, ""
}

func waitServiceState(s *mgr.Service, want svc.State, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待服务状态超时（当前 %s）", serviceStateName(st.State))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func serviceStateName(s svc.State) string {
	switch s {
	case svc.Stopped:
		return "Stopped"
	case svc.StartPending:
		return "Starting"
	case svc.StopPending:
		return "Stopping"
	case svc.Running:
		return "Running"
	case svc.ContinuePending:
		return "Resuming"
	case svc.PausePending:
		return "Pausing"
	case svc.Paused:
		return "Paused"
	}
	return fmt.Sprintf("State(%d)", s)
}

// listStartup 汇总注册表 Run 键与启动文件夹中的自启动项。
func listStartup() (string, string) {
	var b strings.Builder
	type runKey struct {
		root   registry.Key
		path   string
		label  string
		access uint32
	}
	keys := []runKey{
		{registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, `HKCU\Run`, registry.QUERY_VALUE},
		{registry.LOCAL_MACHINE, `Software\Microsoft\Windows\CurrentVersion\Run`, `HKLM\Run`, registry.QUERY_VALUE},
	}
	// 64 位系统上分别读取两个注册表视图，32 位程序写入的自启动项才不会被漏掉。
	if runtime.GOARCH == "amd64" {
		keys = append(keys,
			runKey{registry.LOCAL_MACHINE, `Software\Microsoft\Windows\CurrentVersion\Run`, `HKLM\Run (64)`, registry.QUERY_VALUE | registry.WOW64_64KEY},
			runKey{registry.LOCAL_MACHINE, `Software\Microsoft\Windows\CurrentVersion\Run`, `HKLM\Run (32)`, registry.QUERY_VALUE | registry.WOW64_32KEY},
		)
	}
	found := false
	for _, k := range keys {
		key, err := registry.OpenKey(k.root, k.path, k.access)
		if err != nil {
			continue
		}
		names, err := key.ReadValueNames(0)
		if err == nil {
			for _, name := range names {
				val, _, verr := key.GetStringValue(name)
				if verr != nil {
					val = "(非字符串值)"
				}
				b.WriteString(fmt.Sprintf("[%s] %s = %s\r\n", k.label, name, val))
				found = true
			}
		}
		key.Close()
	}

	dirs := []struct{ label, path string }{
		{"当前用户启动", filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Startup`)},
		{"所有用户启动", filepath.Join(os.Getenv("ProgramData"), `Microsoft\Windows\Start Menu\Programs\Startup`)},
	}
	for _, d := range dirs {
		entries, err := os.ReadDir(d.path)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if strings.EqualFold(e.Name(), "desktop.ini") {
				continue
			}
			b.WriteString(fmt.Sprintf("[%s] %s（%s）\r\n", d.label, e.Name(), filepath.Join(d.path, e.Name())))
			found = true
		}
	}
	if !found {
		return "没有找到自启动项", ""
	}
	return truncateToolOutput(b.String()), ""
}

// systemInfo 汇总目标机基础信息，全部通过系统接口读取，不依赖外部命令。
func systemInfo() string {
	var b strings.Builder
	if host, err := os.Hostname(); err == nil {
		b.WriteString("主机名: " + host + "\r\n")
	}
	b.WriteString("系统: " + osDescription() + "\r\n")
	b.WriteString(fmt.Sprintf("CPU: %s x%d\r\n", cpuName(), runtime.NumCPU()))
	b.WriteString("内存: " + memoryText() + "\r\n")
	b.WriteString("运行时长: " + uptimeText() + "\r\n")
	b.WriteString("当前用户: " + strings.TrimSpace(os.Getenv("USERDOMAIN")+`\`+os.Getenv("USERNAME")) + "\r\n")

	list := capture.Displays()
	b.WriteString(fmt.Sprintf("显示器: %d 台\r\n", len(list)))
	for _, d := range list {
		primary := ""
		if d.Primary {
			primary = "（主）"
		}
		b.WriteString(fmt.Sprintf("  %d. %dx%d @ (%d,%d) %s%s\r\n",
			d.Index+1, d.Width, d.Height, d.Left, d.Top, d.Name, primary))
	}
	b.WriteString("受控端版本: " + agentVersion)
	return b.String()
}

// osDescription 组合产品名与内核版本号，例如 Windows 10 Pro 10.0.19045。
func osDescription() string {
	name := ""
	if key, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		if v, _, err := key.GetStringValue("ProductName"); err == nil {
			name = v
		}
		key.Close()
	}
	ver := windowsVersion()
	arch := "32 位"
	if runtime.GOARCH == "amd64" {
		arch = "64 位"
	}
	text := strings.TrimSpace(name + " " + ver)
	if text == "" {
		text = ver
	}
	return strings.TrimSpace(text + "（" + arch + "）")
}

type rtlOSVersionInfoEx struct {
	size             uint32
	major            uint32
	minor            uint32
	build            uint32
	platformID       uint32
	csdVersion       [128]uint16
	servicePackMajor uint16
	servicePackMinor uint16
	suiteMask        uint16
	productType      byte
	reserved         byte
}

// windowsVersion 用 RtlGetVersion 读取真实版本号（GetVersionEx 在新系统上会被兼容层改写）。
func windowsVersion() string {
	info := rtlOSVersionInfoEx{size: uint32(unsafe.Sizeof(rtlOSVersionInfoEx{}))}
	if r, _, _ := procRtlGetVersion.Call(uintptr(unsafe.Pointer(&info))); r != 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", info.major, info.minor, info.build)
}

// cpuName 从注册表读取处理器型号。
func cpuName() string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		return "未知"
	}
	defer key.Close()
	name, _, err := key.GetStringValue("ProcessorNameString")
	if err != nil || strings.TrimSpace(name) == "" {
		return "未知"
	}
	return strings.TrimSpace(name)
}

type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

// memoryText 输出总内存、可用内存与占用率。
func memoryText() string {
	st := memoryStatusEx{length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st))); r == 0 {
		return "未知"
	}
	const gb = 1024 * 1024 * 1024
	return fmt.Sprintf("%.1f GB（可用 %.1f GB，%d%% 已用）",
		float64(st.totalPhys)/gb, float64(st.availPhys)/gb, st.memoryLoad)
}

// uptimeText 用 GetTickCount64 计算系统运行时长。
func uptimeText() string {
	ms, _, _ := procGetTickCount64.Call()
	d := time.Duration(ms) * time.Millisecond
	days := int(d / (24 * time.Hour))
	hours := int(d/time.Hour) % 24
	minutes := int(d/time.Minute) % 60
	if days > 0 {
		return fmt.Sprintf("%d 天 %d 小时 %d 分钟", days, hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%d 小时 %d 分钟", hours, minutes)
	}
	return fmt.Sprintf("%d 分钟", minutes)
}

// runPower 执行关机/重启/注销。参数固定写死，不接受任意命令行，避免被当成远程执行通道。
func runPower(action string) (string, string) {
	var args []string
	switch action {
	case "shutdown":
		args = []string{"/s", "/t", "0", "/f"}
	case "restart":
		args = []string{"/r", "/t", "0", "/f"}
	case "logoff":
		args = []string{"/l", "/f"}
	default:
		return "", "未知电源操作: " + action
	}
	out, err := exec.Command("shutdown.exe", args...).CombinedOutput()
	text := truncateToolOutput(decodeConsole(out))
	if err != nil {
		return text, err.Error()
	}
	return text, ""
}

// decodeConsole 把控制台输出转为 UTF-8：优先按 UTF-8，失败时按 OEM 代码页解码。
func decodeConsole(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if utf8.Valid(b) {
		return string(b)
	}
	return decodeOEM(b)
}

// truncateToolOutput 限制回传输出大小，超出部分截断并提示。
func truncateToolOutput(s string) string {
	if len(s) <= toolOutputLimit {
		return s
	}
	return s[:toolOutputLimit] + "\r\n…（输出过长，已截断）"
}
