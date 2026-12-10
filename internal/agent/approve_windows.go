//go:build windows

package agent

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procMessageBoxTimeoutW = windows.NewLazySystemDLL("user32.dll").NewProc("MessageBoxTimeoutW")
	procMessageBoxW        = windows.NewLazySystemDLL("user32.dll").NewProc("MessageBoxW")
)

const (
	mbYesNoCancel   = 0x00000003
	mbIconQuestion  = 0x00000020
	mbTopmost       = 0x00040000
	mbSetForeground = 0x00010000
	idYes           = 6
	idNo            = 7
	approveTimeout  = 30 * 1000 // 毫秒
)

// approveConnection 按 -approve 策略决定是否允许本次连接。
// ask：是=仅本次允许，否=始终允许（写入本机标记），取消/30 秒无响应=拒绝。
func approveConnection(policy, viewer string) bool {
	switch policy {
	case "always":
		return true
	case "deny":
		log.Printf("连接审批策略为拒绝")
		return false
	}
	if alwaysApproved() {
		return true
	}
	text := fmt.Sprintf("FarDesk 主控端 %s 请求连接本机。\n\n"+
		"是：仅允许本次\n否：始终允许此主控端\n取消：拒绝（30 秒无响应自动拒绝）", viewer)
	title := "FarDesk 连接请求"
	var ret uintptr
	if err := procMessageBoxTimeoutW.Find(); err == nil {
		ret, _, _ = procMessageBoxTimeoutW.Call(0,
			uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(text))),
			uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(title))),
			mbYesNoCancel|mbIconQuestion|mbTopmost|mbSetForeground, 0, approveTimeout)
	} else {
		// 旧系统缺少带超时的版本：保持阻塞询问，仍可正常拒绝。
		ret, _, _ = procMessageBoxW.Call(0,
			uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(text))),
			uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(title))),
			mbYesNoCancel|mbIconQuestion|mbTopmost|mbSetForeground)
	}
	switch ret {
	case idYes:
		return true
	case idNo:
		if err := saveAlwaysApproved(); err != nil {
			log.Printf("保存“始终允许”标记失败: %v", err)
		}
		return true
	default:
		log.Printf("连接请求被拒绝或超时")
		return false
	}
}

func approvalFile() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "FarDesk", "approved"), nil
}

func alwaysApproved() bool {
	path, err := approvalFile()
	if err != nil {
		return false
	}
	_, statErr := os.Stat(path)
	return statErr == nil
}

func saveAlwaysApproved() error {
	path, err := approvalFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("1"), 0o644)
}
