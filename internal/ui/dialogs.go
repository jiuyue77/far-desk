//go:build windows

package ui

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/agent"
	"fardesk/internal/clipboard"
	"fardesk/internal/devmgr"
	"fardesk/internal/filectl"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/session"
	"fardesk/internal/store"
	"fardesk/internal/view"
)

// newDialogScaffold 创建带统一留白与间距的固定尺寸对话框。
func newDialogScaffold(owner walk.Form, title string, width, height int) (*walk.Dialog, *walk.BoxLayout) {
	return newDialogScaffoldForm(owner, title, width, height, false)
}

// newDialogScaffoldResizable 创建可调整大小的对话框，供文件面板与历史列表使用。
func newDialogScaffoldResizable(owner walk.Form, title string, width, height int) (*walk.Dialog, *walk.BoxLayout) {
	return newDialogScaffoldForm(owner, title, width, height, true)
}

func newDialogScaffoldForm(owner walk.Form, title string, width, height int, resizable bool) (*walk.Dialog, *walk.BoxLayout) {
	var dlg *walk.Dialog
	var err error
	if resizable {
		dlg, err = walk.NewDialog(owner)
	} else {
		dlg, err = walk.NewDialogWithFixedSize(owner)
	}
	if err != nil {
		return nil, nil
	}
	dlg.SetTitle(title)
	// 小屏/高缩放下把期望尺寸收缩到工作区内，避免对话框底部超出屏幕。
	width, height = fitDialogSize(dlg, width, height)
	// Walk 的 Dialog.Show 会用内容最小尺寸覆盖 SetSize，因此通过最小尺寸约束对话框大小。
	_ = dlg.SetMinMaxSize(walk.Size{Width: width, Height: height}, walk.Size{})
	vb := walk.NewVBoxLayout()
	vb.SetMargins(walk.Margins{HNear: 20, VNear: 14, HFar: 20, VFar: 14})
	vb.SetSpacing(10)
	dlg.SetLayout(vb)
	return dlg, vb
}

