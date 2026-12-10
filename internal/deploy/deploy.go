//go:build windows

// Package deploy 自动推送受控端 agent：SMB 拷贝 + 临时服务启动 + 退出清理。
//
// 流程：
//  1. WNetAddConnection2 以管理员凭据连接 \\<ip>\C$；
//  2. 按目标架构拷贝 agent exe 与连接密码文件到 C:\ProgramData\FarDesk；
//  3. 以 agent 自身作为临时服务映像启动（SYSTEM / Session 0），
//     agent 再把自己提升到登录用户的交互式会话；
//  4. 删除服务定义、断开 SMB 连接；会话结束后由 Cleanup 删除远端文件。
package deploy

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	remoteRoot = `C:\ProgramData\FarDesk`
	taskName   = "FarDeskAgent"
	svcName    = "FarDeskAgentSvc"
	agentAMD64 = "fardesk-agent-amd64.exe"
	agent386   = "fardesk-agent-386.exe"

	resourcetypeDisk = 0x00000001
)

var (
	mpr                 = windows.NewLazySystemDLL("mpr.dll")
	procWNetAddConn2    = mpr.NewProc("WNetAddConnection2W")
	procWNetCancelConn2 = mpr.NewProc("WNetCancelConnection2W")
)

// Target 目标电脑
type Target struct {
	IP       string
	User     string
	Password string
}

// Options 推送参数
type Options struct {
	LocalIP  string // 主控端在目标网络中的 IP（agent 回连地址）
	Port     int    // 主控端监听端口
	Password string // 会话密码（agent 侧从环境变量读取）
	FPS      int
	Quality  int
	Mode     string // 传输协议：tcp / udp / quic / auto
	AgentDir string // 本地 agent 所在目录
	// Approval 连接审批策略：ask / always / deny，空表示 ask
	Approval string
}

// Result 推送结果
type Result struct {
	RemoteDir  string
	ViewerAddr string
	Agents     []string
	// Notes 本次为打通链路在目标机自动修复的项目（用户无需手工处理）
	Notes []string
}

type netResource struct {
	Scope       uint32
	Type        uint32
	DisplayType uint32
	Usage       uint32
	LocalName   *uint16
	RemoteName  *uint16
	Comment     *uint16
	Provider    *uint16
}

