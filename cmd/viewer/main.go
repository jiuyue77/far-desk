// FarDesk 单一入口：无受控参数时打开主控端 Walk 界面，带部署参数或
// 下载版尾部内嵌配置时作为受控端运行（实现见 internal/agent）。
//
// 主控端启动后监听端口等待受控端反向回连；设备列表、分组与设置保存在
// %APPDATA%\FarDesk，管理员密码经 DPAPI 加密。
package main

import (
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/lxn/walk"
	"golang.org/x/sys/windows"

	"fardesk/internal/agent"
	"fardesk/internal/build"
	"fardesk/internal/deploy"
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
	// 提权子进程：为监听端口添加防火墙放行规则后立即退出（由界面通过 UAC 拉起）。
	// 参数格式：-firewall=tcp=48731,48732,… -firewall=udp=48731,48733,48734；
	// 裸端口列表按 TCP 处理，兼容旧调用。
	var tcpPorts, udpPorts []int
	firewall := false
	for _, arg := range os.Args[1:] {
		if !strings.HasPrefix(arg, "-firewall=") {
			continue
		}
		firewall = true
		spec := strings.TrimPrefix(arg, "-firewall=")
		protocol := "tcp"
		if i := strings.IndexByte(spec, '='); i >= 0 {
			protocol = strings.ToLower(strings.TrimSpace(spec[:i]))
			spec = spec[i+1:]
		}
		for _, item := range strings.Split(spec, ",") {
			port, err := strconv.Atoi(strings.TrimSpace(item))
			if err != nil {
				continue
			}
			if protocol == "udp" {
				udpPorts = append(udpPorts, port)
			} else {
				tcpPorts = append(tcpPorts, port)
			}
		}
	}
	if firewall {
		if err := deploy.AllowFirewall(tcpPorts, udpPorts); err != nil {
			os.Exit(1)
		}
		return
	}
	// 同一个 exe 不区分角色：只有被主界面拉起的会话进程带受控参数，
	// 其余情况（含双击下载到的程序）一律打开主界面。
	if agent.IsAgentMode(os.Args[1:]) {
		agent.Run()
		return
	}
	initLog()
	log.Printf("FarDesk %s+%s 启动", ui.Version, build.Stamp)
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
