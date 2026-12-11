//go:build windows

package ui

// 方式二：Windows 远程桌面（RDP）外部会话。
//
// FarDesk 不把 mstsc 画面嵌入自己的窗口，只负责：
//   - 生成并维护 .rdp 文件（地址、用户名、剪贴板/声音重定向）；
//   - 用 cmdkey 写入本次登录凭据，关闭会话后删除；
//   - 启动 mstsc 外部窗口，并在会话窗口保留一个「RDP 外部会话」标签
//     （重开 / 打开 .rdp / 断开）；
//   - 首次连接发现 3389 未开放时，可经既有自研会话让受控端（SYSTEM）
//     一次性修正远程桌面配置，之后即可直接连接。

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/devmgr"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/store"
)

// rdpPort 远程桌面服务端默认端口。
const rdpPort = 3389

// rdpState 一个 RDP 外部会话的运行时状态。
type rdpState struct {
	file string
	cmd  *exec.Cmd
}

// rdpChoice RDP 端口未开放时的处理选择。
const (
	rdpChoiceCancel = iota
	rdpChoiceOpen
	rdpChoiceFix
)

// connectRDPDevice 连接 RDP 设备。已确认家庭版时不再探测或尝试修复，
// 直接提示不支持 RDP 主机并给出改用自研方式的选项。
func (a *App) connectRDPDevice(dev devmgr.Device) {
	if devmgr.IsHomeEdition(dev.Edition) {
		a.promptRDPUnsupported(dev)
		return
	}
	sv := a.addSession(dev)
	user := dev.AdminUser
	pass, _ := a.devices.Credential(dev)
	sv.startRDP(user, pass)
}

// promptRDPUnsupported 提示家庭版不支持 RDP 主机；用户选择后把设备切回
// 自研方式并立即连接（家庭版之间也能用配对码互控）。
func (a *App) promptRDPUnsupported(dev devmgr.Device) {
	if !showRDPUnsupportedDialog(a.mw, dev) {
		return
	}
	dev.ConnMode = devmgr.ModeDirect
	if err := a.devices.UpdateDevice(dev, "", false); err != nil {
		log.Printf("切换设备为自研方式失败: %v", err)
	}
	a.refreshTree()
	a.connectDevice(dev)
}

// startRDP 以外部 mstsc 方式连接目标机。
// 先探测 3389；未开放时提供「自动修复并连接」（经自研会话下发修复清单）或直接打开。
func (s *sessionView) startRDP(user, pass string) {
	// 已知家庭版：没有远程桌面主机，直接结束标签，避免反复探测/修复。
	if devmgr.IsHomeEdition(s.dev.Edition) {
		walk.MsgBox(s.app.mw, i18n.T("rdp.homeTitle"), i18n.T("rdp.homeText"),
			walk.MsgBoxIconWarning|walk.MsgBoxOK)
		s.app.removeSession(s)
		return
	}
	s.connMu.Lock()
	s.user, s.pass = user, pass
	s.connMu.Unlock()

	app := s.app
	app.setStatus(i18n.T("status.rdpProbe", "ip", s.dev.IP))
	s.setPlaceholder(i18n.T("rdp.probing", "ip", s.dev.IP))
	go func() {
		if rdpPortOpen(s.dev.IP) {
			app.saveCheckReport(s.dev, i18n.T("rdp.checkOpen", "ip", s.dev.IP), "")
			app.ui(func() {
				if app.hasSession(s) {
					s.launchRDP()
				}
			})
			return
		}
		app.saveCheckReport(s.dev, i18n.T("rdp.checkClosed", "ip", s.dev.IP),
			i18n.T("rdp.checkClosedAdvice"))
		var choice int
		app.mw.Synchronize(func() { choice = showRDPUnavailableDialog(app.mw, s.dev) })
		app.ui(func() {
			// 探测期间用户可能已关闭标签，避免为已移除的会话再开窗口。
			if !app.hasSession(s) {
				return
			}
			switch choice {
			case rdpChoiceFix:
				// 先展示具体改动清单，由用户勾选后再建立自研会话下发修复。
				mask := showRDPFixDialog(app.mw, s.dev)
				if mask == 0 {
					app.removeSession(s)
					return
				}
				s.setRDPFix(mask)
				s.startConnect(user, pass)
			case rdpChoiceOpen:
				s.launchRDP()
			default:
				app.removeSession(s)
			}
		})
	}()
}

// setRDPFix 标记本次连接用于修正 RDP 配置，mask 为勾选的修复项；
// 修复成功后自动打开远程桌面。
func (s *sessionView) setRDPFix(mask uint8) {
	s.connMu.Lock()
	s.rdpFixPending = mask != 0
	s.rdpFixMask = mask
	s.rdpAutoOpen = mask != 0
	s.connMu.Unlock()
}