// Push 推送 agent 到目标电脑并启动。
func Push(t Target, opt Options) (Result, error) {
	ip := strings.TrimSpace(t.IP)
	if ip == "" {
		return Result{}, fmt.Errorf("目标 IP 为空")
	}
	if opt.Port <= 0 {
		opt.Port = 48731
	}
	if opt.FPS != 30 && opt.FPS != 60 {
		opt.FPS = 30
	}
	if opt.Quality < 50 || opt.Quality > 95 {
		opt.Quality = 90
	}
	if opt.LocalIP == "" {
		opt.LocalIP = LocalIPFor(ip)
	}
	if opt.LocalIP == "" {
		return Result{}, fmt.Errorf("无法确定本机在目标网络中的 IP")
	}

	agents, err := FindAgents(opt.AgentDir)
	if err != nil {
		return Result{}, err
	}

	res := Result{Agents: agents}

	// 清理历史版本遗留的固定名称服务/任务，避免旧定义挡住本次启动。
	_, _ = sc(ip, "stop", svcName)
	_, _ = sc(ip, "delete", svcName)
	deleteTask(ip, t.User, t.Password, taskName)

	if err := connectSMB(ip, t.User, t.Password); err != nil {
		// 只有「认证已通过但无权限」才值得自动修策略：修策略本身也要走 SMB/SCM。
		// 密码错误或空密码被策略禁止时，远程连修复命令都发不出去，直接给出可照做的提示。
		ae, ok := err.(*AuthError)
		if !ok || (ae.Code != 5 && ae.Code != 86) {
			return Result{}, err
		}
		notes, perr := Prepare(ip, t.User, t.Password)
		res.Notes = notes
		if perr != nil && len(notes) == 0 {
			return Result{}, &FixError{Cause: err, Detail: perr}
		}
		// 策略改动对已建立的会话不生效，必须断开重连一次。
		disconnectSMB(ip)
		if err2 := connectSMB(ip, t.User, t.Password); err2 != nil {
			return Result{}, err2
		}
	}
	defer disconnectSMB(ip)

	remoteDir := `\\` + ip + `\C$\ProgramData\FarDesk`
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("创建远端目录失败（请确认目标已开启 C$ 共享）: %w", err)
	}

	copied := make([]string, 0, 1)
	arch := targetArch(ip)
	src, ok := agentFor(agents, arch)
	if !ok {
		return Result{}, fmt.Errorf("本地缺少 %s 架构的 agent 程序", arch)
	}
	// 清理历史推送残留（仍在运行的文件被系统锁定，删除失败直接忽略）。
	// 同时覆盖拷贝中断留下的 .tmp，避免长期堆积。
	if stale, gerr := filepath.Glob(filepath.Join(remoteDir, "fardesk-agent-*")); gerr == nil {
		for _, p := range stale {
			_ = os.Remove(p)
		}
	}
	// 每次推送用独立文件名：目标机上可能还有上一次的 agent 在运行，
	// 同名文件会被系统锁定导致覆盖失败。
	name := fmt.Sprintf("fardesk-agent-%s-%s.exe", arch, randSuffix())
	if err := copyFile(src, filepath.Join(remoteDir, name)); err != nil {
		return Result{}, fmt.Errorf("拷贝 %s 失败: %w", name, err)
	}
	copied = append(copied, name)

	viewerAddr := net.JoinHostPort(opt.LocalIP, fmt.Sprintf("%d", opt.Port))
	keyPath := remoteRoot + `\` + keyName
	if err := os.WriteFile(filepath.Join(remoteDir, keyName), []byte(opt.Password), 0o644); err != nil {
		return Result{}, fmt.Errorf("写入连接密码文件失败: %w", err)
	}
	exePath := remoteRoot + `\` + name
	mode := opt.Mode
	if mode != "udp" && mode != "quic" && mode != "auto" {
		mode = "tcp"
	}
	args := fmt.Sprintf("-c %s -fps %d -quality %d -mode %s -key %s", viewerAddr, opt.FPS, opt.Quality, mode, keyPath)
	if opt.Approval != "" {
		args += " -approve " + opt.Approval
	}

	// 优先用临时服务启动：服务以 SYSTEM 进入交互式会话，锁屏状态下也能采集并解锁。
	if err := runService(ip, exePath, args); err != nil {
		if terr := runTask(ip, t.User, t.Password, exePath, args); terr != nil {
			return Result{}, fmt.Errorf("%v；改用计划任务启动也失败: %v", err, terr)
		}
	}

	// agent 读取后会立即删除密码文件，这里只做兜底清理。
	// 目标机繁忙或 SCM 排队时服务启动可能超过 20 秒，过早删除会让 agent 报「缺少连接密码」，
	// 因此留足 120 秒。
	go func() {
		time.Sleep(120 * time.Second)
		_ = os.Remove(filepath.Join(remoteDir, keyName))
	}()

	res.RemoteDir = remoteDir
	res.ViewerAddr = viewerAddr
	res.Agents = copied
	return res, nil
}

const (
	keyName = "agent.key"
)

// randSuffix 生成本次推送用的随机后缀。
func randSuffix() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// targetArch 判断目标机是 64 位还是 32 位（SysWOW64 只存在于 64 位系统）。
func targetArch(ip string) string {
	if _, err := os.Stat(`\\` + ip + `\C$\Windows\SysWOW64`); err == nil {
		return "amd64"
	}
	return "386"
}

// agentFor 从本地 agent 列表中挑出指定架构的可执行文件。
func agentFor(agents []string, arch string) (string, bool) {
	want := "fardesk-agent-" + arch + ".exe"
	for _, a := range agents {
		if strings.EqualFold(filepath.Base(a), want) {
			return a, true
		}
	}
	return "", false
}

// Cleanup 删除目标电脑上的 agent 文件（需管理员凭据）。
func Cleanup(t Target, files []string) {
	ip := strings.TrimSpace(t.IP)
	if ip == "" {
		return
	}
	if err := connectSMB(ip, t.User, t.Password); err != nil {
		return
	}
	defer disconnectSMB(ip)

	_, _ = sc(ip, "stop", svcName)
	_, _ = sc(ip, "delete", svcName)

	for _, name := range files {
		path := `\\` + ip + `\C$\ProgramData\FarDesk\` + name
		for i := 0; i < 6; i++ {
			if err := os.Remove(path); err == nil || os.IsNotExist(err) {
				break
			}
			time.Sleep(time.Second)
		}
	}
	_ = os.Remove(`\\` + ip + `\C$\ProgramData\FarDesk\` + keyName)
}

// FindAgents 在目录中查找可用的 agent exe（amd64 / 386）。
func FindAgents(dir string) ([]string, error) {
	if dir == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		dir = filepath.Dir(exe)
	}
	var found []string
	seen := map[string]bool{}
	for _, d := range []string{dir, filepath.Join(dir, "dist")} {
		for _, name := range []string{agentAMD64, agent386} {
			if seen[name] {
				continue
			}
			p := filepath.Join(d, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				found = append(found, p)
				seen[name] = true
			}
		}
	}
	if len(found) == 0 {
		// 单文件分发：build.bat 已把 agent 编进 viewer，释放到本地缓存后使用。
		found = BuiltinAgents()
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("未找到 %s / %s", agentAMD64, agent386)
	}
	// amd64 优先
	if len(found) == 2 && strings.Contains(found[0], agent386) {
		found[0], found[1] = found[1], found[0]
	}
	return found, nil
}

// LocalIPFor 通过 UDP 路由查询本机到目标的可达 IP（不实际发包）。
func LocalIPFor(target string) string {
	c, err := net.Dial("udp", net.JoinHostPort(target, "48731"))
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// AuthError SMB 认证或共享访问失败，错误信息带上可直接照做的处理建议。
type AuthError struct {
	IP       string
	EmptyPwd bool
	Code     uint32
}

func (e *AuthError) Error() string {
	base := fmt.Sprintf("SMB 连接失败（%s）: %s", e.IP, strings.TrimSuffix(errnoText(e.Code), "."))
	switch e.Code {
	case 1327: // 账户限制：空密码禁止网络登录 / 账户禁用 / 登录时段限制
		if e.EmptyPwd {
			return base + "。目标机禁止空密码账户进行网络登录（Windows 安全策略），" +
				"该限制在目标机服务端，主控端无法远程绕过；" +
				"按下方地址在目标机运行一次 agent 后会自动解锁。"
		}
		return base + "。目标机账户被限制登录（密码过期 / 账户禁用 / 登录时段限制），请检查该账号或改用其他管理员账号。"
	case 1326: // 账号或密码错误
		return base + "。目标机账号或密码不正确：请在设备属性里改成目标机真实的管理员账号；" +
			"若该账号为空密码，运行一次 agent 后会自动解锁空密码网络登录。"
	case 86: // 密码错误
		return base + "。请确认账号密码；本地账户建议写成 计算机名\\用户名。"
	case 5: // 认证通过但无权限：多为远程 UAC 过滤或账号不在管理员组
		return base + "。账号已通过认证但无管理共享权限：运行一次 agent 会自动关闭远程 UAC 过滤并恢复管理共享；若仍失败，请确认该账号属于管理员组。"
	case 1219: // 已有不同凭据的连接
		return base + "。本机已用其他凭据连接该目标，请稍后重试或重启主控端。"
	case 53, 67, 1231: // 网络路径不可达 / C$ 关闭
		return base + "。请确认目标在线、已开启「文件和打印机共享」与 C$ 管理共享。"
	default:
		return base
	}
}

// FixError SMB 访问被拒、自动修复目标机策略也被拒绝：只能由用户在目标机本地做一次性处理。
type FixError struct {
	Cause  error
	Detail error
}

func (e *FixError) Error() string {
	return "目标机拒绝了管理共享访问（" + strings.TrimSuffix(errnoText(fixErrCode(e.Cause)), ".") + "），" +
		"自动修复策略也被拒绝：\n" + e.Detail.Error() +
		"\n这通常说明目标机开启了「远程 UAC 令牌过滤」，或该账号不在管理员组，远程无法自行解除。\n" +
		"请在该目标机上以管理员身份执行一次：\n" +
		`reg add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System" /v LocalAccountTokenFilterPolicy /t REG_DWORD /d 1 /f` +
		"\n然后重启目标机再连接。"
}

