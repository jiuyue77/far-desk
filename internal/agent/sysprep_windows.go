package agent

import (
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"fardesk/internal/proto"
)

// sysPrepMu 串行化策略修复：启动时自动执行与主控端请求可能同时发生。
var sysPrepMu sync.Mutex

// runHidden 执行命令并返回合并输出，不弹出控制台窗口。
func runHidden(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// applySysPrep 在受控端本机完成一次远程登录准备：
//   - 允许空密码账户进行网络登录（LimitBlankPasswordUse=0）
//   - 关闭远程 UAC 令牌过滤（LocalAccountTokenFilterPolicy=1）
//   - 恢复管理共享（AutoShareWks/AutoShareServer=1）并确保 Server 服务运行
//   - 防火墙放行「文件和打印机共享」
//
// 这些改动让主控端下次可以直接推送并连接，无需再手动运行 agent。
// agent 清单已声明 requireAdministrator，正常以管理员权限执行。
func applySysPrep() proto.SysPrepResult {
	sysPrepMu.Lock()
	defer sysPrepMu.Unlock()

	res := proto.SysPrepResult{
		Computer: os.Getenv("COMPUTERNAME"),
		User:     os.Getenv("USERNAME"),
	}

	res.Admin = isLocalAdmin(res.User)

	steps := []struct {
		label string
		name  string
		args  []string
	}{
		{"解锁空密码网络登录", "reg", []string{
			"add", `HKLM\SYSTEM\CurrentControlSet\Control\Lsa`,
			"/v", "LimitBlankPasswordUse", "/t", "REG_DWORD", "/d", "0", "/f",
		}},
		{"关闭远程 UAC 令牌过滤", "reg", []string{
			"add", `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`,
			"/v", "LocalAccountTokenFilterPolicy", "/t", "REG_DWORD", "/d", "1", "/f",
		}},
		{"恢复工作站管理共享", "reg", []string{
			"add", `HKLM\SYSTEM\CurrentControlSet\Services\LanmanServer\Parameters`,
			"/v", "AutoShareWks", "/t", "REG_DWORD", "/d", "1", "/f",
		}},
		{"恢复服务器管理共享", "reg", []string{
			"add", `HKLM\SYSTEM\CurrentControlSet\Services\LanmanServer\Parameters`,
			"/v", "AutoShareServer", "/t", "REG_DWORD", "/d", "1", "/f",
		}},
	}
	for _, s := range steps {
		if out, err := runHidden(s.name, s.args...); err != nil {
			res.Errors = append(res.Errors, s.label+"："+firstLine(out, err))
		} else {
			res.Applied = append(res.Applied, s.label)
		}
	}

	// Server 服务未运行时管理共享不可用；已在运行（1056/“已经启动”）视为成功。
	out, err := runHidden("sc", "start", "LanmanServer")
	switch {
	case err == nil,
		strings.Contains(out, "1056"),
		strings.Contains(out, "START_PENDING"),
		strings.Contains(out, "已经启动"),
		strings.Contains(strings.ToLower(out), "already"):
		res.Applied = append(res.Applied, "Server 服务运行中")
	default:
		res.Errors = append(res.Errors, "启动 Server 服务："+firstLine(out, err))
	}

	// 防火墙放行文件共享：系统语言不同，组名逐个尝试，有一个成功即可。
	fwOK := false
	for _, group := range []string{"文件和打印机共享", "File and Printer Sharing"} {
		if _, err := runHidden("netsh", "advfirewall", "firewall", "set", "rule",
			"group="+group, "new", "enable=Yes"); err == nil {
			fwOK = true
			break
		}
	}
	if fwOK {
		res.Applied = append(res.Applied, "防火墙放行文件共享")
	} else {
		res.Errors = append(res.Errors, "防火墙放行文件共享：未找到文件共享规则组")
	}

	// 策略生效后实测空密码网络登录，确认主控端可直接推送。
	res.EmptyPassword = blankPasswordLogon(res.User, res.Computer)

	log.Printf("目标机设置完成：%s\\%s 管理员=%v 空密码=%v 成功=%d 失败=%d",
		res.Computer, res.User, res.Admin, res.EmptyPassword, len(res.Applied), len(res.Errors))
	for _, e := range res.Errors {
		log.Printf("目标机设置失败：%s", e)
	}
	return res
}

// isLocalAdmin 判断账号是否属于本机管理员组。
func isLocalAdmin(user string) bool {
	if user == "" {
		return false
	}
	out, err := runHidden("net", "localgroup", "administrators")
	if err != nil {
		return false
	}
	lower := strings.ToLower(user)
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if name == "" {
			continue
		}
		if strings.EqualFold(name, user) || strings.HasSuffix(strings.ToLower(name), `\`+lower) {
			return true
		}
	}
	return false
}

const (
	logon32LogonNetwork    = 3
	logon32ProviderDefault = 0
)

var (
	modAdvapi32    = syscall.NewLazyDLL("advapi32.dll")
	procLogonUserW = modAdvapi32.NewProc("LogonUserW")
)

// blankPasswordLogon 用空密码尝试一次网络登录，成功说明该账号可用于
// 主控端的自动推送。
func blankPasswordLogon(user, computer string) bool {
	if user == "" {
		return false
	}
	u, err := syscall.UTF16PtrFromString(user)
	if err != nil {
		return false
	}
	d, err := syscall.UTF16PtrFromString(computer)
	if err != nil {
		return false
	}
	p, err := syscall.UTF16PtrFromString("")
	if err != nil {
		return false
	}
	var token syscall.Handle
	r, _, _ := procLogonUserW.Call(
		uintptr(unsafe.Pointer(u)),
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(p)),
		logon32LogonNetwork,
		logon32ProviderDefault,
		uintptr(unsafe.Pointer(&token)),
	)
	if r == 0 {
		return false
	}
	_ = syscall.CloseHandle(token)
	return true
}

// firstLine 取命令输出首行（失败时附带错误信息），避免错误文本过长。
func firstLine(out string, err error) string {
	text := strings.TrimSpace(out)
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = text[:i]
	}
	if text == "" && err != nil {
		text = err.Error()
	}
	if len(text) > 200 {
		text = text[:200]
	}
	return text
}
