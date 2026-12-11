//go:build windows

package agent

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// promoteToActiveSession 当 agent 由「临时服务」以 SYSTEM 身份在 Session 0 启动时，
// 把自身重新拉起一份到已登录用户的交互式会话（Session 0 拿不到桌面）。
// 成功拉起后返回 true，调用方应直接退出当前进程。
func promoteToActiveSession(password string) bool {
	own, err := currentSession()
	if err != nil || own != 0 {
		return false
	}
	// CreateProcessAsUser 要求调用方令牌启用「分配主令牌」与「提高配额」特权；
	// 服务令牌默认只持有未启用，必须显式开启，否则返回 Access is denied。
	enablePrivileges(
		"SeAssignPrimaryTokenPrivilege",
		"SeIncreaseQuotaPrivilege",
		"SeTcbPrivilege",
		"SeImpersonatePrivilege",
	)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if promoteOnce(password) {
			return true
		}
		if time.Now().After(deadline) {
			log.Printf("未找到可用的交互式登录会话，保持 Session 0 运行（画面可能为黑屏）")
			return false
		}
		time.Sleep(time.Second)
	}
}

func promoteOnce(password string) bool {
	own, _ := currentSession()
	candidates := make([]uint32, 0, 4)
	if active := windows.WTSGetActiveConsoleSessionId(); active != 0xFFFFFFFF {
		candidates = append(candidates, active)
	}
	for sid := uint32(1); sid < 6; sid++ {
		if sid != own && (len(candidates) == 0 || candidates[0] != sid) {
			candidates = append(candidates, sid)
		}
	}
	// 首选以 SYSTEM 身份进入会话：只有 SYSTEM 能打开该会话的 Winlogon 桌面，
	// 锁屏状态下才能采集画面并注入解锁按键。失败再退回用户令牌。
	if !systemTried && len(candidates) > 0 {
		systemTried = true
		if spawnSystemInSession(candidates[0], password) {
			log.Printf("已以 SYSTEM 身份提升到会话 %d 运行", candidates[0])
			return true
		}
	}
	for _, sid := range candidates {
		if sid == own {
			continue
		}
		var tok windows.Token
		if err := windows.WTSQueryUserToken(sid, &tok); err != nil {
			logOnce(sid, "会话 %d 取用户令牌失败: %v", sid, err)
			continue
		}
		var primary windows.Token
		err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil,
			windows.SecurityImpersonation, windows.TokenPrimary, &primary)
		tok.Close()
		if err != nil {
			logOnce(sid, "会话 %d 复制用户令牌失败: %v", sid, err)
			continue
		}
		ok := startWithToken(primary, password, sid)
		if !ok && !taskTried {
			// CreateProcessAsUser 被拒时改走计划任务（InteractiveToken 免密码）。
			taskTried = true
			ok = launchViaTask(primary, password, sid)
		}
		primary.Close()
		if ok {
			log.Printf("已提升到会话 %d 运行", sid)
			return true
		}
	}
	return false
}

// beenLogged 记录已输出过的会话探测错误，避免 20 秒轮询刷屏。
var (
	beenLoggedMu sync.Mutex
	beenLogged   = map[uint32]bool{}
)

// systemTried 保证「以 SYSTEM 身份进入会话」每进程只尝试一次。
var systemTried bool

func logOnce(sid uint32, format string, args ...any) {
	beenLoggedMu.Lock()
	if beenLogged[sid] {
		beenLoggedMu.Unlock()
		return
	}
	beenLogged[sid] = true
	beenLoggedMu.Unlock()
	log.Printf(format, args...)
}

// startWithToken 用给定主令牌在目标会话创建 agent。
func startWithToken(token windows.Token, password string, sid uint32) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	args := append([]string{exe}, os.Args[1:]...)
	args = append(args, "-pass", password)
	return startProcessInSession(token, args, sid)
}

