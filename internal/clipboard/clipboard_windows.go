//go:build windows

// Package clipboard 提供剪贴板文本读写与变化监听（轮询 GetClipboardSequenceNumber，兼容 Win7）。
package clipboard

import (
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard        = user32.NewProc("OpenClipboard")
	procCloseClipboard       = user32.NewProc("CloseClipboard")
	procEmptyClipboard       = user32.NewProc("EmptyClipboard")
	procGetClipboardData     = user32.NewProc("GetClipboardData")
	procSetClipboardData     = user32.NewProc("SetClipboardData")
	procGetClipboardSequence = user32.NewProc("GetClipboardSequenceNumber")
	procGlobalAlloc          = kernel32.NewProc("GlobalAlloc")
	procGlobalLock           = kernel32.NewProc("GlobalLock")
	procGlobalUnlock         = kernel32.NewProc("GlobalUnlock")
	procGlobalFree           = kernel32.NewProc("GlobalFree")
)

// Sequence 返回剪贴板变更序号（每次内容变化递增）。
func Sequence() uint32 {
	v, _, _ := procGetClipboardSequence.Call()
	return uint32(v)
}

// Watcher 通过序号变化判断剪贴板是否被外部修改（并发安全）。
type Watcher struct {
	mu   sync.Mutex
	last uint32
}

// Mark 记录当前序号，跳过本地刚写入的内容，避免回环。
func (w *Watcher) Mark() {
	seq := Sequence()
	w.mu.Lock()
	w.last = seq
	w.mu.Unlock()
}

// Changed 序号变化返回 true 并更新记录。
func (w *Watcher) Changed() bool {
	seq := Sequence()
	w.mu.Lock()
	defer w.mu.Unlock()
	if seq == w.last {
		return false
	}
	w.last = seq
	return true
}

// ReadText 读取剪贴板中的 CF_UNICODETEXT。
func ReadText() (string, bool) {
	if !open() {
		return "", false
	}
	defer procCloseClipboard.Call()
	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return "", false
	}
	defer procGlobalUnlock.Call(h)

	var n int
	for {
		if *(*uint16)(unsafe.Pointer(p + uintptr(n*2))) == 0 {
			break
		}
		n++
		if n > 4<<20 {
			return "", false
		}
	}
	if n == 0 {
		return "", true
	}
	return windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(p)), n)), true
}

// WriteText 把文本写入剪贴板。成功返回 nil。
func WriteText(s string) error {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return err
	}
	if !open() {
		return fmt.Errorf("打开剪贴板失败（可能被其他程序占用）")
	}
	defer procCloseClipboard.Call()
	if r, _, e := procEmptyClipboard.Call(); r == 0 {
		return fmt.Errorf("清空剪贴板失败: %v", e)
	}
	size := uintptr(len(u) * 2)
	h, _, e := procGlobalAlloc.Call(gmemMoveable, size)
	if h == 0 {
		return fmt.Errorf("GlobalAlloc 失败: %v", e)
	}
	p, _, e := procGlobalLock.Call(h)
	if p == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return fmt.Errorf("GlobalLock 失败: %v", e)
	}
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(p)), len(u)), u)
	_, _, _ = procGlobalUnlock.Call(h)
	if r, _, e := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return fmt.Errorf("SetClipboardData 失败: %v", e)
	}
	// 成功后内存归系统所有，不能再 GlobalFree
	return nil
}

func open() bool {
	for i := 0; i < 10; i++ {
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
