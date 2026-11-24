// FarDesk 主控端 viewer：Walk 图形界面（M4）。
//
// 启动后监听主控端口等待受控端反向回连；设备列表、分组与设置保存在
// %APPDATA%\FarDesk，管理员密码经 DPAPI 加密。
package main

import (
	"log"
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/lxn/walk"
	"golang.org/x/sys/windows"

	"fardesk/internal/ui"
)

// initLog 把主控端日志写到 %APPDATA%\FarDesk\viewer.log。
// GUI 子系统没有控制台，不接文件的话 log.Printf 与 panic 全部丢失，
// 出现「连上就断」这类问题时没有任何线索。
func initLog() {
	dir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	dir = filepath.Join(dir, "FarDesk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	path := filepath.Join(dir, "viewer.log")
	flag := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	// 超过 4MB 直接重写，避免长期使用后无限增长。
	if st, serr := os.Stat(path); serr == nil && st.Size() > 4<<20 {
		flag |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		return
	}
	log.SetOutput(f)
	log.SetFlags(log.LstdFlags)
	os.Stderr = f
	// 运行时 panic 直接写系统标准错误句柄，不经过 os.Stderr；
	// GUI 子系统下该句柄通常无效，一并重定向后才能留下崩溃栈。
	if err := windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(f.Fd())); err != nil {
		log.Printf("重定向标准错误失败: %v", err)
	}
}

func main() {
	initLog()
	log.Printf("FarDesk %s 启动", ui.Version)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("viewer panic: %v\n%s", r, debug.Stack())
		}
	}()
	if err := ui.Run(); err != nil {
		log.Printf("界面退出: %v", err)
		walk.MsgBox(nil, "FarDesk", err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
	}
	log.Printf("FarDesk 退出")
}