// startProcessInSession 用给定主令牌在目标会话创建本程序实例。
func startProcessInSession(token windows.Token, args []string, sid uint32) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	escaped := make([]string, len(args))
	for i := range args {
		escaped[i] = syscall.EscapeArg(args[i])
	}
	cmdLine, err := windows.UTF16PtrFromString(strings.Join(escaped, " "))
	if err != nil {
		return false
	}
	appName, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return false
	}
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	desktop, _ := windows.UTF16PtrFromString(`winsta0\default`)

	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, token, false); err == nil {
		defer windows.DestroyEnvironmentBlock(env)
	}

	si := &windows.StartupInfo{Desktop: desktop}
	si.Cb = uint32(unsafe.Sizeof(*si))
	var pi windows.ProcessInformation
	// Keep the interactive desktop clear; a console can cover local input.
	err = windows.CreateProcessAsUser(token, appName, cmdLine, nil, nil, false,
		windows.CREATE_UNICODE_ENVIRONMENT|windows.CREATE_NO_WINDOW, env, dir, si, &pi)
	if err != nil {
		logOnce(sid+0x100, "会话 %d 内启动失败: %v", sid, err)
		return false
	}
	windows.CloseHandle(pi.Process)
	windows.CloseHandle(pi.Thread)
	return true
}

// tokenSessionID 对应 TOKEN_INFORMATION_CLASS 的 TokenSessionId。
const tokenSessionID = 12

// spawnSystemInSession 以 SYSTEM 身份进入目标会话。
//
// 关键差异：只有 SYSTEM 进程才有权限打开该会话的 Winlogon 桌面，
// 因此锁屏状态下只有这条路径能采集画面并注入解锁按键。
func spawnSystemInSession(sid uint32, password string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	args := append([]string{exe}, os.Args[1:]...)
	args = append(args, "-pass", password)
	return spawnSelfInSystemSession(sid, args)
}

// spawnSelfInSystemSession 复制当前 SYSTEM 令牌、改到目标会话后启动本程序。
// args 为完整命令行（含 argv[0]）。
func spawnSelfInSystemSession(sid uint32, args []string) bool {
	if own, err := currentSession(); err != nil || own != 0 {
		return false
	}
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &self); err != nil {
		logOnce(0x300, "打开当前令牌失败: %v", err)
		return false
	}
	defer self.Close()
	var dup windows.Token
	if err := windows.DuplicateTokenEx(self, windows.MAXIMUM_ALLOWED, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &dup); err != nil {
		logOnce(0x301, "复制 SYSTEM 令牌失败: %v", err)
		return false
	}
	defer dup.Close()
	sidVal := int32(sid)
	if err := windows.SetTokenInformation(dup, tokenSessionID,
		(*byte)(unsafe.Pointer(&sidVal)), 4); err != nil {
		logOnce(0x302, "设置令牌会话 ID 失败: %v", err)
		return false
	}
	return startProcessInSession(dup, args, sid)
}

// spawnAgentInConsoleSession 在控制台（登录界面或已登录用户）会话内拉起一个
// 会话 agent，供无人值守监听把直连请求转成反向回连。返回实际使用的会话 ID。
// 目标会话无人登录时同样可用：SYSTEM 进程能进入 Winlogon 桌面。
func spawnAgentInConsoleSession(extra []string) (uint32, error) {
	sid := consoleSessionID()
	if sid == 0 {
		return 0, fmt.Errorf("未找到可用的控制台会话")
	}
	// CreateProcessAsUser 需要这些特权；任务计划以 SYSTEM 启动时默认只有部分启用。
	enablePrivileges(
		"SeAssignPrimaryTokenPrivilege",
		"SeIncreaseQuotaPrivilege",
		"SeTcbPrivilege",
		"SeImpersonatePrivilege",
	)
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	args := append([]string{exe}, extra...)
	if spawnSelfInSystemSession(sid, args) {
		return sid, nil
	}
	var tok windows.Token
	if err := windows.WTSQueryUserToken(sid, &tok); err != nil {
		return 0, fmt.Errorf("会话 %d 取用户令牌失败: %v", sid, err)
	}
	defer tok.Close()
	var primary windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &primary); err != nil {
		return 0, fmt.Errorf("会话 %d 复制用户令牌失败: %v", sid, err)
	}
	defer primary.Close()
	if !startProcessInSession(primary, args, sid) {
		return 0, fmt.Errorf("会话 %d 内启动受控端失败", sid)
	}
	return sid, nil
}

// consoleSessionID 返回控制台会话 ID；没有活动控制台时回退到首个用户会话。
func consoleSessionID() uint32 {
	if active := windows.WTSGetActiveConsoleSessionId(); active != 0xFFFFFFFF && active != 0 {
		return active
	}
	for _, s := range enumerateSessions() {
		if s.ID == 0 || strings.Contains(strings.ToLower(s.Name), "service") {
			continue
		}
		if s.State == 0 || s.State == 1 {
			return s.ID
		}
	}
	return 0
}

func currentSession() (uint32, error) {
	var sid uint32
	err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &sid)
	return sid, err
}

