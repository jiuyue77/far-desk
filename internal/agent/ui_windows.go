//go:build windows

// 受控端图形界面：目标机双击 agent.exe 后显示，填写（或自动带出）主控端
// 地址与配对密码即可连接，并实时显示连接状态与运行日志。
package agent

import (
	"bufio"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"fardesk/internal/agentcfg"
)

var (
	qualityNames  = []string{"流畅", "均衡", "高清"}
	qualityValues = []int{70, 85, 92}

	transportNames  = []string{"TCP（稳定兼容）", "UDP（可靠 UDP，低延迟）", "QUIC（加密低延迟）", "自动（QUIC → UDP → TCP）"}
	transportValues = []string{"tcp", "udp", "quic", "auto"}
)

type agentUI struct {
	mw      *walk.MainWindow
	status  *walk.Label
	code    *walk.LineEdit
	server  *walk.LineEdit
	pass    *walk.LineEdit
	fps     *walk.ComboBox
	quality *walk.ComboBox
	mode    *walk.ComboBox
	btnConn *walk.PushButton
	btnStop *walk.PushButton
	logBox  *walk.TextEdit

	cmd    *exec.Cmd
	closed atomic.Bool
	logLen int
}

// runAgentUI 显示受控端界面。cfg 来自 exe 尾部内嵌参数，auto 为 true 时
// 窗口显示后自动发起连接。
func runAgentUI(cfg agentcfg.Config, auto bool) {
	u := &agentUI{}
	mw, err := walk.NewMainWindow()
	if err != nil {
		log.Printf("创建受控端界面失败: %v", err)
		return
	}
	u.mw = mw
	mw.SetTitle("FarDesk 受控端")
	mw.SetSize(walk.Size{Width: 720, Height: 700})
	mw.SetLayout(walk.NewVBoxLayout())

	head, _ := walk.NewLabel(mw)
	head.SetText("FarDesk 受控端")
	note, _ := walk.NewLabel(mw)
	note.SetText("填写地址与密码后点「连接」；下载版已自动填好参数。")
	note.SetTextColor(walk.RGB(0x6B, 0x72, 0x80))

	u.status, _ = walk.NewLabel(mw)
	u.setStatus("未连接")

	// 设备码：默认由主机名 + 硬件标识生成，也可自定义；主控端连接后在设备详情核对。
	codeRow, _ := walk.NewComposite(mw)
	codeHB := walk.NewHBoxLayout()
	codeHB.SetMargins(walk.Margins{})
	codeHB.SetSpacing(8)
	codeRow.SetLayout(codeHB)
	codeLabel, _ := walk.NewLabel(codeRow)
	codeLabel.SetText("设备码")
	_ = codeLabel.SetMinMaxSize(walk.Size{Width: 90}, walk.Size{Width: 90})
	u.code, _ = walk.NewLineEdit(codeRow)
	u.code.SetText(deviceCode())
	u.code.SetToolTipText("4–24 位字母、数字或连字符；主控端连接后显示此码，用于核对目标机")
	_ = codeHB.SetStretchFactor(u.code, 1)
	codeSave, _ := walk.NewPushButton(codeRow)
	codeSave.SetText("保存")
	codeSave.Clicked().Attach(u.saveCode)
	codeHint, _ := walk.NewLabel(mw)
	codeHint.SetText("主控端连接后可在设备详情核对设备码；修改后点「保存」或直接连接生效。")
	codeHint.SetTextColor(walk.RGB(0x6B, 0x72, 0x80))

	u.server = uiField(mw, "主控端地址", cfg.Server, false)
	u.server.SetToolTipText("例如 192.168.2.253:48731")
	u.pass = uiField(mw, "配对密码", cfg.Password, true)
	u.pass.SetToolTipText("主控端设置的固定配对密码")

	fpsIdx := 0
	if cfg.FPS == 60 {
		fpsIdx = 1
	}
	u.fps = uiCombo(mw, "帧率", []string{"30", "60"}, fpsIdx)

	u.quality = uiCombo(mw, "画质", qualityNames, qualityIndex(cfg.Quality))
	u.mode = uiCombo(mw, "传输协议", transportNames, transportIndex(cfg.Mode))

	btnRow, _ := walk.NewComposite(mw)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	u.btnStop, _ = walk.NewPushButton(btnRow)
	u.btnStop.SetText("断开")
	u.btnStop.SetEnabled(false)
	u.btnConn, _ = walk.NewPushButton(btnRow)
	u.btnConn.SetText("连接")
	u.btnConn.Clicked().Attach(u.connect)
	u.btnStop.Clicked().Attach(u.disconnect)

	logLabel, _ := walk.NewLabel(mw)
	logLabel.SetText("运行日志")
	u.logBox, _ = walk.NewTextEdit(mw)
	u.logBox.SetReadOnly(true)
	_ = u.logBox.SetMinMaxSize(walk.Size{Height: 240}, walk.Size{Height: 240})

	mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		u.closed.Store(true)
		u.stopWorker()
	})
	if auto && cfg.Server != "" {
		mw.Starting().Attach(func() {
			time.AfterFunc(400*time.Millisecond, func() {
				if u.closed.Load() {
					return
				}
				mw.Synchronize(u.connect)
			})
		})
	}
	mw.Run()
	log.Printf("受控端界面已退出")
}

