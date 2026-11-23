//go:build windows

package ui

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/clipboard"
	"fardesk/internal/devmgr"
	"fardesk/internal/filectl"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/session"
	"fardesk/internal/store"
)

// fieldRow 创建「标签 + 输入框」一行，返回输入框。
func fieldRow(parent walk.Container, label string) *walk.LineEdit {
	row, err := walk.NewComposite(parent)
	if err != nil {
		return nil
	}
	row.SetLayout(walk.NewHBoxLayout())
	lbl, err := walk.NewLabel(row)
	if err == nil {
		lbl.SetText(label)
		_ = lbl.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	}
	edit, _ := walk.NewLineEdit(row)
	return edit
}

func groupNames(lib devmgr.Library) ([]string, []string) {
	names := []string{i18n.T("device.ungrouped")}
	ids := []string{""}
	var walkGroups func(parentID, prefix string)
	walkGroups = func(parentID, prefix string) {
		for _, g := range lib.Children(parentID) {
			names = append(names, prefix+g.Name)
			ids = append(ids, g.ID)
			walkGroups(g.ID, prefix+"    ")
		}
	}
	walkGroups("", "")
	return names, ids
}

// showDeviceDialog 添加/编辑设备。返回设备、密码、密码是否变更、是否确认。
func showDeviceDialog(owner walk.Form, lib devmgr.Library, dev devmgr.Device, isNew bool) (devmgr.Device, string, bool, bool) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return dev, "", false, false
	}
	titleKey := "device.add.title"
	if !isNew {
		titleKey = "device.edit.title"
	}
	dlg.SetTitle(i18n.T(titleKey))
	dlg.SetSize(walk.Size{Width: 420, Height: 360})
	dlg.SetLayout(walk.NewVBoxLayout())

	nameEdit := fieldRow(dlg, i18n.T("device.field.name"))
	nameEdit.SetText(dev.Name)
	nameEdit.SetToolTipText(i18n.T("device.name.auto"))

	ipEdit := fieldRow(dlg, i18n.T("device.field.ip"))
	ipEdit.SetText(dev.IP)

	userEdit := fieldRow(dlg, i18n.T("device.field.user"))
	userEdit.SetText(dev.AdminUser)
	if userEdit.Text() == "" {
		userEdit.SetText("Administrator")
	}

	passEdit := fieldRow(dlg, i18n.T("device.field.password"))
	passEdit.SetPasswordMode(true)

	groupRow, _ := walk.NewComposite(dlg)
	groupRow.SetLayout(walk.NewHBoxLayout())
	groupLabel, _ := walk.NewLabel(groupRow)
	groupLabel.SetText(i18n.T("device.field.group"))
	_ = groupLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	groupCombo, _ := walk.NewComboBox(groupRow)
	names, ids := groupNames(lib)
	groupCombo.SetModel(names)
	groupIdx := 0
	for i, id := range ids {
		if id == dev.GroupID {
			groupIdx = i
		}
	}
	groupCombo.SetCurrentIndex(groupIdx)

	noteEdit := fieldRow(dlg, i18n.T("device.field.note"))
	noteEdit.SetText(dev.Note)

	saveChk, _ := walk.NewCheckBox(dlg)
	saveChk.SetText(i18n.T("device.field.saveCredential"))
	saveChk.SetChecked(dev.SaveCredential)

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	okBtn, _ := walk.NewPushButton(btnRow)
	okBtn.SetText(i18n.T("common.ok"))
	cancelBtn, _ := walk.NewPushButton(btnRow)
	cancelBtn.SetText(i18n.T("common.cancel"))
	dlg.SetDefaultButton(okBtn)
	dlg.SetCancelButton(cancelBtn)

	result := dev
	password := ""
	passwordChanged := false
	confirmed := false

	cancelBtn.Clicked().Attach(func() { dlg.Cancel() })
	okBtn.Clicked().Attach(func() {
		ip := strings.TrimSpace(ipEdit.Text())
		if ip == "" {
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("device.err.ip"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		result.Name = strings.TrimSpace(nameEdit.Text())
		result.IP = ip
		result.AdminUser = strings.TrimSpace(userEdit.Text())
		result.Note = strings.TrimSpace(noteEdit.Text())
		result.SaveCredential = saveChk.Checked()
		if idx := groupCombo.CurrentIndex(); idx >= 0 && idx < len(ids) {
			result.GroupID = ids[idx]
		}
		password = passEdit.Text()
		passwordChanged = password != ""
		if !result.SaveCredential {
			passwordChanged = true
		}
		confirmed = true
		dlg.Accept()
	})

	themeAll(dlg, activePalette)
	dlg.Run()
	return result, password, passwordChanged, confirmed
}

// showGroupDialog 添加/重命名分组。
func showGroupDialog(owner walk.Form, title, name string, lib devmgr.Library, parentID string) (string, string, bool) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return "", "", false
	}
	dlg.SetTitle(title)
	dlg.SetSize(walk.Size{Width: 380, Height: 220})
	dlg.SetLayout(walk.NewVBoxLayout())

	nameEdit := fieldRow(dlg, i18n.T("group.field.name"))
	nameEdit.SetText(name)

	parentRow, _ := walk.NewComposite(dlg)
	parentRow.SetLayout(walk.NewHBoxLayout())
	parentLabel, _ := walk.NewLabel(parentRow)
	parentLabel.SetText(i18n.T("group.field.parent"))
	_ = parentLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	combo, _ := walk.NewComboBox(parentRow)
	names, ids := groupNames(lib)
	names[0] = i18n.T("group.root")
	combo.SetModel(names)
	idx := 0
	for i, id := range ids {
		if id == parentID {
			idx = i
		}
	}
	combo.SetCurrentIndex(idx)

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	okBtn, _ := walk.NewPushButton(btnRow)
	okBtn.SetText(i18n.T("common.ok"))
	cancelBtn, _ := walk.NewPushButton(btnRow)
	cancelBtn.SetText(i18n.T("common.cancel"))
	dlg.SetDefaultButton(okBtn)
	dlg.SetCancelButton(cancelBtn)

	outName, outParent := "", ""
	confirmed := false
	cancelBtn.Clicked().Attach(func() { dlg.Cancel() })
	okBtn.Clicked().Attach(func() {
		outName = strings.TrimSpace(nameEdit.Text())
		if outName == "" {
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("group.err.name"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		if i := combo.CurrentIndex(); i >= 0 && i < len(ids) {
			outParent = ids[i]
		}
		confirmed = true
		dlg.Accept()
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	return outName, outParent, confirmed
}

// showCredentials 管理员凭据输入。
func showCredentials(owner walk.Form, ip, user string) (string, string, bool) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return "", "", false
	}
	dlg.SetTitle(i18n.T("connect.credentials.title"))
	dlg.SetSize(walk.Size{Width: 440, Height: 240})
	dlg.SetLayout(walk.NewVBoxLayout())

	hint, _ := walk.NewLabel(dlg)
	hint.SetText(i18n.T("connect.credentials.text", "ip", ip))

	userEdit := fieldRow(dlg, i18n.T("device.field.user"))
	if user == "" {
		user = "Administrator"
	}
	userEdit.SetText(user)
	passEdit := fieldRow(dlg, i18n.T("device.field.password"))
	passEdit.SetPasswordMode(true)
	_ = passEdit.SetToolTipText(i18n.T("connect.emptyPasswordHint"))

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	okBtn, _ := walk.NewPushButton(btnRow)
	okBtn.SetText(i18n.T("common.ok"))
	cancelBtn, _ := walk.NewPushButton(btnRow)
	cancelBtn.SetText(i18n.T("common.cancel"))
	dlg.SetDefaultButton(okBtn)
	dlg.SetCancelButton(cancelBtn)

	outUser, outPass := "", ""
	confirmed := false
	cancelBtn.Clicked().Attach(func() { dlg.Cancel() })
	okBtn.Clicked().Attach(func() {
		outUser = strings.TrimSpace(userEdit.Text())
		outPass = passEdit.Text()
		if outUser == "" {
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("connect.needUser"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		confirmed = true
		dlg.Accept()
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	return outUser, outPass, confirmed
}

// showSettings 设置对话框。
func showSettings(owner walk.Form, in store.Settings) (store.Settings, bool) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return in, false
	}
	dlg.SetTitle(i18n.T("settings.title"))
	dlg.SetSize(walk.Size{Width: 460, Height: 620})
	dlg.SetLayout(walk.NewVBoxLayout())

	// 通用
	general, _ := walk.NewGroupBox(dlg)
	general.SetTitle(i18n.T("settings.general"))
	general.SetLayout(walk.NewVBoxLayout())

	langRow, _ := walk.NewComposite(general)
	langRow.SetLayout(walk.NewHBoxLayout())
	langLabel, _ := walk.NewLabel(langRow)
	langLabel.SetText(i18n.T("settings.language"))
	_ = langLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	langCombo, _ := walk.NewComboBox(langRow)
	langs := i18n.Languages()
	display := make([]string, len(langs))
	langIdx := 0
	for i, l := range langs {
		display[i] = l
		if l == in.Language {
			langIdx = i
		}
	}
	langCombo.SetModel(display)
	langCombo.SetCurrentIndex(langIdx)

	saveChk, _ := walk.NewCheckBox(general)
	saveChk.SetText(i18n.T("settings.saveCredential"))
	saveChk.SetChecked(in.SaveCredential)
	cleanChk, _ := walk.NewCheckBox(general)
	cleanChk.SetText(i18n.T("settings.autoCleanup"))
	cleanChk.SetChecked(in.AutoCleanup)

	themeRow, _ := walk.NewComposite(general)
	themeRow.SetLayout(walk.NewHBoxLayout())
	themeLabel, _ := walk.NewLabel(themeRow)
	themeLabel.SetText(i18n.T("settings.theme"))
	_ = themeLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	themeCombo, _ := walk.NewComboBox(themeRow)
	themeCombo.SetModel(settingsThemeNames())
	themeCombo.SetCurrentIndex(themeModeIndex(in.Theme))

	// 连接
	conn, _ := walk.NewGroupBox(dlg)
	conn.SetTitle(i18n.T("settings.connection"))
	conn.SetLayout(walk.NewVBoxLayout())
	listenEdit := fieldRow(conn, i18n.T("settings.listenPort"))
	listenEdit.SetText(strconv.Itoa(in.ListenPort))
	dataEdit := fieldRow(conn, i18n.T("settings.dataPort"))
	dataEdit.SetText(strconv.Itoa(in.DataPort))
	probeEdit := fieldRow(conn, i18n.T("settings.probeInterval"))
	probeEdit.SetText(strconv.Itoa(in.ProbeIntervalSec))

	transportRow, _ := walk.NewComposite(conn)
	transportRow.SetLayout(walk.NewHBoxLayout())
	transportLabel, _ := walk.NewLabel(transportRow)
	transportLabel.SetText(i18n.T("settings.transport"))
	_ = transportLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	transportCombo, _ := walk.NewComboBox(transportRow)
	transports := []string{"tcp", "udp", "quic", "auto"}
	transportCombo.SetModel([]string{
		i18n.T("settings.transport.tcp"),
		i18n.T("settings.transport.udp"),
		i18n.T("settings.transport.quic"),
		i18n.T("settings.transport.auto"),
	})
	transportIdx := 0
	for i, m := range transports {
		if m == in.Transport {
			transportIdx = i
		}
	}
	transportCombo.SetCurrentIndex(transportIdx)
	transportCombo.SetToolTipText(i18n.T("settings.transport.tip"))

	// 显示
	disp, _ := walk.NewGroupBox(dlg)
	disp.SetTitle(i18n.T("settings.display"))
	disp.SetLayout(walk.NewVBoxLayout())

	fpsRow, _ := walk.NewComposite(disp)
	fpsRow.SetLayout(walk.NewHBoxLayout())
	fpsLabel, _ := walk.NewLabel(fpsRow)
	fpsLabel.SetText(i18n.T("settings.fps"))
	_ = fpsLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	fpsCombo, _ := walk.NewComboBox(fpsRow)
	fpsCombo.SetModel([]string{"30", "60"})
	if in.FPS == 60 {
		fpsCombo.SetCurrentIndex(1)
	} else {
		fpsCombo.SetCurrentIndex(0)
	}

	modeRow, _ := walk.NewComposite(disp)
	modeRow.SetLayout(walk.NewHBoxLayout())
	modeLabel, _ := walk.NewLabel(modeRow)
	modeLabel.SetText(i18n.T("settings.qualityMode"))
	_ = modeLabel.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
	modeCombo, _ := walk.NewComboBox(modeRow)
	modes := []string{"clear", "balanced", "smooth"}
	modeNames := []string{
		i18n.T("settings.quality.clear"),
		i18n.T("settings.quality.balanced"),
		i18n.T("settings.quality.smooth"),
	}
	modeCombo.SetModel(modeNames)
	modeIdx := 1
	for i, m := range modes {
		if m == in.QualityMode {
			modeIdx = i
		}
	}
	modeCombo.SetCurrentIndex(modeIdx)

	qualityEdit := fieldRow(disp, i18n.T("settings.quality"))
	qualityEdit.SetText(strconv.Itoa(in.Quality))

	audioChk, _ := walk.NewCheckBox(disp)
	audioChk.SetText(i18n.T("settings.audio"))
	audioChk.SetChecked(in.AudioEnabled)

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	okBtn, _ := walk.NewPushButton(btnRow)
	okBtn.SetText(i18n.T("common.ok"))
	cancelBtn, _ := walk.NewPushButton(btnRow)
	cancelBtn.SetText(i18n.T("common.cancel"))
	dlg.SetDefaultButton(okBtn)
	dlg.SetCancelButton(cancelBtn)

	out := in
	confirmed := false
	cancelBtn.Clicked().Attach(func() { dlg.Cancel() })
	okBtn.Clicked().Attach(func() {
		listenPort, e1 := strconv.Atoi(strings.TrimSpace(listenEdit.Text()))
		dataPort, e2 := strconv.Atoi(strings.TrimSpace(dataEdit.Text()))
		probe, e3 := strconv.Atoi(strings.TrimSpace(probeEdit.Text()))
		quality, e4 := strconv.Atoi(strings.TrimSpace(qualityEdit.Text()))
		switch {
		case e1 != nil || e2 != nil || listenPort < 1 || listenPort > 65535 || dataPort < 1 || dataPort > 65535:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.port"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e3 != nil || probe < 3 || probe > 600:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.interval"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e4 != nil || quality < 50 || quality > 95:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.quality"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		if i := langCombo.CurrentIndex(); i >= 0 && i < len(langs) {
			out.Language = langs[i]
		}
		out.ListenPort = listenPort
		out.DataPort = dataPort
		out.ProbeIntervalSec = probe
		if i := transportCombo.CurrentIndex(); i >= 0 && i < len(transports) {
			out.Transport = transports[i]
		}
		out.Quality = quality
		if fpsCombo.CurrentIndex() == 1 {
			out.FPS = 60
		} else {
			out.FPS = 30
		}
		if i := modeCombo.CurrentIndex(); i >= 0 && i < len(modes) {
			out.QualityMode = modes[i]
		}
		out.SaveCredential = saveChk.Checked()
		out.AutoCleanup = cleanChk.Checked()
		out.AudioEnabled = audioChk.Checked()
		if i := themeCombo.CurrentIndex(); i >= 0 && i < len(themeModes) {
			out.Theme = themeModes[i]
		}
		confirmed = true
		dlg.Accept()
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	return out, confirmed
}

// showSessionSettings 远程会话内的视频设置：分辨率 / 视频质量 / 采集帧率 / 视频偏好。
func showSessionSettings(owner walk.Form, in store.Settings) (store.Settings, bool) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return in, false
	}
	dlg.SetTitle(i18n.T("session.settings.title"))
	dlg.SetSize(walk.Size{Width: 420, Height: 300})
	dlg.SetLayout(walk.NewVBoxLayout())

	video, _ := walk.NewGroupBox(dlg)
	video.SetTitle(i18n.T("session.settings.video"))
	video.SetLayout(walk.NewVBoxLayout())

	comboRow := func(label string) *walk.ComboBox {
		row, _ := walk.NewComposite(video)
		row.SetLayout(walk.NewHBoxLayout())
		lbl, _ := walk.NewLabel(row)
		lbl.SetText(label)
		_ = lbl.SetMinMaxSize(walk.Size{Width: 100}, walk.Size{Width: 100})
		combo, _ := walk.NewComboBox(row)
		return combo
	}

	// 分辨率：受控端按等比缩放到不超过所选尺寸，不会放大。
	resValues := []string{"native", "1920x1080", "1280x720", "1024x768"}
	resCombo := comboRow(i18n.T("session.settings.resolution"))
	resCombo.SetModel([]string{
		i18n.T("session.settings.res.native"),
		"1920×1080",
		"1280×720",
		"1024×768",
	})
	resIdx := 0
	for i, v := range resValues {
		if v == in.Resolution {
			resIdx = i
		}
	}
	resCombo.SetCurrentIndex(resIdx)

	// 视频质量：映射到基础 JPEG 质量，视频偏好会在此基础上限幅。
	qualities := []int{70, 85, 92}
	qualityCombo := comboRow(i18n.T("session.settings.quality"))
	qualityCombo.SetModel([]string{
		i18n.T("session.settings.quality.low"),
		i18n.T("session.settings.quality.medium"),
		i18n.T("session.settings.quality.high"),
	})
	qualityIdx := 0
	switch {
	case in.Quality >= 90:
		qualityIdx = 2
	case in.Quality >= 80:
		qualityIdx = 1
	}
	qualityCombo.SetCurrentIndex(qualityIdx)

	fpsCombo := comboRow(i18n.T("session.settings.fps"))
	fpsCombo.SetModel([]string{"30 fps", "60 fps"})
	if in.FPS == 60 {
		fpsCombo.SetCurrentIndex(1)
	} else {
		fpsCombo.SetCurrentIndex(0)
	}

	prefs := []string{"smooth", "balanced", "clear"}
	prefCombo := comboRow(i18n.T("session.settings.preference"))
	prefCombo.SetModel([]string{
		i18n.T("session.settings.pref.smooth"),
		i18n.T("session.settings.pref.balanced"),
		i18n.T("session.settings.pref.clear"),
	})
	prefIdx := 1
	for i, p := range prefs {
		if p == in.QualityMode {
			prefIdx = i
		}
	}
	prefCombo.SetCurrentIndex(prefIdx)

	// 说明放在分辨率下拉框的提示里，避免长文本在窄对话框中截断。
	resCombo.SetToolTipText(i18n.T("session.settings.tip"))

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	okBtn, _ := walk.NewPushButton(btnRow)
	okBtn.SetText(i18n.T("common.ok"))
	cancelBtn, _ := walk.NewPushButton(btnRow)
	cancelBtn.SetText(i18n.T("common.cancel"))
	dlg.SetDefaultButton(okBtn)
	dlg.SetCancelButton(cancelBtn)

	out := in
	confirmed := false
	cancelBtn.Clicked().Attach(func() { dlg.Cancel() })
	okBtn.Clicked().Attach(func() {
		if i := resCombo.CurrentIndex(); i >= 0 && i < len(resValues) {
			out.Resolution = resValues[i]
		}
		if i := qualityCombo.CurrentIndex(); i >= 0 && i < len(qualities) {
			out.Quality = qualities[i]
		}
		if fpsCombo.CurrentIndex() == 1 {
			out.FPS = 60
		} else {
			out.FPS = 30
		}
		if i := prefCombo.CurrentIndex(); i >= 0 && i < len(prefs) {
			out.QualityMode = prefs[i]
		}
		confirmed = true
		dlg.Accept()
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	return out, confirmed
}

// formatDetails 把会话快照格式化为详情文本。
func formatDetails(d session.Details) string {
	res := "-"
	if d.Width > 0 && d.Height > 0 {
		res = fmt.Sprintf("%dx%d", d.Width, d.Height)
	}
	protoText := strings.ToUpper(d.Protocol)
	if d.Mode == "auto" {
		protoText = "AUTO / " + protoText
	}
	lines := []string{
		i18n.T("details.host") + ": " + d.Hostname,
		i18n.T("details.os") + ": " + d.OS,
		i18n.T("details.addr") + ": " + d.RemoteAddr,
		i18n.T("details.protocol") + ": " + protoText,
		i18n.T("details.resolution") + ": " + res,
		fmt.Sprintf("%s: %.1f", i18n.T("details.fps"), d.FPS),
		fmt.Sprintf("%s: %.0f KB/s", i18n.T("details.kbps"), d.KBps),
		fmt.Sprintf("%s: %.1f ms", i18n.T("details.encode"), d.EncodeMS),
		fmt.Sprintf("%s: %.1f ms", i18n.T("details.rtt"), d.RTTMS),
		i18n.T("details.duration") + ": " + d.Duration.Truncate(time.Second).String(),
		i18n.T("details.agent") + ": " + d.Agent,
		fmt.Sprintf("%s: v%d", i18n.T("details.proto"), proto.ProtocolVersion),
	}
	return strings.Join(lines, "\r\n")
}

// showDetails 连接详情，每秒自动刷新一次；关闭对话框后停止刷新。
func showDetails(owner walk.Form, get func() session.Details) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.T("details.title"))
	dlg.SetSize(walk.Size{Width: 460, Height: 420})
	dlg.SetLayout(walk.NewVBoxLayout())

	text, _ := walk.NewTextEdit(dlg)
	text.SetReadOnly(true)
	text.SetText(formatDetails(get()))

	done := make(chan struct{})
	var closed atomic.Bool
	dlg.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		closed.Store(true)
		close(done)
	})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				d := formatDetails(get())
				dlg.Synchronize(func() {
					if closed.Load() || dlg.IsDisposed() {
						return
					}
					text.SetText(d)
				})
			}
		}
	}()

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	closeBtn, _ := walk.NewPushButton(btnRow)
	closeBtn.SetText(i18n.T("common.close"))
	closeBtn.Clicked().Attach(func() { dlg.Accept() })
	dlg.SetDefaultButton(closeBtn)
	dlg.SetCancelButton(closeBtn)
	themeAll(dlg, activePalette)
	dlg.Run()
}

