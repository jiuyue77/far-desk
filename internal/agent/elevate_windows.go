//go:build windows

package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 单 exe 不区分角色：只有运行会话的被连接进程才借助管理员权限注入输入，
// 打开主界面本身不提权，避免用户仅仅启动 FarDesk 就被要求 UAC。
const (
	seeMaskNoCloseProcess = 0x00000040
	swShowNormal          = 1
	// waitTimeout WaitForSingleObject 的超时返回值
	waitTimeout = 0x00000102
)

type shellExecuteInfo struct {
	CbSize       uint32
	FMask        uint32
	Hwnd         windows.Handle
	LpVerb       *uint16
	LpFile       *uint16
	LpParameters *uint16
	LpDirectory  *uint16
	NShow        int32
	HInstApp     windows.Handle
	LpIDList     uintptr
	LpClass      *uint16
	HkeyClass    windows.Handle
	DwHotKey     uint32
	HIcon        windows.Handle
	HProcess     windows.Handle
}

var (
	shell32             = windows.NewLazySystemDLL("shell32.dll")
	procShellExecuteExW = shell32.NewProc("ShellExecuteExW")
)

// elevateSelf 在权限不足时以管理员身份重新启动当前进程。
// 返回 true 表示已成功拉起提权实例，调用方应直接退出。
func elevateSelf() bool {
	if os.Getenv("FARDESK_UI_STREAM") == "1" || hasArg(os.Args[1:], "-noelevate") {
		return false
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	params, _ := windows.UTF16PtrFromString(quoteArgs(os.Args[1:]))
	sei := shellExecuteInfo{
		CbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		FMask:        seeMaskNoCloseProcess,
		LpVerb:       verb,
		LpFile:       file,
		LpParameters: params,
		NShow:        swShowNormal,
	}
	r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if sei.HProcess != 0 {
		_ = windows.CloseHandle(sei.HProcess)
	}
	if r == 0 {
		log.Printf("请求管理员权限失败（继续以当前权限运行）: %v", callErr)
		return false
	}
	log.Printf("已请求管理员权限并重新启动")
	return true
}

// hasArg 判断参数列表中是否包含指定开关（兼容 -x / --x / /x）。
func hasArg(args []string, want string) bool {
	want = strings.TrimLeft(want, "-/")
	for _, a := range args {
		name := strings.ToLower(strings.TrimLeft(a, "-/"))
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		if name == want {
			return true
		}
	}
	return false
}

// quoteArgs 按 Windows 命令行规则拼接参数。
func quoteArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	return strings.Join(quoted, " ")
}

// RunElevated 以管理员身份运行本程序的指定参数并等待退出码。
// 用于界面里放行防火墙端口（写防火墙规则需要提权）。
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
		return fmt.Errorf("管理员操作未完成（退出码 %d），详见 viewer.log", code)
	}
	return nil
}