// uiField 创建「标签 + 输入框」一行。
func uiField(parent walk.Container, label, value string, password bool) *walk.LineEdit {
	row, _ := walk.NewComposite(parent)
	row.SetLayout(walk.NewHBoxLayout())
	lbl, _ := walk.NewLabel(row)
	lbl.SetText(label)
	_ = lbl.SetMinMaxSize(walk.Size{Width: 90}, walk.Size{Width: 90})
	edit, _ := walk.NewLineEdit(row)
	edit.SetText(value)
	if password {
		edit.SetPasswordMode(true)
	}
	return edit
}

// uiCombo 创建「标签 + 下拉框」一行。
func uiCombo(parent walk.Container, label string, items []string, idx int) *walk.ComboBox {
	row, _ := walk.NewComposite(parent)
	row.SetLayout(walk.NewHBoxLayout())
	lbl, _ := walk.NewLabel(row)
	lbl.SetText(label)
	_ = lbl.SetMinMaxSize(walk.Size{Width: 90}, walk.Size{Width: 90})
	combo, _ := walk.NewComboBox(row)
	combo.SetModel(items)
	combo.SetCurrentIndex(idx)
	return combo
}

func transportIndex(m string) int {
	for i, v := range transportValues {
		if v == m {
			return i
		}
	}
	return 0
}

func qualityIndex(q int) int {
	switch {
	case q <= 78:
		return 0
	case q <= 88:
		return 1
	default:
		return 2
	}
}

