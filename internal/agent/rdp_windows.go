package agent

// 远程桌面（RDP）配置修正：主控端在建立自研会话后下发一次，
// 受控端把不正确的项一次性改为可被远程桌面的状态，方便下次直接 mstsc 连接。
//
// 修正项：开启远程桌面（fDenyTSConnections=0）、启用 NLA（UserAuthentication=1）、
// 防火墙放行远程桌面/3389、把当前用户加入 Remote Desktop Users，
// 必要时重启终端服务让 3389 立即开始监听。
// Windows 家庭版没有远程桌面服务端，直接返回 Home 标记由主控端提示改用自研方式。

import (
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"fardesk/internal/proto"
)

// applyRDPPrep 按主控端勾选的修复项修正本机远程桌面配置并返回结果。
func applyRDPPrep(fix uint8) proto.RDPPrepResult {
	var res proto.RDPPrepResult
	if fix == 0 {
		fix = proto.RDPFixAll
	}
	res.Edition = windowsEditionID()
	res.Home = isHomeEdition(res.Edition)
	if res.Home {
		res.Errors = append(res.Errors, "Windows 家庭版不支持作为远程桌面被控端")
		log.Printf("远程桌面配置修正跳过：家庭版（%s）", res.Edition)
		return res
	}

	type step struct {
		bit   uint8
		label string
		name  string
		args  []string
	}
	steps := []step{
		{proto.RDPFixRemoteDesktop, "开启远程桌面（fDenyTSConnections=0）", "reg", []string{
			"add", `HKLM\SYSTEM\CurrentControlSet\Control\Terminal Server`,
			"/v", "fDenyTSConnections", "/t", "REG_DWORD", "/d", "0", "/f",
		}},
		{proto.RDPFixNLA, "启用网络级身份验证（UserAuthentication=1）", "reg", []string{
			"add", `HKLM\SYSTEM\CurrentControlSet\Control\Terminal Server\WinStations\RDP-Tcp`,
			"/v", "UserAuthentication", "/t", "REG_DWORD", "/d", "1", "/f",
		}},
	}
	for _, s := range steps {
		if fix&s.bit == 0 {
			res.Skipped = append(res.Skipped, s.label)
			continue
		}
		if out, err := runHidden(s.name, s.args...); err != nil {
			res.Errors = append(res.Errors, s.label+"："+firstLine(out, err))
		} else {
			res.Applied = append(res.Applied, s.label)
		}
	}

	// 防火墙：优先启用系统内置「远程桌面」规则组（系统语言不同，逐个尝试）。
	if fix&proto.RDPFixFirewall == 0 {
		res.Skipped = append(res.Skipped, "防火墙放行远程桌面（3389）")
	} else {
		fwOK := false
		for _, group := range []string{"远程桌面", "Remote Desktop"} {
			if _, err := runHidden("netsh", "advfirewall", "firewall", "set", "rule",
				"group="+group, "new", "enable=Yes"); err == nil {
				fwOK = true
				break
			}
		}
		// 组策略隐藏内置规则组时上面的命令会失败，这里再补一条端口规则兜底。
		if _, err := runHidden("netsh", "advfirewall", "firewall", "add", "rule",
			"name=FarDesk-RDP-3389", "dir=in", "action=allow", "protocol=TCP",
			"localport=3389", "profile=any"); err == nil {
			fwOK = true
		}
		if fwOK {
			res.Applied = append(res.Applied, "防火墙放行远程桌面（3389）")
		} else {
			res.Errors = append(res.Errors, "防火墙放行远程桌面：未找到规则组且端口规则添加失败")
		}
	}

	// 把当前交互用户加入 Remote Desktop Users，避免非管理员账号无法登录。
	if fix&proto.RDPFixUsers == 0 {
		res.Skipped = append(res.Skipped, "当前用户加入 Remote Desktop Users")
	} else if user := strings.TrimSpace(os.Getenv("USERNAME")); user != "" {
		added := false
		for _, group := range []string{"Remote Desktop Users", "远程桌面用户"} {
			out, err := runHidden("net", "localgroup", group, user, "/add")
			if err == nil {
				res.Applied = append(res.Applied, "已将 "+user+" 加入 "+group)
				added = true
				break
			}
			// 1379 / “已经是成员”属于目标状态已满足。
			if strings.Contains(out, "1379") || strings.Contains(out, "已经是") ||
				strings.Contains(strings.ToLower(out), "already") {
				res.Applied = append(res.Applied, user+" 已在 "+group)
				added = true
				break
			}
		}
		if !added {
			res.Errors = append(res.Errors, "加入 Remote Desktop Users 失败")
		}
	}

	// 终端服务未运行时远程桌面不会监听；未勾选时不启动/重启服务。
	if fix&proto.RDPFixService == 0 {
		res.Skipped = append(res.Skipped, "启动/重启终端服务")
	} else {
		if out, err := runHidden("sc", "start", "TermService"); err != nil &&
			!strings.Contains(out, "1056") && !strings.Contains(out, "已经") &&
			!strings.Contains(strings.ToLower(out), "already") {
			res.Errors = append(res.Errors, "启动终端服务："+firstLine(out, err))
		} else {
			res.Applied = append(res.Applied, "终端服务运行中")
		}
	}

	// 注册表改动对已启动的服务不生效：端口未监听且勾选了服务项时重启一次终端服务。
	res.PortOpen = tcpPortOpen(3389)
	if !res.PortOpen && fix&proto.RDPFixService != 0 {
		runHidden("net", "stop", "TermService", "/y")
		time.Sleep(1200 * time.Millisecond)
		runHidden("net", "start", "TermService")
		for i := 0; i < 10 && !res.PortOpen; i++ {
			time.Sleep(300 * time.Millisecond)
			res.PortOpen = tcpPortOpen(3389)
		}
	}
	res.OK = res.PortOpen
	if !res.PortOpen {
		if fix&proto.RDPFixService == 0 {
			res.Errors = append(res.Errors, "3389 端口未监听（未勾选“启动/重启终端服务”）")
		} else {
			res.Errors = append(res.Errors, "3389 端口未监听（可能需要重启目标机）")
		}
	}

	log.Printf("远程桌面配置修正：版本=%s 勾选=%02x 成功=%d 失败=%d 跳过=%d 端口=%v",
		res.Edition, fix, len(res.Applied), len(res.Errors), len(res.Skipped), res.PortOpen)
	return res
}

// tcpPortOpen 检测本机端口是否已有服务监听。
func tcpPortOpen(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 600*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// windowsEditionID 读取 Windows 版本标识（如 Core=家庭版、Professional=专业版）。
func windowsEditionID() string {
	out, err := runHidden("reg", "query",
		`HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "/v", "EditionID")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 3 && strings.EqualFold(fields[0], "EditionID") {
			return fields[len(fields)-1]
		}
	}
	return ""
}

// isHomeEdition 判断版本标识是否属于 Windows 家庭版。
func isHomeEdition(edition string) bool {
	e := strings.ToLower(strings.TrimSpace(edition))
	switch e {
	case "core", "corecountryspecific", "coren", "coresinglelanguage":
		return true
	}
	return strings.Contains(e, "home")
}