func (e *FixError) Unwrap() error { return e.Cause }

func fixErrCode(err error) uint32 {
	if ae, ok := err.(*AuthError); ok {
		return ae.Code
	}
	return 0
}

func connectSMB(ip, user, password string) error {
	ret := addConn(`\\`+ip+`\C$`, user, password)
	if ret == 1219 {
		// 本机已存在指向该目标的另一套凭据，断开后重试一次
		disconnectSMB(ip)
		ret = addConn(`\\`+ip+`\C$`, user, password)
	}
	// 85 = ERROR_ALREADY_ASSIGNED，视为已连接
	if ret != 0 && ret != 85 {
		return &AuthError{IP: ip, EmptyPwd: password == "", Code: uint32(ret)}
	}
	return nil
}

// connectShare 建立到目标机某个共享的 SMB 会话（1219 冲突时断开重试一次）。
func connectShare(remote, ip, user, password string) error {
	ret := addConn(remote, user, password)
	if ret == 1219 {
		disconnectSMB(ip)
		ret = addConn(remote, user, password)
	}
	if ret != 0 && ret != 85 {
		return &AuthError{IP: ip, EmptyPwd: password == "", Code: uint32(ret)}
	}
	return nil
}

func addConn(remote, user, password string) uint32 {
	remotePtr, err := windows.UTF16PtrFromString(remote)
	if err != nil {
		return 123 // ERROR_INVALID_NAME
	}
	var userPtr *uint16
	if user != "" {
		userPtr, _ = windows.UTF16PtrFromString(user)
	}
	// 密码即使是空串也必须传 L""：传 NULL 会让系统改用当前登录用户的默认凭据，
	// 从而把「空密码」误判成密码错误。
	passPtr, _ := windows.UTF16PtrFromString(password)
	nr := netResource{Type: resourcetypeDisk, RemoteName: remotePtr}
	ret, _, _ := procWNetAddConn2.Call(
		uintptr(unsafe.Pointer(&nr)),
		uintptr(unsafe.Pointer(passPtr)),
		uintptr(unsafe.Pointer(userPtr)),
		0,
	)
	return uint32(ret)
}