// launchRDP 生成 .rdp、写入凭据并启动 mstsc。
func (s *sessionView) launchRDP() {
	app := s.app
	s.connMu.Lock()
	user, pass := s.user, s.pass
	s.connMu.Unlock()

	path, err := writeRDPFile(s.dev, user)
	if err != nil {
		walk.MsgBox(app.sessWin, i18n.T("rdp.title"), i18n.T("rdp.fileFail", "err", err.Error()),
			walk.MsgBoxIconError|walk.MsgBoxOK)
		app.removeSession(s)
		return
	}
	writeRDPCredential(s.dev.IP, user, pass)
	cmd := exec.Command("mstsc.exe", path)
	if err := cmd.Start(); err != nil {
		walk.MsgBox(app.sessWin, i18n.T("rdp.title"), i18n.T("rdp.launchFail", "err", err.Error()),
			walk.MsgBoxIconError|walk.MsgBoxOK)
		app.removeSession(s)
		return
	}
	s.connMu.Lock()
	s.rdp = &rdpState{file: path, cmd: cmd}
	s.connecting = false
	s.connMarked = true
	s.connMu.Unlock()
	if s.remote != nil {
		s.remote.setPlaceholder(i18n.T("rdp.placeholder", "ip", s.dev.IP))
	}
	app.setStatus(i18n.T("status.rdpStarted", "ip", s.dev.IP))
	s.updateTab()
	app.updateActions()
	go func() {
		_ = cmd.Wait()
		app.ui(func() { s.onRDPExit() })
	}()
}

// onRDPExit mstsc 窗口已关闭：保留标签供重开，并清理临时凭据。
func (s *sessionView) onRDPExit() {
	s.connMu.Lock()
	has := s.rdp != nil
	s.connMu.Unlock()
	if !has {
		return
	}
	clearRDPCredential(s.dev.IP)
	if s.remote != nil {
		s.remote.setPlaceholder(i18n.T("rdp.closed"))
	}
	s.updateTab()
	s.app.setStatus(i18n.T("rdp.closed"))
	s.app.refreshSessionBar()
}

// reopenRDP 重新打开远程桌面窗口（上一次 mstsc 已退出）。
func (s *sessionView) reopenRDP() {
	s.connMu.Lock()
	st := s.rdp
	s.connMu.Unlock()
	if st == nil {
		return
	}
	if st.cmd != nil && st.cmd.ProcessState == nil {
		s.app.setStatus(i18n.T("rdp.running"))
		return
	}
	s.launchRDP()
}

// openRDPFile 用系统默认方式打开 .rdp 文件（便于手工调整或排错）。
func (s *sessionView) openRDPFile() {
	s.connMu.Lock()
	st := s.rdp
	s.connMu.Unlock()
	path := ""
	if st != nil {
		path = st.file
	}
	if path == "" {
		var err error
		path, err = writeRDPFile(s.dev, "")
		if err != nil {
			return
		}
	}
	if err := exec.Command("mstsc.exe", path).Start(); err != nil {
		walk.MsgBox(s.app.sessWin, i18n.T("rdp.title"), i18n.T("rdp.launchFail", "err", err.Error()),
			walk.MsgBoxIconError|walk.MsgBoxOK)
	}
}

// stopRDP 结束外部窗口并清理凭据（关闭标签/退出程序时调用）。
func (s *sessionView) stopRDP() {
	s.connMu.Lock()
	st := s.rdp
	s.rdp = nil
	s.connMu.Unlock()
	if st == nil {
		return
	}
	if st.cmd != nil && st.cmd.Process != nil {
		_ = st.cmd.Process.Kill()
	}
	clearRDPCredential(s.dev.IP)
}

// maybeRequestRDPPrep 会话连上后，如果本次连接是为修复 RDP 配置而建立，
// 自动下发一次修复清单（受控端以 SYSTEM/管理员权限执行）。
func (s *sessionView) maybeRequestRDPPrep(agentVer string) {
	s.connMu.Lock()
	pending := s.rdpFixPending
	mask := s.rdpFixMask
	s.rdpFixPending = false
	s.connMu.Unlock()
	if !pending {
		return
	}
	if !proto.SupportRDPPrep(agentVer) {
		s.app.ui(func() {
			walk.MsgBox(s.app.sessWin, i18n.T("rdp.fixTitle"), i18n.T("rdp.agentOld"),
				walk.MsgBoxIconWarning|walk.MsgBoxOK)
		})
		return
	}
	s.viewer.RequestRDPPrep(mask)
	s.app.ui(func() { s.app.setStatus(i18n.T("rdp.fixing")) })
}

