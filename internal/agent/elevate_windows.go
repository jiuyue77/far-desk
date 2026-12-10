//go:build windows

package agent

import (
	"log"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 单 exe 合并后，主控端入口不再强制管理员权限；只有受控端模式在需要时
// 才通过 UAC 提权重启自己，避免用户仅仅打开主控端界面就被要求提权。
const (
	seeMaskNoCloseProcess = 0x00000040
	swShowNormal          = 1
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
