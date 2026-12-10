//go:build windows

package agent

import (
	"encoding/binary"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

const boostTask = "FarDeskAgentBoost"

// taskTried 保证「计划任务兜底」每进程只尝试一次，避免轮询重复注册。
var taskTried bool

// launchViaTask 用本机会话的计划任务把 agent 拉进用户交互式会话。
// SYSTEM 注册 LogonType=InteractiveToken 的任务不需要密码，规避了
// 空密码环境下 CreateProcessAsUser / schtasks 远程调用被拒的问题。
func launchViaTask(token windows.Token, password string, sid uint32) bool {
	user, err := token.GetTokenUser()
	if err != nil || user.User.Sid == nil {
		logOnce(0x200, "读取交互式用户 SID 失败: %v", err)
		return false
	}
	if !user.User.Sid.IsValid() {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	xmlPath := filepath.Join(filepath.Dir(exe), "boost.xml")
	if err := os.WriteFile(xmlPath, buildTaskXML(user.User.Sid.String(), exe, password), 0o644); err != nil {
		logOnce(0x201, "写入计划任务配置失败: %v", err)
		return false
	}
	defer os.Remove(xmlPath)

	if out, err := runSchtasks("/create", "/tn", boostTask, "/xml", xmlPath, "/f"); err != nil {
		logOnce(0x202, "注册会话提升任务失败: %v（%s）", err, out)
		return false
	}
	if out, err := runSchtasks("/run", "/tn", boostTask); err != nil {
		logOnce(0x203, "运行会话提升任务失败: %v（%s）", err, out)
		_, _ = runSchtasks("/delete", "/tn", boostTask, "/f")
		return false
	}
	go func() {
		time.Sleep(5 * time.Second)
		_, _ = runSchtasks("/delete", "/tn", boostTask, "/f")
	}()
	log.Printf("已通过计划任务提升到会话 %d 运行", sid)
	return true
}

func runSchtasks(args ...string) (string, error) {
	cmd := exec.Command("schtasks.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(decodeOEM(out)), err
}

// buildTaskXML 生成 v1.2 任务定义：以交互式令牌运行、最高权限、无执行时限。
// 任务计划程序要求 XML 为 UTF-16LE（带 BOM）。
func buildTaskXML(userSID, exe, password string) []byte {
	args := make([]string, 0, len(os.Args))
	for _, a := range os.Args[1:] {
		args = append(args, syscall.EscapeArg(a))
	}
	args = append(args, "-pass", password)

	xml := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>FarDesk agent session boost</Description></RegistrationInfo>
  <Triggers/>
  <Principals>
    <Principal id="Author">
      <UserId>` + xmlEscape(userSID) + `</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>Parallel</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings><StopOnIdleEnd>false</StopOnIdleEnd><RestartOnIdle>false</RestartOnIdle></IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + xmlEscape(exe) + `</Command>
      <Arguments>` + xmlEscape(strings.Join(args, " ")) + `</Arguments>
      <WorkingDirectory>` + xmlEscape(filepath.Dir(exe)) + `</WorkingDirectory>
    </Exec>
  </Actions>
</Task>`

	u := utf16.Encode([]rune(xml))
	buf := make([]byte, 2+len(u)*2)
	buf[0], buf[1] = 0xFF, 0xFE
	for i, v := range u {
		binary.LittleEndian.PutUint16(buf[2+i*2:], v)
	}
	return buf
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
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