// onRDPPrep 受控端完成 RDP 配置修正（会话读取线程）。
func (s *sessionView) onRDPPrep(r proto.RDPPrepResult) {
	app := s.app
	s.connMu.Lock()
	dev := s.dev
	autoOpen := s.rdpAutoOpen
	s.rdpAutoOpen = false
	s.connMu.Unlock()

	if dev.ID != "" && r.Edition != "" {
		if err := app.devices.SetEdition(dev.ID, r.Edition); err == nil {
			s.connMu.Lock()
			s.dev.Edition = r.Edition
			s.connMu.Unlock()
			app.ui(func() { app.refreshTree() })
		}
	}
	log.Printf("远程桌面配置修正：%s 成功=%d 失败=%d 端口=%v", r.Edition, len(r.Applied), len(r.Errors), r.PortOpen)

	// 把本次自检/修复结果与建议写回设备配置，供下次连接参考。
	portText := i18n.T("rdp.reportPortClosed")
	if r.PortOpen {
		portText = i18n.T("rdp.reportPortOpen")
	}
	summary := i18n.T("rdp.reportSummary", "edition", r.Edition,
		"ok", fmt.Sprint(len(r.Applied)), "fail", fmt.Sprint(len(r.Errors)), "port", portText)
	advice := ""
	switch {
	case r.Home:
		advice = i18n.T("rdp.homeText")
	case !r.OK:
		advice = strings.Join(r.Errors, "；")
	}
	app.saveCheckReport(dev, summary, advice)

	app.ui(func() {
		var owner walk.Form = app.mw
		if app.sessWin != nil {
			owner = app.sessWin
		}
		switch {
		case r.Home:
			walk.MsgBox(owner, i18n.T("rdp.homeTitle"), i18n.T("rdp.homeText"),
				walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case r.OK:
			text := i18n.T("rdp.fixDoneText", "edition", r.Edition, "items", strings.Join(r.Applied, "；"))
			if len(r.Skipped) > 0 {
				text += "\n\n" + i18n.T("rdp.fixSkipped", "items", strings.Join(r.Skipped, "；"))
			}
			walk.MsgBox(owner, i18n.T("rdp.fixDoneTitle"), text,
				walk.MsgBoxIconInformation|walk.MsgBoxOK)
		default:
			walk.MsgBox(owner, i18n.T("rdp.fixFailTitle"),
				i18n.T("rdp.fixFailText", "errors", strings.Join(r.Errors, "\n")),
				walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		if autoOpen {
			// 修复成功：直接新建一个 RDP 外部会话，并关闭本次自研修复会话。
			app.openRDPExternal(dev)
			s.close()
		}
	})
}

// rdpPortOpen 探测目标机远程桌面端口是否可连。
func rdpPortOpen(ip string) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(rdpPort)), 1500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// writeRDPFile 生成最小可用的 .rdp 文件（每个目标机一份，便于「打开 .rdp」）。
func writeRDPFile(dev devmgr.Device, user string) (string, error) {
	dir, err := store.Dir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "rdp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := strings.NewReplacer(":", "_", "\\", "_", "/", "_", "*", "_", "?", "_").Replace(dev.IP)
	path := filepath.Join(dir, name+".rdp")
	content := fmt.Sprintf(`full address:s:%s:%d
username:s:%s
prompt for credentials:i:0
authentication level:i:2
enablecredsspsupport:i:1
screen mode id:i:1
use multimon:i:0
smart sizing:i:1
redirectclipboard:i:1
audiomode:i:0
`, dev.IP, rdpPort, user)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// writeRDPCredential 用凭据管理器写入本次 RDP 登录凭据，关闭后删除。
func writeRDPCredential(ip, user, pass string) {
	if user == "" && pass == "" {
		return
	}
	args := []string{"/generic:TERMSRV/" + ip}
	if user != "" {
		args = append(args, "/user:"+user)
	}
	if pass != "" {
		args = append(args, "/pass:"+pass)
	}
	runQuiet("cmdkey.exe", args...)
}

// clearRDPCredential 删除本机保存的该目标 RDP 凭据。
func clearRDPCredential(ip string) {
	runQuiet("cmdkey.exe", "/delete:TERMSRV/"+ip)
}

// runQuiet 静默执行命令（不弹控制台窗口），忽略结果。
func runQuiet(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()
}

// showRDPUnsupportedDialog 家庭版不支持 RDP 主机时的提示。
// 返回 true 表示用户选择改用 FarDesk 自研方式连接。
func showRDPUnsupportedDialog(owner walk.Form, dev devmgr.Device) bool {
	useDirect := false
	dlg, _ := newDialogScaffold(owner, i18n.T("rdp.homeTitle"), 580, 300)
	if dlg == nil {
		return false
	}
	tip, _ := walk.NewLabel(dlg)
	tip.SetText(i18n.T("rdp.homeUnsupported", "ip", dev.IP))

	card := sectionCard(dlg, "")
	if lbl, err := walk.NewLabel(card); err == nil {
		lbl.SetName("dim")
		lbl.SetText(i18n.T("rdp.homeOptions"))
	}

	row, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(row)
	_, _ = newFlatButtonSized(row, i18n.T("common.cancel"), false, 96, 36, func() { dlg.Cancel() })
	_, _ = newFlatButtonSized(row, i18n.T("rdp.switchToDirect"), true, 150, 36, func() {
		useDirect = true
		dlg.Accept()
	})
	bindDialogKeys(dlg, nil, func() { dlg.Cancel() })

	themeAll(dlg, activePalette)
	dlg.Run()
	return useDirect
}

// saveCheckReport 把最近一次连接前自检的结论与建议写入设备配置。
func (a *App) saveCheckReport(dev devmgr.Device, summary, advice string) {
	if dev.ID == "" {
		return
	}
	if err := a.devices.SetCheckReport(dev.ID, time.Now().Format(time.RFC3339), summary, advice); err != nil {
		log.Printf("保存自检结果失败: %v", err)
	}
}

// showRDPFixDialog 展示具体改动清单并让用户勾选要执行的修复项。
// 返回 0 表示取消；否则返回 proto.RDPFix* 位掩码。
func showRDPFixDialog(owner walk.Form, dev devmgr.Device) uint8 {
	var mask uint8
	dlg, _ := newDialogScaffold(owner, i18n.T("rdp.fixConfirmTitle"), 640, 520)
	if dlg == nil {
		return 0
	}
	intro, _ := walk.NewLabel(dlg)
	intro.SetText(i18n.T("rdp.fixConfirmIntro", "ip", dev.IP))

	card := sectionCard(dlg, i18n.T("rdp.fixConfirmChanges"))
	type item struct {
		bit  uint8
		text string
	}
	items := []item{
		{proto.RDPFixRemoteDesktop, i18n.T("rdp.fixItemRDP")},
		{proto.RDPFixNLA, i18n.T("rdp.fixItemNLA")},
		{proto.RDPFixFirewall, i18n.T("rdp.fixItemFirewall")},
		{proto.RDPFixUsers, i18n.T("rdp.fixItemUsers")},
		{proto.RDPFixService, i18n.T("rdp.fixItemService")},
	}
	boxes := make([]*flatCheck, len(items))
	for i, it := range items {
		boxes[i], _ = newFlatCheck(card, it.text, true, 560, nil)
	}

	note, _ := walk.NewLabel(dlg)
	note.SetName("dim")
	note.SetText(i18n.T("rdp.fixConfirmNote"))

	row, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(row)
	_, _ = newFlatButtonSized(row, i18n.T("common.cancel"), false, 96, 36, func() { dlg.Cancel() })
	_, _ = newFlatButtonSized(row, i18n.T("rdp.confirmConnect"), true, 120, 36, func() {
		var sel uint8
		for i, it := range items {
			if boxes[i] != nil && boxes[i].Checked() {
				sel |= it.bit
			}
		}
		if sel == 0 {
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("rdp.fixNoneSelected"),
				walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		mask = sel
		dlg.Accept()
	})
	bindDialogKeys(dlg, nil, func() { dlg.Cancel() })

	themeAll(dlg, activePalette)
	dlg.Run()
	return mask
}

// showRDPUnavailableDialog 3389 未开放时的处理选择窗口。
func showRDPUnavailableDialog(owner walk.Form, dev devmgr.Device) int {
	choice := rdpChoiceCancel
	dlg, _ := newDialogScaffold(owner, i18n.T("rdp.unavailableTitle"), 580, 340)
	if dlg == nil {
		return rdpChoiceCancel
	}
	tip, _ := walk.NewLabel(dlg)
	edition := strings.TrimSpace(dev.Edition)
	if edition == "" {
		edition = i18n.T("precheck.unknown")
	}
	tip.SetText(i18n.T("rdp.unavailableText", "ip", dev.IP, "edition", edition))

	card := sectionCard(dlg, "")
	if lbl, err := walk.NewLabel(card); err == nil {
		lbl.SetName("dim")
		lbl.SetText(i18n.T("rdp.homeNote"))
	}

	row, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(row)
	_, _ = newFlatButtonSized(row, i18n.T("common.cancel"), false, 96, 36, func() {
		choice = rdpChoiceCancel
		dlg.Accept()
	})
	_, _ = newFlatButtonSized(row, i18n.T("rdp.openAnyway"), false, 120, 36, func() {
		choice = rdpChoiceOpen
		dlg.Accept()
	})
	_, _ = newFlatButtonSized(row, i18n.T("rdp.fixAndConnect"), true, 150, 36, func() {
		choice = rdpChoiceFix
		dlg.Accept()
	})
	bindDialogKeys(dlg, nil, func() { dlg.Cancel() })

	themeAll(dlg, activePalette)
	dlg.Run()
	return choice
}