// sectionCard 创建现代化卡片分区：强调竖条 + 标题 + 分隔线 + 内容区。
// 返回的容器可直接添加字段行；title 为空时不画标题与分隔线，
// 供只有一张卡片的对话框使用，避免与标题栏文字重复。
func sectionCard(parent walk.Container, title string) *walk.Composite {
	card, err := walk.NewComposite(parent)
	if err != nil {
		return nil
	}
	card.SetName("card")
	vb := walk.NewVBoxLayout()
	vb.SetMargins(walk.Margins{HNear: 14, VNear: 8, HFar: 14, VFar: 10})
	vb.SetSpacing(6)
	card.SetLayout(vb)
	if title == "" {
		return card
	}
	head, err := walk.NewComposite(card)
	if err != nil {
		return card
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(8)
	head.SetLayout(hb)
	if bar, err := walk.NewComposite(head); err == nil {
		bar.SetName("accent")
		bar.SetLayout(walk.NewHBoxLayout())
		_ = bar.SetMinMaxSize(walk.Size{Width: 3, Height: 16}, walk.Size{Width: 3, Height: 16})
	}
	if lbl, err := walk.NewLabel(head); err == nil {
		lbl.SetName("section")
		lbl.SetText(title)
		// 头部加入弹性空白后才会填满整行，蓝色竖条与标题才能贴左显示。
		if sp, err := walk.NewHSpacer(head); err == nil {
			_ = sp
		}
	}
	if line, err := walk.NewComposite(card); err == nil {
		line.SetName("divider")
		line.SetLayout(walk.NewHBoxLayout())
		_ = line.SetMinMaxSize(walk.Size{Height: 1}, walk.Size{Height: 1})
	}
	return card
}

// fieldStack 创建「标题在上、控件在下」的字段单元，控件由调用方创建在返回容器内。
func fieldStack(parent walk.Container, caption string) *walk.Composite {
	cell, err := walk.NewComposite(parent)
	if err != nil {
		return nil
	}
	vb := walk.NewVBoxLayout()
	vb.SetMargins(walk.Margins{})
	vb.SetSpacing(2)
	cell.SetLayout(vb)
	if lbl, err := walk.NewLabel(cell); err == nil {
		lbl.SetName("dim")
		lbl.SetText(caption)
		// 标签不参与列宽计算，避免两列因标题文字长短不同而错位。
		_ = lbl.SetMinMaxSize(walk.Size{Width: 1}, walk.Size{})
	}
	return cell
}

// dimParagraph 添加按像素宽度预先折行的说明文字。
// Walk 的 Label 不自动换行，长文案会把固定尺寸对话框撑宽，这里按可用宽度切行。
func dimParagraph(parent walk.Container, text string, width int) *walk.Composite {
	box, err := walk.NewComposite(parent)
	if err != nil {
		return nil
	}
	vb := walk.NewVBoxLayout()
	vb.SetMargins(walk.Margins{})
	vb.SetSpacing(0)
	box.SetLayout(vb)
	// 固定整段宽度：VBox 默认把不伸展的子项水平居中，
	// 各行文字长度不同时左边界会参差不齐。
	_ = box.SetMinMaxSize(walk.Size{Width: width}, walk.Size{Width: width})
	size := fontBody * parent.DPI() / 96
	for _, line := range wrapLines(text, width, size) {
		lbl, lerr := walk.NewLabel(box)
		if lerr != nil {
			break
		}
		lbl.SetName("dim")
		lbl.SetText(line)
		// 行宽固定为整段宽度，避免 VBox 把较短的行水平居中导致左边界参差。
		_ = lbl.SetMinMaxSize(walk.Size{Width: width}, walk.Size{Width: width})
	}
	return box
}

// wrapLines 按像素宽度折行：逐行二分测量，英文尽量在空格处断开。
func wrapLines(text string, width, size int) []string {
	if width <= 0 {
		return []string{text}
	}
	hdc := windows.Handle(win.GetDC(0))
	if hdc == 0 {
		return []string{text}
	}
	defer win.ReleaseDC(0, win.HDC(hdc))
	fits := func(s string) bool { return view.TextWidth(hdc, size, s) <= width }

	var out []string
	for _, para := range strings.Split(text, "\n") {
		rest := []rune(para)
		if len(rest) == 0 {
			out = append(out, "")
			continue
		}
		for len(rest) > 0 {
			if fits(string(rest)) {
				out = append(out, string(rest))
				break
			}
			lo, hi := 1, len(rest)
			for lo < hi {
				mid := (lo + hi + 1) / 2
				if fits(string(rest[:mid])) {
					lo = mid
				} else {
					hi = mid - 1
				}
			}
			if lo <= 0 {
				lo = 1
			}
			// 英文单词不从中间断开：回退到最近的空格。
			if lo < len(rest) && isWordRune(rest[lo]) && isWordRune(rest[lo-1]) {
				cut := lo
				for cut > 0 && isWordRune(rest[cut-1]) {
					cut--
				}
				if cut > 0 {
					lo = cut
				}
			}
			// 中文避头标点：句号、逗号等不放到行首，宁可让本行多占一个字符。
			if lo < len(rest) && strings.ContainsRune("。，、；：！？）】》」』”’…", rest[lo]) {
				lo++
			}
			out = append(out, strings.TrimRight(string(rest[:lo]), " "))
			rest = rest[lo:]
			for len(rest) > 0 && rest[0] == ' ' {
				rest = rest[1:]
			}
		}
	}
	return out
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// fieldPair 创建一行两列的字段区，两列等宽。
func fieldPair(parent walk.Container, cap1, cap2 string) (*walk.Composite, *walk.Composite) {
	row, err := walk.NewComposite(parent)
	if err != nil {
		return nil, nil
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(16)
	row.SetLayout(hb)
	left := fieldStack(row, cap1)
	right := fieldStack(row, cap2)
	_ = hb.SetStretchFactor(left, 1)
	_ = hb.SetStretchFactor(right, 1)
	return left, right
}

// bindDialogKeys 让自绘按钮支持回车确认与 ESC 取消。
// Walk 在 IsDialogMessage 之前处理 ShortcutActions，因此不依赖原生默认按钮。
func bindDialogKeys(dlg *walk.Dialog, onOK, onCancel func()) {
	add := func(key walk.Key, fn func()) {
		if fn == nil {
			return
		}
		act := walk.NewAction()
		if err := act.SetShortcut(walk.Shortcut{Key: key}); err != nil {
			return
		}
		act.Triggered().Attach(fn)
		_ = dlg.ShortcutActions().Add(act)
	}
	add(walk.KeyReturn, onOK)
	add(walk.KeyEscape, onCancel)
}

// dialogButtons 添加底部「取消 + 确定」按钮行。
func dialogButtons(dlg *walk.Dialog, okText, cancelText string, onOK func()) {
	row, err := walk.NewComposite(dlg)
	if err != nil {
		return
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	// 底栏固定高度：窗口拉高或内容区收缩时按钮不被纵向拉伸。
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(row)
	// Windows 习惯：确定在左、取消在右。
	var okBtn *flatButton
	if okText != "" {
		okBtn, _ = newFlatButtonSized(row, okText, true, 96, 36, onOK)
	}
	if cancelText != "" {
		_, _ = newFlatButtonSized(row, cancelText, false, 96, 36, func() { dlg.Cancel() })
	}
	if okBtn != nil {
		_ = okBtn.SetFocus()
	}
	bindDialogKeys(dlg, onOK, func() { dlg.Cancel() })
}

// dialogCloseRow 添加只有关闭按钮的底栏，返回按钮以便设置初始焦点。
func dialogCloseRow(dlg *walk.Dialog, text string, onClose func()) *flatButton {
	row, err := walk.NewComposite(dlg)
	if err != nil {
		return nil
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(row)
	btn, _ := newFlatButtonSized(row, text, false, 96, 36, onClose)
	bindDialogKeys(dlg, onClose, onClose)
	return btn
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

// deviceDialogResult 设备对话框的返回值。
type deviceDialogResult struct {
	Device          devmgr.Device
	Password        string
	PasswordChanged bool
	ConnectKey      string
	ConnectChanged  bool
	Confirmed       bool
}

// showDeviceDialog 添加/编辑设备。savedPassword 为已保存的管理员密码，
// 编辑时回显为掩码，便于用「显示」按钮核对，不必重新输入。
func showDeviceDialog(owner walk.Form, lib devmgr.Library, dev devmgr.Device, isNew bool, savedPassword string) deviceDialogResult {
	res := deviceDialogResult{Device: dev}
	titleKey := "device.add.title"
	if !isNew {
		titleKey = "device.edit.title"
	}
	dlg, _ := newDialogScaffold(owner, i18n.T(titleKey), 460, 550)
	if dlg == nil {
		return res
	}
	card := sectionCard(dlg, "")

	nameCell, ipCell := fieldPair(card, i18n.T("device.field.name"), i18n.T("device.field.ip"))
	nameEdit, _ := newFieldEdit(nameCell)
	nameEdit.SetText(dev.Name)
	nameEdit.SetToolTipText(i18n.T("device.name.auto"))
	ipEdit, _ := newFieldEdit(ipCell)
	ipEdit.SetText(dev.IP)

	userCell, passCell := fieldPair(card, i18n.T("device.field.user"), i18n.T("device.field.password"))
	userEdit, _ := newFieldEdit(userCell)
	userEdit.SetText(dev.AdminUser)
	if userEdit.Text() == "" {
		userEdit.SetText("Administrator")
	}
	passEdit, _ := newFieldEdit(passCell)
	passEdit.SetPasswordMode(true)
	if savedPassword != "" {
		passEdit.SetText(savedPassword)
	}

	groupCell, noteCell := fieldPair(card, i18n.T("device.field.group"), i18n.T("device.field.note"))
	groupCombo, _ := newFlatSelect(groupCell, nil, 0, nil)
	names, ids := groupNames(lib)
	groupCombo.SetItems(names)
	groupIdx := 0
	for i, id := range ids {
		if id == dev.GroupID {
			groupIdx = i
		}
	}
	groupCombo.SetCurrentIndex(groupIdx)
	noteEdit, _ := newFieldEdit(noteCell)
	noteEdit.SetText(dev.Note)

	keyCell, portCell := fieldPair(card, i18n.T("device.field.connectKey"), i18n.T("device.field.ctrlPort"))
	keyEdit, _ := newFieldEdit(keyCell)
	keyEdit.SetText(dev.ConnectKey)
	_ = keyEdit.SetToolTipText(i18n.T("device.field.connectKey.tip"))
	portEdit, _ := newFieldEdit(portCell)
	port := dev.CtrlPort
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	portEdit.SetText(strconv.Itoa(port))

	// 连接方式：自研（配对码/自动安装）或 Windows 远程桌面（外部 mstsc）。
	modeCombo, _ := newFlatSelect(fieldStack(card, i18n.T("device.field.connMode")), nil, 0, nil)
	modeCombo.SetItems([]string{i18n.T("device.connMode.self"), i18n.T("device.connMode.rdp")})
	modeIdx := 0
	if dev.ConnMode == devmgr.ModeRDP {
		modeIdx = 1
	}
	modeCombo.SetCurrentIndex(modeIdx)
	homeEdition := devmgr.IsHomeEdition(dev.Edition)
	modeNote, _ := walk.NewLabel(card)
	modeNote.SetName("dim")
	if homeEdition {
		modeNote.SetText(i18n.T("device.edition.home", "edition", dev.Edition))
	} else {
		modeNote.SetText(i18n.T("device.connMode.tip"))
	}
	// 校验错误就地显示在表单内，避免弹窗打断输入。
	errLabel, _ := walk.NewLabel(card)
	if errLabel != nil {
		errLabel.SetName("error")
		errLabel.SetVisible(false)
		_ = errLabel.SetMinMaxSize(walk.Size{Height: 30}, walk.Size{})
	}
	showErr := func(msg string) {
		if errLabel != nil {
			errLabel.SetText(msg)
			errLabel.SetVisible(true)
		}
	}
	ipEdit.TextChanged().Attach(func() {
		if errLabel != nil {
			errLabel.SetVisible(false)
		}
	})

	codeEdit, _ := newFieldEdit(fieldStack(card, i18n.T("device.field.code")))
	codeUnset := dev.DeviceCode == ""
	codeText := dev.DeviceCode
	if codeUnset {
		codeText = i18n.T("device.code.unset")
	}
	codeEdit.SetText(codeText)
	_ = codeEdit.SetReadOnly(true)
	codeTip := i18n.T("device.code.tip")
	// 最近一次连接前自检的结论与建议放进悬停提示，避免撑宽/撑高设备对话框。
	if summary := strings.TrimSpace(dev.LastCheckSummary); summary != "" {
		codeTip += "\n" + i18n.T("device.lastCheck", "summary", summary)
		if advice := strings.TrimSpace(dev.LastCheckAdvice); advice != "" {
			codeTip += "\n" + advice
		}
	}
	_ = codeEdit.SetToolTipText(codeTip)

	saveChk, _ := newFlatCheck(card, i18n.T("device.field.saveCredential"), dev.SaveCredential, 300, nil)
	showChk, _ := newFlatCheck(card, i18n.T("device.field.showPassword"), false, 300, func(on bool) {
		passEdit.SetPasswordMode(!on)
		passEdit.Invalidate()
	})
	if showChk != nil {
		_ = showChk.SetToolTipText(i18n.T("device.field.showPassword.tip"))
	}

	result := dev
	password := ""
	passwordChanged := false
	confirmed := false

	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
		ip := strings.TrimSpace(ipEdit.Text())
		if ip == "" {
			showErr(i18n.T("device.err.ip"))
			_ = ipEdit.SetFocus()
			return
		}
		if errLabel != nil {
			errLabel.SetVisible(false)
		}
		result.Name = strings.TrimSpace(nameEdit.Text())
		result.IP = ip
		result.AdminUser = strings.TrimSpace(userEdit.Text())
		result.Note = strings.TrimSpace(noteEdit.Text())
		result.SaveCredential = saveChk.Checked()
		if idx := groupCombo.CurrentIndex(); idx >= 0 && idx < len(ids) {
			result.GroupID = ids[idx]
		}
		result.CtrlPort, _ = strconv.Atoi(strings.TrimSpace(portEdit.Text()))
		if result.CtrlPort <= 0 || result.CtrlPort > 65535 {
			result.CtrlPort = proto.DefaultControlPort
		}
		if modeCombo.CurrentIndex() == 1 {
			// 家庭版没有远程桌面服务端：直接拒绝并提示改用自研方式。
			if homeEdition {
				showErr(i18n.T("device.err.homeRDP"))
				return
			}
			result.ConnMode = devmgr.ModeRDP
		} else {
			result.ConnMode = devmgr.ModeDirect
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
	// 主题会统一重置输入框文字色：未获取到设备码时改回次要色，与真实设备码区分。
	if codeUnset {
		codeEdit.SetTextColor(activePalette.Dim)
	}
	dlg.Run()
	res.Device = result
	res.Password = password
	res.PasswordChanged = passwordChanged
	res.ConnectKey = strings.ToUpper(strings.TrimSpace(keyEdit.Text()))
	res.ConnectChanged = res.ConnectKey != dev.ConnectKey
	res.Confirmed = confirmed
	return res
}

// pairDialogResult 配对码添加设备的返回值。
type pairDialogResult struct {
	Device    devmgr.Device
	PairKey   string
	Confirmed bool
}

// showPairDialog 通过配对码添加设备：设备码 + 配对密码 + 局域网地址。
// 这是方式一（自研远控）的主入口，连接只用配对密码鉴权，不需要管理员账号。
func showPairDialog(owner walk.Form, defaultPort int) pairDialogResult {
	res := pairDialogResult{}
	dlg, _ := newDialogScaffold(owner, i18n.T("pair.title"), 520, 450)
	if dlg == nil {
		return res
	}
	// 提示文案较长，按对话框可用宽度折行，避免把 520 宽的对话框撑开。
	dimParagraph(dlg, i18n.T("pair.hint"), 480)

	card := sectionCard(dlg, "")
	nameCell, codeCell := fieldPair(card, i18n.T("pair.field.name"), i18n.T("pair.field.code"))
	nameEdit, _ := newFieldEdit(nameCell)
	nameEdit.SetToolTipText(i18n.T("pair.name.tip"))
	codeEdit, _ := newFieldEdit(codeCell)
	codeEdit.SetToolTipText(i18n.T("pair.code.tip"))

	ipCell, portCell := fieldPair(card, i18n.T("pair.field.ip"), i18n.T("pair.field.port"))
	ipEdit, _ := newFieldEdit(ipCell)
	portEdit, _ := newFieldEdit(portCell)
	if defaultPort <= 0 || defaultPort > 65535 {
		defaultPort = proto.DefaultControlPort
	}
	portEdit.SetText(strconv.Itoa(defaultPort))

	keyEdit, _ := newFieldEdit(fieldStack(card, i18n.T("pair.field.key")))
	_ = keyEdit.SetToolTipText(i18n.T("pair.key.tip"))

	dimParagraph(dlg, i18n.T("pair.key.tip"), 480)
	dimParagraph(dlg, i18n.T("pair.nat.tip"), 480)

	confirmed := false
	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
		ip := strings.TrimSpace(ipEdit.Text())
		if ip == "" {
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("pair.err.ip"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		key, valid := agent.NormalizePairKey(keyEdit.Text())
		if !valid {
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("pair.err.key"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		port, _ := strconv.Atoi(strings.TrimSpace(portEdit.Text()))
		if port <= 0 || port > 65535 {
			port = proto.DefaultControlPort
		}
		code := strings.ToUpper(strings.TrimSpace(codeEdit.Text()))
		name := strings.TrimSpace(nameEdit.Text())
		if name == "" {
			name = code
		}
		res.Device = devmgr.Device{
			Name:       name,
			IP:         ip,
			DeviceCode: code,
			CtrlPort:   port,
			ConnMode:   devmgr.ModeDirect,
		}
		res.PairKey = key
		confirmed = true
		dlg.Accept()
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	res.Confirmed = confirmed
	return res
}

// showLocalDialog 本机无人值守设置：设备码、配对密码、控制端口与开机自启开关。
func showLocalDialog(owner walk.Form, st agent.UnattendedStatus) (enabled bool, pairKey string, port int, ok bool) {
	enabled, pairKey, port = st.Enabled, st.PairKey, st.Port
	dlg, _ := newDialogScaffold(owner, i18n.T("local.title"), 560, 420)
	if dlg == nil {
		return enabled, pairKey, port, false
	}
	card := sectionCard(dlg, "")
	// 三行统一为「标题在上、字段吃满、右侧固定宽度操作位」。
	// 上一版设备码用行内标签、其余用上方标题，且控制端口没有操作位，
	// 造成三行左右边界参差、随机生成下拉被挤窄。
	const actionWidth = 96
	fieldRow := func(cell walk.Container) (*walk.Composite, *walk.BoxLayout) {
		row, _ := walk.NewComposite(cell)
		hb := walk.NewHBoxLayout()
		hb.SetMargins(walk.Margins{})
		hb.SetSpacing(8)
		row.SetLayout(hb)
		return row, hb
	}
	stretchField := func(box *walk.BoxLayout, edit *walk.LineEdit) {
		if frame, ok := edit.Parent().(walk.Widget); ok {
			// 大伸展因子让字段吃掉整行剩余宽度；否则 HBox 会把剩余空间
			// 平均分给固定宽度的操作按钮，按钮封顶后剩余空间被居中留白。
			_ = box.SetStretchFactor(frame, 1000)
		}
	}

	// 设备码：只读 + 复制。
	codeRow, codeBox := fieldRow(fieldStack(card, i18n.T("local.code")))
	code := agent.DeviceCode()
	codeEdit, _ := newFieldEdit(codeRow)
	codeEdit.SetText(code)
	codeEdit.SetReadOnly(true)
	stretchField(codeBox, codeEdit)
	var copyBtn *flatButton
	copyBtn, _ = newFlatButtonSized(codeRow, i18n.T("connect.manual.copy"), false, actionWidth, 26, func() {
		if clipboard.WriteText(code) != nil {
			return
		}
		copyBtn.SetText(i18n.T("connect.manual.copied"))
		time.AfterFunc(1500*time.Millisecond, func() {
			if copyBtn.IsDisposed() {
				return
			}
			copyBtn.Synchronize(func() { copyBtn.SetText(i18n.T("connect.manual.copy")) })
		})
	})

	// 配对密码改用「随机生成 / 自定义」下拉：随机模式输入框只读并自动生成，
	// 自定义模式才允许手工输入，避免误改输入框导致已配对的主控端连不上。
	keyRow, keyBox := fieldRow(fieldStack(card, i18n.T("local.pairKey")))
	modeSel, _ := newFlatSelect(keyRow,
		[]string{i18n.T("local.pairKey.random"), i18n.T("local.pairKey.custom")}, 0, nil)
	_ = modeSel.SetMinMaxSize(walk.Size{Width: 120, Height: 26}, walk.Size{Width: 120, Height: 26})
	keyEdit, _ := newFieldEdit(keyRow)
	stretchField(keyBox, keyEdit)
	_ = keyEdit.SetToolTipText(i18n.T("local.pairKey.tip"))
	regenBtn, _ := newFlatButtonSized(keyRow, i18n.T("local.pairKey.regen"), false, actionWidth, 26, func() {
		keyEdit.SetText(agent.NewPairKey())
	})
	modeIdx := 1
	keyText := st.PairKey
	if keyText == "" {
		modeIdx = 0
		keyText = agent.NewPairKey()
	}
	modeSel.SetCurrentIndex(modeIdx)
	keyEdit.SetText(keyText)
	applyKeyMode := func(regenerate bool) {
		readOnly := modeSel.CurrentIndex() == 0
		if readOnly && regenerate {
			keyEdit.SetText(agent.NewPairKey())
		}
		_ = keyEdit.SetReadOnly(readOnly)
		// 只读状态切换后同步底色，与可编辑状态保持可辨认的差异。
		keyEdit.SetBackground(themeBrush(fieldBg(activePalette, readOnly)))
		if regenBtn != nil {
			regenBtn.SetActive(readOnly)
		}
	}
	modeSel.SetOnChange(func(int) { applyKeyMode(true) })
	applyKeyMode(false)

	// 控制端口：右侧用等宽占位，字段宽度与上方两行严格一致。
	portRow, portBox := fieldRow(fieldStack(card, i18n.T("local.port")))
	portEdit, _ := newFieldEdit(portRow)
	stretchField(portBox, portEdit)
	if sp, err := walk.NewHSpacer(portRow); err == nil {
		_ = sp.SetMinMaxSize(walk.Size{Width: actionWidth}, walk.Size{Width: actionWidth})
	}
	p := st.Port
	if p <= 0 || p > 65535 {
		p = proto.DefaultControlPort
	}
	portEdit.SetText(strconv.Itoa(p))

	enableChk, _ := newFlatCheck(card, i18n.T("local.enable"), st.Enabled, 380, nil)

	statusText := i18n.T("local.status.off")
	switch {
	case st.Enabled && st.Running:
		statusText = i18n.T("local.status.on", "port", strconv.Itoa(st.Port))
	case st.Enabled:
		statusText = i18n.T("local.status.pending", "port", strconv.Itoa(st.Port))
	}
	if lbl, err := walk.NewLabel(card); err == nil {
		lbl.SetName("dim")
		lbl.SetText(statusText)
	}
	// 长提示按对话框宽度预折行，避免单行把窗口撑宽。
	for _, key := range []string{"local.hint1", "local.hint2"} {
		dimParagraph(dlg, i18n.T(key), 500)
	}

	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
		key := strings.ToUpper(strings.TrimSpace(keyEdit.Text()))
		if enableChk.Checked() {
			if _, valid := agent.NormalizePairKey(key); !valid {
				walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("local.err.key"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
				return
			}
		}
		portNum, _ := strconv.Atoi(strings.TrimSpace(portEdit.Text()))
		if portNum <= 0 || portNum > 65535 {
			portNum = proto.DefaultControlPort
		}
		enabled, pairKey, port = enableChk.Checked(), key, portNum
		ok = true
		dlg.Accept()
	})

	themeAll(dlg, activePalette)
	dlg.Run()
	return enabled, pairKey, port, ok
}

// showGroupDialog 添加/重命名分组。
func showGroupDialog(owner walk.Form, title, name string, lib devmgr.Library, parentID string) (string, string, bool) {
	dlg, _ := newDialogScaffold(owner, title, 400, 230)
	if dlg == nil {
		return "", "", false
	}
	card := sectionCard(dlg, "")

	nameEdit, _ := newFieldEdit(fieldStack(card, i18n.T("group.field.name")))
	nameEdit.SetText(name)

	combo, _ := newFlatSelect(fieldStack(card, i18n.T("group.field.parent")), nil, 0, nil)
	names, ids := groupNames(lib)
	names[0] = i18n.T("group.root")
	combo.SetItems(names)
	idx := 0
	for i, id := range ids {
		if id == parentID {
			idx = i
		}
	}
	combo.SetCurrentIndex(idx)

	outName, outParent := "", ""
	confirmed := false
	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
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
	dlg, _ := newDialogScaffold(owner, i18n.T("connect.credentials.title"), 460, 260)
	if dlg == nil {
		return "", "", false
	}
	card := sectionCard(dlg, "")

	if hint, err := walk.NewLabel(card); err == nil {
		hint.SetName("dim")
		hint.SetText(i18n.T("connect.credentials.text", "ip", ip))
	}

	userCell, passCell := fieldPair(card, i18n.T("device.field.user"), i18n.T("device.field.password"))
	userEdit, _ := newFieldEdit(userCell)
	if user == "" {
		user = "Administrator"
	}
	userEdit.SetText(user)
	passEdit, _ := newFieldEdit(passCell)
	passEdit.SetPasswordMode(true)
	_ = passEdit.SetToolTipText(i18n.T("connect.emptyPasswordHint"))

	outUser, outPass := "", ""
	confirmed := false
	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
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
	dlg, vb := newDialogScaffoldResizable(owner, i18n.T("settings.title"), 600, 560)
	if dlg == nil {
		return in, false
	}
	// 分区放进标签页：上一版把所有分区堆在一条长滚动列里，对话框又窄又高，
	// 右侧滚动条挤压字段，底部「剪贴板」需要长距离滚动才能看到。
	tabNames := []string{
		i18n.T("settings.general"),
		i18n.T("settings.connection"),
		i18n.T("settings.display"),
		i18n.T("settings.clipboard"),
	}
	tabRow, err := walk.NewComposite(dlg)
	if err != nil {
		return in, false
	}
	tabBox := walk.NewHBoxLayout()
	tabBox.SetMargins(walk.Margins{})
	tabBox.SetSpacing(6)
	tabRow.SetLayout(tabBox)
	_ = tabRow.SetMinMaxSize(walk.Size{Height: 32}, walk.Size{Height: 32})

	// 四个分区卡片直接作为表单行，切换标签时只显示当前卡片。
	// 不额外套 GridLayout 页面容器：容器在隐藏页时最小高度会算成 0，
	// 导致页面拿到 0×0 尺寸、内容完全不显示。
	general := sectionCard(dlg, i18n.T("settings.general"))
	conn := sectionCard(dlg, i18n.T("settings.connection"))
	disp := sectionCard(dlg, i18n.T("settings.display"))
	clip := sectionCard(dlg, i18n.T("settings.clipboard"))

	var tabButtons []*flatButton
	showPage := func(index int) {
		for i, card := range []*walk.Composite{general, conn, disp, clip} {
			card.SetVisible(i == index)
			if i < len(tabButtons) {
				tabButtons[i].SetPrimary(i == index)
			}
		}
		dlg.RequestLayout()
	}
	for i, name := range tabNames {
		index := i
		btn, berr := newFlatButtonSized(tabRow, name, i == 0, 108, 32, func() { showPage(index) })
		if berr != nil {
			continue
		}
		tabButtons = append(tabButtons, btn)
	}
	// 标签后放弹性空白，避免标签被均分到整行。
	if sp, serr := walk.NewHSpacer(tabRow); serr == nil {
		_ = tabBox.SetStretchFactor(sp, 1)
	}
	showPage(0)
	// 卡片下方吸收多余高度，让按钮行始终贴在对话框底部。
	if sp, serr := walk.NewVSpacer(dlg); serr == nil {
		_ = vb.SetStretchFactor(sp, 1000)
	}

	// 通用
	langCell, themeCell := fieldPair(general, i18n.T("settings.language"), i18n.T("settings.theme"))
	langCombo, _ := newFlatSelect(langCell, nil, 0, nil)
	langs := i18n.Languages()
	display := make([]string, len(langs))
	langIdx := 0
	for i, l := range langs {
		display[i] = i18n.DisplayName(l)
		if l == in.Language {
			langIdx = i
		}
	}
	langCombo.SetItems(display)
	langCombo.SetCurrentIndex(langIdx)

	themeCombo, _ := newFlatSelect(themeCell, nil, 0, nil)
	themeCombo.SetItems(settingsThemeNames())
	themeCombo.SetCurrentIndex(themeModeIndex(in.Theme))

	saveChk, _ := newFlatCheck(general, i18n.T("settings.saveCredential"), in.SaveCredential, 380, nil)
	cleanChk, _ := newFlatCheck(general, i18n.T("settings.autoCleanup"), in.AutoCleanup, 380, nil)

	// 连接
	listenCell, dataCell := fieldPair(conn, i18n.T("settings.listenPort"), i18n.T("settings.dataPort"))
	listenEdit, _ := newFieldEdit(listenCell)
	listenEdit.SetText(strconv.Itoa(in.ListenPort))
	dataEdit, _ := newFieldEdit(dataCell)
	dataEdit.SetText(strconv.Itoa(in.DataPort))

	// 受控端下载服务端口：目标机用浏览器访问 http://IP:端口/d 获取程序。
	shareEdit, _ := newFieldEdit(fieldStack(conn, i18n.T("settings.sharePort")))
	shareEdit.SetText(strconv.Itoa(in.SharePort))
	shareEdit.SetToolTipText(i18n.T("settings.sharePort.tip"))

	probeCell, maxCell := fieldPair(conn, i18n.T("settings.probeInterval"), i18n.T("settings.maxSessions"))
	probeEdit, _ := newFieldEdit(probeCell)
	probeEdit.SetText(strconv.Itoa(in.ProbeIntervalSec))
	maxEdit, _ := newFieldEdit(maxCell)
	maxEdit.SetText(strconv.Itoa(in.MaxSessions))

	// 传输协议选项文字较长（如「自动（QUIC → UDP → TCP）」），独占整行避免被省略号截断。
	transportCombo, _ := newFlatSelect(fieldStack(conn, i18n.T("settings.transport")), nil, 0, nil)
	transports := []string{"tcp", "udp", "quic", "auto"}
	transportCombo.SetItems([]string{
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

	// 安全与传输：连接审批、受控端安装目录、传输限速、同名冲突策略。
	approvalChk, _ := newFlatCheck(conn, i18n.T("settings.approval"), in.ApprovalRequired, 380, nil)
	installEdit, _ := newFieldEdit(fieldStack(conn, i18n.T("settings.installDir")))
	installEdit.SetText(in.InstallDir)
	installEdit.SetToolTipText(i18n.T("settings.installDir.tip"))
	rateCell, conflictCell := fieldPair(conn, i18n.T("settings.rateLimit"), i18n.T("settings.conflict"))
	rateEdit, _ := newFieldEdit(rateCell)
	rateEdit.SetText(strconv.Itoa(in.RateKBps))
	rateEdit.SetToolTipText(i18n.T("settings.rateLimit.tip"))
	conflictCombo, _ := newFlatSelect(conflictCell, nil, 0, nil)
	conflicts := []string{"rename", "overwrite", "skip"}
	conflictCombo.SetItems([]string{
		i18n.T("settings.conflict.rename"),
		i18n.T("settings.conflict.overwrite"),
		i18n.T("settings.conflict.skip"),
	})
	conflictIdx := 0
	for i, v := range conflicts {
		if v == in.Conflict {
			conflictIdx = i
		}
	}
	conflictCombo.SetCurrentIndex(conflictIdx)

	// 显示
	fpsCell, modeCell := fieldPair(disp, i18n.T("settings.fps"), i18n.T("settings.qualityMode"))
	fpsCombo, _ := newFlatSelect(fpsCell, nil, 0, nil)
	fpsCombo.SetItems([]string{"30", "60"})
	if in.FPS == 60 {
		fpsCombo.SetCurrentIndex(1)
	} else {
		fpsCombo.SetCurrentIndex(0)
	}

	modeCombo, _ := newFlatSelect(modeCell, nil, 0, nil)
	modes := []string{"clear", "balanced", "smooth"}
	modeNames := []string{
		i18n.T("settings.quality.clear"),
		i18n.T("settings.quality.balanced"),
		i18n.T("settings.quality.smooth"),
	}
	modeCombo.SetItems(modeNames)
	modeIdx := 1
	for i, m := range modes {
		if m == in.QualityMode {
			modeIdx = i
		}
	}
	modeCombo.SetCurrentIndex(modeIdx)

	// 基础画质与视频编码同排，避免显示卡片多出一整行把声音开关挤出可视区。
	qualityCell, encoderCell := fieldPair(disp, i18n.T("settings.quality"), i18n.T("settings.encoder"))
	qualityEdit, _ := newFieldEdit(qualityCell)
	qualityEdit.SetText(strconv.Itoa(in.Quality))

	// 视频编码：自动优先硬件 H.264/H.265，失败逐级回退；JPEG 作为兼容性兜底。
	encoderValues := []string{"auto", "jpeg"}
	encoderCombo, _ := newFlatSelect(encoderCell, nil, 0, nil)
	encoderCombo.SetItems([]string{
		i18n.T("settings.encoder.auto"),
		i18n.T("settings.encoder.jpeg"),
	})
	encoderIdx := 0
	if in.EncoderMode == "jpeg" {
		encoderIdx = 1
	}
	encoderCombo.SetCurrentIndex(encoderIdx)
	encoderCombo.SetToolTipText(i18n.T("settings.encoder.tip"))

	audioChk, _ := newFlatCheck(disp, i18n.T("settings.audio"), in.AudioEnabled, 380, nil)

	// 剪贴板
	clipTextChk, _ := newFlatCheck(clip, i18n.T("settings.clipboard.text"), in.ClipTextEnabled, 380, nil)
	clipFilesChk, _ := newFlatCheck(clip, i18n.T("settings.clipboard.files"), in.ClipFilesEnabled, 380, nil)
	clipImageChk, _ := newFlatCheck(clip, i18n.T("settings.clipboard.image"), in.ClipImageEnabled, 380, nil)

	out := in
	confirmed := false
	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
		listenPort, e1 := strconv.Atoi(strings.TrimSpace(listenEdit.Text()))
		dataPort, e2 := strconv.Atoi(strings.TrimSpace(dataEdit.Text()))
		sharePort, e7 := strconv.Atoi(strings.TrimSpace(shareEdit.Text()))
		probe, e3 := strconv.Atoi(strings.TrimSpace(probeEdit.Text()))
		quality, e4 := strconv.Atoi(strings.TrimSpace(qualityEdit.Text()))
		maxSessions, e5 := strconv.Atoi(strings.TrimSpace(maxEdit.Text()))
		rate, e6 := strconv.Atoi(strings.TrimSpace(rateEdit.Text()))
		switch {
		case e1 != nil || e2 != nil || listenPort < 1 || listenPort > 65535 || dataPort < 1 || dataPort > 65535:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.port"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e7 != nil || sharePort < 1 || sharePort > 65535:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.sharePort"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case sharePort == listenPort || sharePort == dataPort:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.shareConflict"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e3 != nil || probe < 3 || probe > 600:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.interval"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e4 != nil || quality < 40 || quality > 95:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.quality"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e5 != nil || maxSessions < 1 || maxSessions > 8:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.sessions"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		case e6 != nil || rate < 0 || rate > 1<<20:
			walk.MsgBox(dlg, i18n.T("common.warning"), i18n.T("settings.err.rate"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
			return
		}
		if i := langCombo.CurrentIndex(); i >= 0 && i < len(langs) {
			out.Language = langs[i]
		}
		out.ListenPort = listenPort
		out.DataPort = dataPort
		out.SharePort = sharePort
		out.ProbeIntervalSec = probe
		if i := transportCombo.CurrentIndex(); i >= 0 && i < len(transports) {
			out.Transport = transports[i]
		}
		out.Quality = quality
		out.MaxSessions = maxSessions
		out.RateKBps = rate
		out.ApprovalRequired = approvalChk.Checked()
		out.InstallDir = store.NormalizeInstallDir(installEdit.Text())
		if i := conflictCombo.CurrentIndex(); i >= 0 && i < len(conflicts) {
			out.Conflict = conflicts[i]
		}
		if fpsCombo.CurrentIndex() == 1 {
			out.FPS = 60
		} else {
			out.FPS = 30
		}
		if i := modeCombo.CurrentIndex(); i >= 0 && i < len(modes) {
			out.QualityMode = modes[i]
		}
		if i := encoderCombo.CurrentIndex(); i >= 0 && i < len(encoderValues) {
			out.EncoderMode = encoderValues[i]
		}
		out.SaveCredential = saveChk.Checked()
		out.AutoCleanup = cleanChk.Checked()
		out.AudioEnabled = audioChk.Checked()
		out.ClipTextEnabled = clipTextChk.Checked()
		out.ClipFilesEnabled = clipFilesChk.Checked()
		out.ClipImageEnabled = clipImageChk.Checked()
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
	dlg, _ := newDialogScaffold(owner, i18n.T("session.settings.title"), 420, 470)
	if dlg == nil {
		return in, false
	}
	video := sectionCard(dlg, i18n.T("session.settings.video"))

	resCell, qualityCell := fieldPair(video, i18n.T("session.settings.resolution"), i18n.T("session.settings.quality"))
	// 分辨率：受控端按等比缩放到不超过所选尺寸，不会放大。
	resValues := []string{"native", "1920x1080", "1280x720", "1024x768"}
	resCombo, _ := newFlatSelect(resCell, nil, 0, nil)
	resCombo.SetItems([]string{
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
	qualityCombo, _ := newFlatSelect(qualityCell, nil, 0, nil)
	qualityCombo.SetItems([]string{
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

	fpsCell, prefCell := fieldPair(video, i18n.T("session.settings.fps"), i18n.T("session.settings.preference"))
	fpsCombo, _ := newFlatSelect(fpsCell, nil, 0, nil)
	fpsCombo.SetItems([]string{"30 fps", "60 fps"})
	if in.FPS == 60 {
		fpsCombo.SetCurrentIndex(1)
	} else {
		fpsCombo.SetCurrentIndex(0)
	}

	prefs := []string{"smooth", "balanced", "clear"}
	prefCombo, _ := newFlatSelect(prefCell, nil, 0, nil)
	prefCombo.SetItems([]string{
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

	// 权限矩阵：收回后 agent 端立即停止对应通道，并作为后续会话默认值。
	permCard := sectionCard(dlg, i18n.T("session.settings.permissions"))
	controlChk, _ := newFlatCheck(permCard, i18n.T("session.perm.control"),
		in.PermMask&proto.PermControl != 0, 380, nil)
	clipChk, _ := newFlatCheck(permCard, i18n.T("session.perm.clipboard"),
		in.PermMask&proto.PermClipboard != 0, 380, nil)
	filesChk, _ := newFlatCheck(permCard, i18n.T("session.perm.files"),
		in.PermMask&proto.PermFiles != 0, 380, nil)
	audioChk, _ := newFlatCheck(permCard, i18n.T("session.perm.audio"),
		in.PermMask&proto.PermAudio != 0, 380, nil)

	out := in
	confirmed := false
	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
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
		var mask uint32
		if controlChk.Checked() {
			mask |= proto.PermControl
		}
		if clipChk.Checked() {
			mask |= proto.PermClipboard
		}
		if filesChk.Checked() {
			mask |= proto.PermFiles
		}
		if audioChk.Checked() {
			mask |= proto.PermAudio
		}
		out.PermMask = mask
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
	}
	if d.DeviceCode != "" {
		lines = append(lines, i18n.T("details.code")+": "+d.DeviceCode)
	}
	lines = append(lines,
		i18n.T("details.os")+": "+d.OS,
		i18n.T("details.addr")+": "+d.RemoteAddr,
		i18n.T("details.protocol")+": "+protoText,
		i18n.T("details.resolution")+": "+res,
		fmt.Sprintf("%s: %.1f", i18n.T("details.fps"), d.FPS),
		fmt.Sprintf("%s: %.0f KB/s", i18n.T("details.kbps"), d.KBps),
		fmt.Sprintf("%s: %.1f", i18n.T("details.senderFps"), d.AgentFPS),
		fmt.Sprintf("%s: %.0f KB/s", i18n.T("details.senderKbps"), d.AgentKBps),
		i18n.T("details.captureMode")+": "+d.CaptureMode,
		fmt.Sprintf("%s: %.1f ms", i18n.T("details.capture"), d.CaptureMS),
		fmt.Sprintf("%s: %.1f ms", i18n.T("details.decode"), d.DecodeMS),
		fmt.Sprintf("%s: %.1f ms", i18n.T("details.encode"), d.EncodeMS),
		fmt.Sprintf("%s: %.1f ms", i18n.T("details.rtt"), d.RTTMS),
		i18n.T("details.duration")+": "+d.Duration.Truncate(time.Second).String(),
		i18n.T("details.agent")+": "+d.Agent,
		fmt.Sprintf("%s: v%d", i18n.T("details.proto"), proto.ProtocolVersion),
	)
	return strings.Join(lines, "\r\n")
}

// showDetails 连接详情，每秒自动刷新一次；关闭对话框后停止刷新。
func showDetails(owner walk.Form, get func() session.Details) {
	dlg, vb := newDialogScaffold(owner, i18n.T("details.title"), 460, 420)
	if dlg == nil {
		return
	}
	card := sectionCard(dlg, "")
	text, _ := walk.NewTextEdit(card)
	text.SetReadOnly(true)
	text.SetText(formatDetails(get()))
	_ = vb.SetStretchFactor(card, 1)
	if cvb, ok := card.Layout().(*walk.BoxLayout); ok {
		_ = cvb.SetStretchFactor(text, 1)
	}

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

	dialogCloseRow(dlg, i18n.T("common.close"), func() { dlg.Accept() })
	themeAll(dlg, activePalette)
	dlg.Run()
}

// humanBytes 人类可读字节数。
func humanBytes(n int64) string { return filectl.HumanBytes(n) }

// showManualDialog 自动推送失败或等待超时的兜底窗口：给出内网下载地址
// （下载版已内置本次会话参数，目标机下载后双击即可连接）。
func showManualDialog(s *sessionView, owner walk.Form, title, errText, url string) {
	dlg, _ := newDialogScaffold(owner, title, 700, 540)
	if dlg == nil {
		return
	}

	tip, _ := walk.NewLabel(dlg)
	tip.SetText(i18n.T("connect.manual.tip"))

	card := sectionCard(dlg, "")
	reason, _ := walk.NewTextEdit(card)
	reason.SetReadOnly(true)
	reason.SetText(errText)
	_ = reason.SetMinMaxSize(walk.Size{Width: 620, Height: 150}, walk.Size{Width: 620, Height: 150})

	if url != "" {
		copyRow(dlg, i18n.T("connect.manual.url"), url)
		copyRow(dlg, i18n.T("connect.manual.cmd"), downloadCommand(url))
	}

	hint, _ := walk.NewLabel(dlg)
	hint.SetName("dim")
	hint.SetText(i18n.T("connect.manual.hint"))

	var closeBtn *flatButton
	closeBtn = dialogCloseRow(dlg, i18n.T("common.close"), func() { dlg.Accept() })
	dlg.Starting().Attach(func() {
		// 让只读错误框不要一打开就全选高亮。
		time.AfterFunc(120*time.Millisecond, func() {
			if dlg.IsDisposed() || closeBtn == nil {
				return
			}
			dlg.Synchronize(func() { closeBtn.SetFocus() })
		})
	})
	// 内容较长时布局会把对话框压扁，显式锁定尺寸。
	dlg.SetMinMaxSize(walk.Size{Width: 700, Height: 540}, walk.Size{Width: 700, Height: 540})

	themeAll(dlg, activePalette)
	s.manualDlg = dlg
	dlg.Run()
	s.manualDlg = nil
}

// closeManualDialog 连接成功后自动关闭该会话的推送失败兜底对话框（UI 线程调用）。
func (a *App) closeManualDialog(s *sessionView) {
	if s != nil && s.manualDlg != nil {
		s.manualDlg.Accept()
		s.manualDlg = nil
	}
}

// downloadCommand 生成目标机可直接粘贴执行的一行命令：下载引导版并运行。
func downloadCommand(url string) string {
	return `powershell -NoProfile -Command "iwr ` + url +
		` -OutFile $env:TEMP\FarDesk.exe; Start-Process $env:TEMP\FarDesk.exe"`
}

// showDownloadDialog 显示受控端下载服务地址（多网卡时逐个列出）与快捷命令。
func showDownloadDialog(owner walk.Form, urls []string, port int) {
	dlg, _ := newDialogScaffold(owner, i18n.T("share.title"), 700, 420)
	if dlg == nil {
		return
	}
	tip, _ := walk.NewLabel(dlg)
	tip.SetText(i18n.T("share.tip", "port", strconv.Itoa(port)))

	card := sectionCard(dlg, "")
	if len(urls) == 0 {
		lbl, _ := walk.NewLabel(card)
		lbl.SetName("dim")
		lbl.SetText(i18n.T("share.noIP"))
	} else {
		for _, u := range urls {
			copyRow(card, i18n.T("share.url"), u)
		}
		copyRow(dlg, i18n.T("share.cmd"), downloadCommand(urls[0]))
	}

	hint, _ := walk.NewLabel(dlg)
	hint.SetName("dim")
	hint.SetText(i18n.T("share.hint"))

	dialogCloseRow(dlg, i18n.T("common.close"), func() { dlg.Accept() })
	themeAll(dlg, activePalette)
	dlg.Run()
}

// copyRow 创建「标签 + 只读文本 + 复制按钮」一行，返回文本输入框。
func copyRow(parent walk.Container, label, value string) *walk.LineEdit {
	row, _ := walk.NewComposite(parent)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	lbl, _ := walk.NewLabel(row)
	lbl.SetName("dim")
	lbl.SetText(label)
	_ = lbl.SetMinMaxSize(walk.Size{Width: 90}, walk.Size{Width: 90})
	edit, _ := newFieldEdit(row)
	edit.SetText(value)
	edit.SetReadOnly(true)
	_ = edit.SetMinMaxSize(walk.Size{Width: 200}, walk.Size{Width: 460})
	var btn *flatButton
	btn, _ = newFlatButtonSized(row, i18n.T("connect.manual.copy"), false, 84, 30, func() {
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