func disconnectSMB(ip string) {
	// IPC$ 与 C$ 各自独立占用「服务器 + 用户」槽位，1219 冲突可能来自任一共享，
	// 因此两者都要断开（SCM / 远程服务管理走 IPC$）。
	disconnectShare(ip, `C$`)
	disconnectShare(ip, `IPC$`)
}

func disconnectShare(ip, share string) {
	remote, err := windows.UTF16PtrFromString(`\\` + ip + `\` + share)
	if err != nil {
		return
	}
	_, _, _ = procWNetCancelConn2.Call(uintptr(unsafe.Pointer(remote)), 0, 0)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Remove(dst)
	return os.Rename(tmp, dst)
}

func errnoText(code uint32) string {
	return windows.Errno(code).Error()
}

// runTask 通过 schtasks 在目标机创建交互式任务并立即运行，成功后删除任务定义。
func runTask(ip, user, password, exePath, args string) error {
	name := taskName + "-" + randSuffix()
	taskUser := user
	if taskUser != "" && !strings.Contains(taskUser, `\`) && !strings.Contains(taskUser, "@") {
		taskUser = `.\` + taskUser
	}

	createArgs := []string{
		"/create", "/s", ip,
		"/tn", name,
		"/tr", `"` + exePath + `" ` + args,
		"/sc", "once", "/st", "23:59",
		"/it", "/rl", "HIGHEST", "/f",
	}
	if user != "" {
		createArgs = append(createArgs, "/u", user, "/p", password)
	}
	if taskUser != "" {
		// 空密码也要显式传 /rp ""：省略该参数时 schtasks 会转为交互式索要密码。
		createArgs = append(createArgs, "/ru", taskUser, "/rp", password)
	}
	if out, err := schtasks(createArgs...); err != nil {
		return fmt.Errorf("创建计划任务失败: %w（%s）", err, out)
	}

	runArgs := []string{"/run", "/s", ip, "/tn", name}
	if user != "" {
		runArgs = append(runArgs, "/u", user, "/p", password)
	}
	if out, err := schtasks(runArgs...); err != nil {
		deleteTask(ip, user, password, name)
		return fmt.Errorf("启动计划任务失败: %w（%s）", err, out)
	}

	// 任务已启动，立即删除定义
	deleteTask(ip, user, password, name)
	return nil
}

func deleteTask(ip, user, password, name string) {
	args := []string{"/delete", "/s", ip, "/tn", name, "/f"}
	if user != "" {
		args = append(args, "/u", user, "/p", password)
	}
	_, _ = schtasks(args...)
}

// runService 用临时服务直接启动 agent exe。
//
// 关键：必须以 agent 自身作为服务映像，不能经 cmd.exe/.bat 间接拉起——
// 服务进程若是 cmd 的子进程，CreateProcessAsUser 会固定返回 Access is denied，
// 导致 agent 无法进入用户会话。服务以 SYSTEM 运行在 Session 0，
// agent 随后把自身提升到登录用户的交互式会话（锁屏时也能采集）。
// 服务名每次唯一：旧版本固定名一旦残留（删除被拒），会让后续推送永远建不了服务。
func runService(ip, exePath, args string) error {
	name := svcName + "-" + randSuffix()
	_, _ = sc(ip, "delete", name)
	binPath := `"` + exePath + `" ` + args
	out, err := sc(ip, "create", name, "binPath=", binPath, "start=", "demand")
	if err != nil {
		return fmt.Errorf("创建临时服务失败: %w（%s）", err, out)
	}
	// agent 不实现服务控制处理器，SCM 会报启动超时；进程已经被拉起，忽略该错误。
	go func() { _, _ = sc(ip, "start", name) }()
	go func() {
		time.Sleep(25 * time.Second)
		_, _ = sc(ip, "stop", name)
		_, _ = sc(ip, "delete", name)
	}()
	return nil
}

func sc(ip string, args ...string) (string, error) {
	cmd := exec.Command("sc.exe", append([]string{`\\` + ip}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(decodeOEM(out)), err
}

func schtasks(args ...string) (string, error) {
	cmd := exec.Command("schtasks.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(decodeOEM(out)), err
}

// decodeOEM 将 schtasks 的 OEM 代码页输出转为 UTF-8。
func decodeOEM(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	n, err := windows.MultiByteToWideChar(1 /*CP_OEMCP*/, 0, &b[0], int32(len(b)), nil, 0)
	if err != nil || n <= 0 {
		return string(b)
	}
	buf := make([]uint16, n)
	if _, err := windows.MultiByteToWideChar(1, 0, &b[0], int32(len(b)), &buf[0], n); err != nil {
		return string(b)
	}
	return windows.UTF16ToString(buf)
}