// saveCode 保存自定义设备码；连接时也会按当前输入再保存一次。
func (u *agentUI) saveCode() {
	code, err := setDeviceCode(u.code.Text())
	if err != nil {
		walk.MsgBox(u.mw, "FarDesk 受控端", err.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}
	u.code.SetText(code)
	u.appendLog("设备码已保存：" + code)
}

func (u *agentUI) connect() {
	if u.cmd != nil {
		return
	}
	server := strings.TrimSpace(u.server.Text())
	if server == "" {
		walk.MsgBox(u.mw, "FarDesk 受控端", "请填写主控端地址，例如 192.168.2.253:48731",
			walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}
	pass := u.pass.Text()
	if pass == "" {
		walk.MsgBox(u.mw, "FarDesk 受控端", "请填写主控端设置中的配对密码",
			walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}
	if _, err := setDeviceCode(u.code.Text()); err != nil {
		// 设备码只用于核对目标机，保存失败不阻断连接。
		u.appendLog("设备码未保存：" + err.Error())
	}
	exe, err := os.Executable()
	if err != nil {
		walk.MsgBox(u.mw, "FarDesk 受控端", err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	fps := 30
	if u.fps.CurrentIndex() == 1 {
		fps = 60
	}
	qi := u.quality.CurrentIndex()
	if qi < 0 || qi >= len(qualityValues) {
		qi = 2
	}
	mi := u.mode.CurrentIndex()
	if mi < 0 || mi >= len(transportValues) {
		mi = 0
	}
	args := []string{
		"-headless",
		"-c", server,
		"-pass", pass,
		"-fps", strconv.Itoa(fps),
		"-quality", strconv.Itoa(qualityValues[qi]),
		"-mode", transportValues[mi],
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), "FARDESK_UI_STREAM=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		walk.MsgBox(u.mw, "FarDesk 受控端", err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if err := cmd.Start(); err != nil {
		walk.MsgBox(u.mw, "FarDesk 受控端", "启动受控端失败："+err.Error(),
			walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	u.cmd = cmd
	u.btnConn.SetEnabled(false)
	u.btnStop.SetEnabled(true)
	u.setStatus("正在连接 " + server + "…")
	u.appendLog("—— 启动受控端 " + server + " ——")

	go func() {
		// 先读完管道再 Wait：Wait 会关闭管道，提前调用会截断日志。
		u.streamLogs(stderr)
		waitErr := cmd.Wait()
		u.mw.Synchronize(func() {
			if u.closed.Load() || u.cmd != cmd {
				return
			}
			u.cmd = nil
			u.btnConn.SetEnabled(true)
			u.btnStop.SetEnabled(false)
			if waitErr != nil {
				u.setStatus("未连接（受控端已退出）")
			} else {
				u.setStatus("未连接")
			}
			u.appendLog("—— 受控端已停止 ——")
		})
	}()
}

// disconnect 用户主动断开：结束受控端子进程。
func (u *agentUI) disconnect() {
	u.stopWorker()
	u.setStatus("未连接")
	u.appendLog("—— 已断开 ——")
}

func (u *agentUI) stopWorker() {
	if u.cmd != nil && u.cmd.Process != nil {
		_ = u.cmd.Process.Kill()
	}
}

func (u *agentUI) streamLogs(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for sc.Scan() {
		line := sc.Text()
		if u.closed.Load() {
			return
		}
		u.mw.Synchronize(func() {
			if u.closed.Load() || u.mw.IsDisposed() {
				return
			}
			u.appendLog(line)
			u.onLine(line)
		})
	}
}

// onLine 从受控端日志推导当前状态。
func (u *agentUI) onLine(line string) {
	switch {
	case strings.Contains(line, "已连接主控端"):
		u.setStatus("已连接，等待画面…")
		u.status.SetTextColor(walk.RGB(0x1B, 0x8A, 0x3E))
	case strings.Contains(line, "首帧已发送"), strings.Contains(line, "开始采集推流"):
		u.setStatus("已连接，正在传输画面")
		u.status.SetTextColor(walk.RGB(0x1B, 0x8A, 0x3E))
	case strings.Contains(line, "连接主控端失败"):
		u.setStatus("无法连接主控端，自动重试中…")
		u.status.SetTextColor(walk.RGB(0xB4, 0x53, 0x09))
	case strings.Contains(line, "连接结束"), strings.Contains(line, "收到退出信号"):
		u.setStatus("连接已断开")
	}
}

func (u *agentUI) setStatus(s string) {
	u.status.SetText("状态：" + s)
	if s == "未连接" || strings.HasPrefix(s, "未连接") {
		u.status.SetTextColor(walk.RGB(0x6B, 0x72, 0x80))
	}
}

func (u *agentUI) appendLog(line string) {
	if u.logBox == nil {
		return
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	// 长时间运行会累积大量日志，超过 200KB 清空重来。
	if u.logLen > 200*1024 {
		_ = u.logBox.SetText("")
		u.logLen = 0
	}
	u.logBox.AppendText(line + "\r\n")
	u.logLen += len(line) + 2
	win.SendMessage(u.logBox.Handle(), win.EM_SCROLLCARET, 0, 0)
}