var (
	wtsapi32                      = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSQuerySessionInfoW      = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSEnumerateSessionsW     = wtsapi32.NewProc("WTSEnumerateSessionsW")
	procWTSFreeMemory             = wtsapi32.NewProc("WTSFreeMemory")
	user32                        = windows.NewLazySystemDLL("user32.dll")
	procGetProcessWindowStation   = user32.NewProc("GetProcessWindowStation")
	procGetUserObjectInformationW = user32.NewProc("GetUserObjectInformationW")
)

type wtsSessionInfo struct {
	SessionID      uint32
	WinStationName *uint16
	State          uint32
}

// sessionEntry 会话清单条目
type sessionEntry struct {
	ID    uint32
	Name  string
	State uint32
}

// enumerateSessions 枚举本机会话。
func enumerateSessions() []sessionEntry {
	var list *wtsSessionInfo
	var count uint32
	r, _, _ := procWTSEnumerateSessionsW.Call(0, 0, 1,
		uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&count)))
	if r == 0 || list == nil {
		return nil
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(list)))
	out := make([]sessionEntry, 0, count)
	for _, s := range unsafe.Slice(list, int(count)) {
		out = append(out, sessionEntry{
			ID:    s.SessionID,
			Name:  windows.UTF16PtrToString(s.WinStationName),
			State: s.State,
		})
	}
	return out
}

// logSessions 输出本机会话清单（状态/名称），用于判断桌面是否可见。
func logSessions() {
	for _, s := range enumerateSessions() {
		log.Printf("会话 %d: %s（%s）", s.ID, s.Name, sessionStateText(s.State))
	}
}

// reconnectDisconnectedSessions 把「已断开」的会话重新挂回物理控制台。
//
// RDP 断开后会话依然存在，但桌面停止渲染，GDI 采集只能拿到黑屏/最后一帧；
// tscon 把会话接回 console 后画面恢复（会话仍是锁定状态，由解锁逻辑处理）。
// 只有 SYSTEM / Session 0 才有权限重挂。
func reconnectDisconnectedSessions() {
	if sid, err := currentSession(); err != nil || sid != 0 {
		return
	}
	for _, s := range enumerateSessions() {
		if s.State != 4 || s.ID == 0 {
			continue
		}
		if strings.Contains(strings.ToLower(s.Name), "service") {
			continue
		}
		out, err := exec.Command("tscon.exe", strconv.FormatUint(uint64(s.ID), 10), "/dest:console").CombinedOutput()
		if err != nil {
			log.Printf("会话 %d（%s）重挂控制台失败: %v（%s）", s.ID, s.Name, err, strings.TrimSpace(decodeOEM(out)))
			continue
		}
		log.Printf("会话 %d（%s）原为断开状态，已重挂到物理控制台", s.ID, s.Name)
		time.Sleep(1500 * time.Millisecond)
	}
}

// wtsConnectState 返回会话连接状态（0=Active，4=Disconnected 等）。
func wtsConnectState(sid uint32) uint32 {
	var buf *uint16
	var n uint32
	// WTSConnectState = 8，返回 4 字节状态值
	r, _, _ := procWTSQuerySessionInfoW.Call(0, uintptr(sid), 8, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)))
	if r == 0 || buf == nil {
		return 0xFFFFFFFF
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(buf)))
	if n < 4 {
		return 0xFFFFFFFF
	}
	return *(*uint32)(unsafe.Pointer(buf))
}

// windowStation 返回进程所在窗口站名称，用于排查「Session 0 无桌面」类问题。
func windowStation() string {
	h, _, _ := procGetProcessWindowStation.Call()
	if h == 0 {
		return ""
	}
	buf := make([]uint16, 256)
	var n uint32
	// UOI_NAME = 2
	r, _, _ := procGetUserObjectInformationW.Call(h, 2,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// sessionStateText 会话状态的中文描述。
func sessionStateText(state uint32) string {
	switch state {
	case 0:
		return "Active"
	case 1:
		return "Connected"
	case 4:
		return "Disconnected（已断开，桌面不可见）"
	case 5:
		return "Idle"
	default:
		return "Unknown"
	}
}

// enablePrivileges 在当前进程令牌中启用指定特权，忽略不存在的项。
func enablePrivileges(names ...string) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return
	}
	defer tok.Close()
	for _, name := range names {
		p, err := windows.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, p, &luid); err != nil {
			continue
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		tp.Privileges[0].Luid = luid
		tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
			log.Printf("启用特权 %s 失败: %v", name, err)
		}
	}
}