// humanBytes 人类可读字节数。
func humanBytes(n int64) string { return filectl.HumanBytes(n) }

// showManualDialog 自动推送失败时的兜底窗口：只给出内网下载地址（agent 已
// 内置本次会话参数，目标机下载后双击即可连接）。
func showManualDialog(a *App, owner walk.Form, errText, url string) {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.T("connect.manual.title"))
	dlg.SetSize(walk.Size{Width: 700, Height: 470})
	dlg.SetLayout(walk.NewVBoxLayout())

	tip, _ := walk.NewLabel(dlg)
	tip.SetText(i18n.T("connect.manual.tip"))

	reason, _ := walk.NewTextEdit(dlg)
	reason.SetReadOnly(true)
	reason.SetText(errText)
	_ = reason.SetMinMaxSize(walk.Size{Width: 620, Height: 150}, walk.Size{Width: 620, Height: 150})

	if url != "" {
		copyRow(dlg, i18n.T("connect.manual.url"), url)
	}

	hint, _ := walk.NewLabel(dlg)
	hint.SetText(i18n.T("connect.manual.hint"))
	hint.SetTextColor(activePalette.Dim)

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	closeBtn, _ := walk.NewPushButton(btnRow)
	closeBtn.SetText(i18n.T("common.close"))
	closeBtn.Clicked().Attach(func() { dlg.Accept() })
	dlg.SetDefaultButton(closeBtn)
	dlg.SetCancelButton(closeBtn)
	dlg.Starting().Attach(func() {
		// 让只读错误框不要一打开就全选高亮。
		time.AfterFunc(120*time.Millisecond, func() {
			if dlg.IsDisposed() {
				return
			}
			dlg.Synchronize(func() { closeBtn.SetFocus() })
		})
	})
	// 内容较长时布局会把对话框压扁，显式锁定尺寸。
	dlg.SetMinMaxSize(walk.Size{Width: 700, Height: 470}, walk.Size{Width: 700, Height: 470})

	themeAll(dlg, activePalette)
	a.manualDlg = dlg
	dlg.Run()
	a.manualDlg = nil
}

