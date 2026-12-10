//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// 影响自动部署的目标机系统策略（HKLM 下的相对路径）。
const (
	keyPoliciesSystem = `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`
	keyLsa            = `SYSTEM\CurrentControlSet\Control\Lsa`
	fixSvcName        = "FarDeskPolicyFix"
)

// Prepare 自动修复目标机的部署前置条件，返回本次实际做了哪些修改。
//
// 只依赖 SCM（sc \\ip）通道，因此即使 C$ 因远程 UAC 令牌过滤被拒也能生效：
//   - 临时启用 RemoteRegistry，通过远程注册表读写策略；
//   - 远程注册表不可用时退回「临时服务执行 reg add」（SYSTEM 身份写本机 HKLM）。
//
// 修复项：
//   - LocalAccountTokenFilterPolicy=1：允许本地管理员账号通过网络访问管理共享；
//   - LimitBlankPasswordUse=0：允许空密码账号做网络登录（仅密码为空时处理）。
func Prepare(ip, user, password string) (notes []string, err error) {
	// 远程注册表与 SCM 都走 SMB 命名管道，会复用针对该服务器已建立的会话凭据。
	// 主控端进程通常不是目标机上的账号，若不先用目标管理员凭据建立 IPC$ 会话，
	// reg/sc 会用本机登录用户令牌，必然「拒绝访问」。
	if connectShare(`\\`+ip+`\IPC$`, ip, user, password) == nil {
		defer disconnectShare(ip, "IPC$")
	}

	restore := enableRemoteRegistry(ip)
	if restore != nil {
		defer restore()
	}

	var errs []string

	type item struct {
		key   string
		name  string
		value uint32
		desc  string
	}
	items := []item{
		{keyPoliciesSystem, "LocalAccountTokenFilterPolicy", 1, "已自动开启远程管理共享（LocalAccountTokenFilterPolicy=1）"},
	}
	if password == "" {
		items = append(items, item{keyLsa, "LimitBlankPasswordUse", 0, "已自动允许空密码网络登录（LimitBlankPasswordUse=0）"})
	}

	for _, it := range items {
		if cur, ok := regQuery(ip, it.key, it.name); ok && cur == it.value {
			continue
		}
		if e := regAdd(ip, it.key, it.name, it.value); e != nil {
			// 远程注册表不可用（未启动/被禁用）：改用 SYSTEM 临时服务在目标机本地执行
			e2 := regAddViaService(ip, it.key, it.name, it.value)
			if e2 != nil {
				errs = append(errs, fmt.Sprintf("%s 失败（远程注册表: %v；临时服务: %v）", it.desc, e, e2))
				continue
			}
		}
		notes = append(notes, it.desc)
	}
	if len(errs) > 0 {
		err = errors.New(strings.Join(errs, "；"))
	}
	return notes, err
}

// enableRemoteRegistry 临时把 RemoteRegistry 置为手动并启动，返回恢复函数。
func enableRemoteRegistry(ip string) func() {
	orig := serviceStartType(ip, "RemoteRegistry")
	if _, err := sc(ip, "config", "RemoteRegistry", "start=", "demand"); err != nil {
		return nil
	}
	// 已运行时 sc start 会报错，忽略即可。
	_, _ = sc(ip, "start", "RemoteRegistry")
	for i := 0; i < 12; i++ {
		if _, ok := regQuery(ip, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "ProductName"); ok {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	return func() {
		// 原本是禁用（4）就恢复禁用，避免留下多余的服务变更。
		if orig == "4" {
			_, _ = sc(ip, "config", "RemoteRegistry", "start=", "disabled")
		}
	}
}

// serviceStartType 读取远程服务启动类型（2=自动 3=手动 4=禁用），失败返回空串。
func serviceStartType(ip, name string) string {
	out, err := sc(ip, "qc", name)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "START_TYPE") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			return fields[2]
		}
	}
	return ""
}

// regQuery 读取远程 DWORD 值。
//
// 远程路径必须写成 \\<ip>\HKLM\<子键>：省略 HKLM 会被 reg.exe 判为「无效项名」。
func regQuery(ip, key, name string) (uint32, bool) {
	out, err := runTimed(15*time.Second, "reg.exe", "query", `\\`+ip+`\HKLM\`+key, "/v", name)
	if err != nil {
		return 0, false
	}
	text := decodeOEM(out)
	idx := strings.Index(text, "REG_DWORD")
	if idx < 0 {
		return 0, false
	}
	raw := strings.Fields(text[idx:])
	if len(raw) < 2 {
		return 0, false
	}
	v := strings.TrimPrefix(raw[1], "0x")
	n, perr := strconv.ParseUint(v, 16, 32)
	if perr != nil {
		return 0, false
	}
	return uint32(n), true
}

// regAdd 通过远程注册表写入 DWORD。
func regAdd(ip, key, name string, value uint32) error {
	out, err := runTimed(15*time.Second, "reg.exe", "add", `\\`+ip+`\HKLM\`+key,
		"/v", name, "/t", "REG_DWORD", "/d", strconv.FormatUint(uint64(value), 10), "/f")
	if err != nil {
		return fmt.Errorf("%v（%s）", err, strings.TrimSpace(decodeOEM(out)))
	}
	return nil
}

// runTimed 运行命令并限制最长执行时间，避免目标机无响应时把界面拖死。
func runTimed(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("命令超时（%s）", name)
	}
	return out, err
}

// regAddViaService 用临时服务以 SYSTEM 身份在目标机本地执行 reg add。
// cmd.exe 不会向 SCM 报告运行状态，sc start 必然超时，这里按「尽力而为」处理，
// 真正的判断交给调用方随后的 C$ 连接是否成功。
func regAddViaService(ip, key, name string, value uint32) error {
	_, _ = sc(ip, "delete", fixSvcName)
	// 键路径不含空格，故意不加引号：binPath 里的引号会被 sc.exe 原样保留，
	// 再经 cmd 解析容易变形导致 reg 报「无效项名」。
	binPath := `cmd.exe /c reg add HKLM\` + key + ` /v ` + name +
		` /t REG_DWORD /d ` + strconv.FormatUint(uint64(value), 10) + ` /f`
	if out, err := sc(ip, "create", fixSvcName, "binPath=", binPath, "start=", "demand"); err != nil {
		return fmt.Errorf("%v（%s）", err, strings.TrimSpace(out))
	}
	_, _ = sc(ip, "start", fixSvcName)
	time.Sleep(2500 * time.Millisecond)
	_, _ = sc(ip, "delete", fixSvcName)
	return nil
}
