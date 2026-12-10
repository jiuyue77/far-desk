//go:build windows

package agent

import (
	"fmt"
	"log"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"fardesk/internal/input"
)

const (
	deskReadObjects  = 0x0001
	desktopAllAccess = 0x000F01FF
)

var (
	modUser32                = windows.NewLazySystemDLL("user32.dll")
	modKernel32              = windows.NewLazySystemDLL("kernel32.dll")
	procOpenInputDesktop     = modUser32.NewProc("OpenInputDesktop")
	procCloseDesktop         = modUser32.NewProc("CloseDesktop")
	procSetThreadDesktop     = modUser32.NewProc("SetThreadDesktop")
	procGetThreadDesktop     = modUser32.NewProc("GetThreadDesktop")
	procGetUserObjectInfoWEx = modUser32.NewProc("GetUserObjectInformationW")
	procGetCurrentThreadId   = modKernel32.NewProc("GetCurrentThreadId")
)

// inputDesktopName 返回当前会话的「输入桌面」名称。
// 未锁屏时是 Default；锁屏后是 Winlogon（普通进程无法在该桌面绘制/输入）。
func inputDesktopName() string {
	h, _, _ := procOpenInputDesktop.Call(0, 0, deskReadObjects)
	if h == 0 {
		return ""
	}
	defer procCloseDesktop.Call(h)
	return desktopName(h)
}

func desktopName(h uintptr) string {
	buf := make([]uint16, 128)
	var n uint32
	// UOI_NAME = 2
	r, _, _ := procGetUserObjectInfoWEx.Call(h, 2,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// injectOnInputDesktop 在「当前输入桌面」上执行 fn。
//
// 锁屏时输入桌面是 Winlogon，而 agent 的线程挂在进程默认桌面 Default 上，
// 直接 SendInput 只会投递到 Default 队列，锁屏界面收不到按键。
// 这里把一条独占的系统线程切到输入桌面后注入，注入完再切回原桌面，
// 避免该线程后续被 Go 调度去执行采集时拿错桌面。
func injectOnInputDesktop(fn func()) error {
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		// 独立协程里的 panic 会直接结束进程，这里兜住并记录。
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("桌面注入 panic: %v", r)
				log.Printf("桌面注入 panic: %v\n%s", r, debug.Stack())
			}
		}()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		tid, _, _ := procGetCurrentThreadId.Call()
		orig, _, _ := procGetThreadDesktop.Call(tid)
		h, _, e := procOpenInputDesktop.Call(0, 0, desktopAllAccess)
		if h == 0 {
			err = fmt.Errorf("打开输入桌面失败: %v", e)
			return
		}
		defer procCloseDesktop.Call(h)
		if r, _, e := procSetThreadDesktop.Call(h); r == 0 {
			err = fmt.Errorf("切换到输入桌面失败: %v", e)
			return
		}
		defer func() {
			if orig != 0 {
				procSetThreadDesktop.Call(orig)
			}
		}()
		fn()
	}()
	<-done
	return err
}

const vkReturn = 0x0D

var (
	unlockMu        sync.Mutex
	lastUnlock      time.Time
	unlockTries     int
	lastDesktopName string
)

// tryUnlockLockedSession 检查输入桌面变化，并在目标机锁屏时尝试按下回车解锁。
//
// 空密码账户（本项目的主要部署形态）在锁屏界面直接回车即可登录；
// 有密码的账户需要键入密码，这里不做猜测，只在日志里提示人工解锁。
// 限流避免高频注入干扰其他输入。
func tryUnlockLockedSession() {
	unlockMu.Lock()
	defer unlockMu.Unlock()
	if time.Since(lastUnlock) < 5*time.Second {
		return
	}
	lastUnlock = time.Now()

	name := inputDesktopName()
	if name != lastDesktopName {
		lastDesktopName = name
		switch name {
		case "Default":
			log.Printf("输入桌面: Default（桌面可见）")
		case "Winlogon":
			log.Printf("输入桌面: Winlogon（目标机已锁屏）")
		default:
			log.Printf("输入桌面: %q", name)
		}
	}
	if name != "Winlogon" {
		return
	}
	if unlockTries >= 6 {
		return
	}
	unlockTries++
	err := injectOnInputDesktop(func() {
		_ = input.Key(vkReturn, true, false)
		_ = input.Key(vkReturn, false, false)
	})
	if err != nil {
		log.Printf("锁屏解锁注入失败: %v", err)
		return
	}
	log.Printf("已在 Winlogon 桌面注入回车尝试解锁（第 %d 次）", unlockTries)
}