// closeManualDialog 连接成功后自动关闭推送失败兜底对话框（UI 线程调用）。
func (a *App) closeManualDialog() {
	if a.manualDlg != nil {
		a.manualDlg.Accept()
		a.manualDlg = nil
	}
}

// copyRow 创建「标签 + 只读文本 + 复制按钮」一行，返回文本输入框。
func copyRow(parent walk.Container, label, value string) *walk.LineEdit {
	row, _ := walk.NewComposite(parent)
	row.SetLayout(walk.NewHBoxLayout())
	lbl, _ := walk.NewLabel(row)
	lbl.SetText(label)
	_ = lbl.SetMinMaxSize(walk.Size{Width: 90}, walk.Size{Width: 90})
	edit, _ := walk.NewLineEdit(row)
	edit.SetText(value)
	edit.SetReadOnly(true)
	_ = edit.SetMinMaxSize(walk.Size{Width: 200}, walk.Size{Width: 460})
	btn, _ := walk.NewPushButton(row)
	btn.SetText(i18n.T("connect.manual.copy"))
	btn.Clicked().Attach(func() {
		if clipboard.WriteText(value) != nil {
			return
		}
		btn.SetText(i18n.T("connect.manual.copied"))
		time.AfterFunc(1500*time.Millisecond, func() {
			if btn.IsDisposed() {
				return
			}
			btn.Synchronize(func() { btn.SetText(i18n.T("connect.manual.copy")) })
		})
	})
	return edit
}
