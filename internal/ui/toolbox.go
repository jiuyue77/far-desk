//go:build windows

package ui

import (
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"fardesk/internal/i18n"
	"fardesk/internal/proto"
)

// toolboxTimeout 工具箱请求的等待上限：受控端命令最长 30 秒，服务启停还要
// 等待状态迁移，留出余量后仍未回结果就解除等待，避免界面一直停在“执行中”。
const toolboxTimeout = 45 * time.Second

// toolboxDialog 远程工具箱：终端、进程、服务、启动项、系统信息与电源操作。
// 同一时刻只允许一个请求在途，结果按到达顺序追加到输出区。
type toolboxDialog struct {
	app *App
	s   *sessionView
	dlg *walk.Dialog

	out    *walk.TextEdit
	status *walk.Label
	cats   []*flatButton
	panels []*walk.Composite

	termEdit *walk.LineEdit
	pidEdit  *walk.LineEdit
	svcEdit  *walk.LineEdit

	pending atomic.Bool
	closed  atomic.Bool
	loaded  map[string]bool
}

// openToolbox 打开当前会话的远程工具箱。
func (a *App) openToolbox() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	if !s.hasPerm(proto.PermControl) {
		a.setStatus(i18n.T("status.noPermission"))
		return
	}
	if !s.detailsSnapshot().Supports(proto.CapsTools, proto.SupportTools) {
		a.setStatus(i18n.T("toolbox.unsupported"))
		return
	}
	// 对话框是模态的，同一时刻只可能有一个工具箱。
	if a.toolbox != nil {
		return
	}
	t := &toolboxDialog{app: a, s: s, loaded: map[string]bool{}}
	if err := t.build(); err != nil {
		return
	}
	a.toolbox = t
	t.dlg.Run()
	t.closed.Store(true)
	t.pending.Store(false)
	a.toolbox = nil
}

func (t *toolboxDialog) build() error {
	dlg, vb := newDialogScaffoldResizable(t.app.sessWin,
		i18n.T("toolbox.title", "name", t.s.name()), 900, 620)
	if dlg == nil {
		return errors.New("创建工具箱窗口失败")
	}
	t.dlg = dlg

	// 分类按钮行：当前分类用强调色标记。
	catRow, err := walk.NewComposite(dlg)
	if err != nil {
		dlg.Dispose()
		return err
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(8)
	catRow.SetLayout(hb)
	_ = catRow.SetMinMaxSize(walk.Size{}, walk.Size{Height: 32})

	if t.status, err = walk.NewLabel(dlg); err != nil {
		dlg.Dispose()
		return err
	}
	t.status.SetName("dim")

	if t.out, err = walk.NewTextEditWithStyle(dlg, win.WS_VSCROLL); err != nil {
		dlg.Dispose()
		return err
	}
	_ = t.out.SetReadOnly(true)
	t.out.SetMaxLength(1 << 20)
	if font, ferr := walk.NewFont("Consolas", 9, 0); ferr == nil {
		t.out.SetFont(font)
	}
	_ = t.out.SetText(i18n.T("toolbox.hint"))
	_ = vb.SetStretchFactor(t.out, 1)

	// 操作行宿主：每个分类一行，只有当前分类的一行可见。
	host, err := walk.NewComposite(dlg)
	if err != nil {
		dlg.Dispose()
		return err
	}
	hostV := walk.NewVBoxLayout()
	hostV.SetMargins(walk.Margins{})
	hostV.SetSpacing(0)
	host.SetLayout(hostV)
	_ = host.SetMinMaxSize(walk.Size{Height: 36}, walk.Size{Height: 36})

	defs := []struct {
		key   string
		build func(walk.Container) (*walk.Composite, error)
	}{
		{"term", t.buildTermPanel},
		{"ps", t.buildProcessPanel},
		{"svc", t.buildServicePanel},
		{"boot", t.buildStartupPanel},
		{"sys", t.buildSystemPanel},
		{"power", t.buildPowerPanel},
	}
	for i, d := range defs {
		panel, perr := d.build(host)
		if perr != nil {
			dlg.Dispose()
			return perr
		}
		idx := i
		btn, berr := newFlatButtonSized(catRow, i18n.T("toolbox.tab."+d.key), i == 0, 88, 32,
			func() { t.selectTab(idx) })
		if berr != nil {
			dlg.Dispose()
			return berr
		}
		t.cats = append(t.cats, btn)
		t.panels = append(t.panels, panel)
	}
	t.selectTab(0)

	// 底栏只绑定 Esc：终端输入框需要独占回车用于执行命令。
	closeRow, err := walk.NewComposite(dlg)
	if err != nil {
		dlg.Dispose()
		return err
	}
	cb := walk.NewHBoxLayout()
	cb.SetMargins(walk.Margins{})
	cb.SetSpacing(10)
	closeRow.SetLayout(cb)
	_ = closeRow.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(closeRow)
	if _, err = newFlatButtonSized(closeRow, i18n.T("common.close"), false, 96, 36,
		func() { dlg.Cancel() }); err != nil {
		dlg.Dispose()
		return err
	}
	esc := walk.NewAction()
	if err = esc.SetShortcut(walk.Shortcut{Key: walk.KeyEscape}); err == nil {
		esc.Triggered().Attach(func() { dlg.Cancel() })
		_ = dlg.ShortcutActions().Add(esc)
	}

	themeAll(dlg, activePalette)
	return nil
}

// selectTab 切换分类，首次进入数据类面板时自动加载。
func (t *toolboxDialog) selectTab(idx int) {
	for i, btn := range t.cats {
		btn.SetPrimary(i == idx)
	}
	for i, panel := range t.panels {
		panel.SetVisible(i == idx)
	}
	if idx < 0 || idx >= len(t.cats) {
		return
	}
	key := []string{"term", "ps", "svc", "boot", "sys", "power"}[idx]
	if key == "term" {
		if t.termEdit != nil {
			_ = t.termEdit.SetFocus()
		}
		return
	}
	if !t.loaded[key] {
		t.loaded[key] = true
		t.autoLoad(key)
	}
}

// autoLoad 打开分类时拉取一次列表，省去用户先点「刷新」。
func (t *toolboxDialog) autoLoad(key string) {
	switch key {
	case "ps":
		t.send(proto.ToolProcesses, "", "")
	case "svc":
		t.send(proto.ToolSvcList, "", "")
	case "boot":
		t.send(proto.ToolStartup, "", "")
	case "sys":
		t.send(proto.ToolSysInfo, "", "")
	}
}

func toolboxRow(parent walk.Container) (*walk.Composite, *walk.BoxLayout) {
	row, err := walk.NewComposite(parent)
	if err != nil {
		return nil, nil
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(8)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	return row, hb
}

// stretchField 让输入框外框在操作行内占满剩余宽度。
func stretchField(hb *walk.BoxLayout, edit *walk.LineEdit) {
	if hb == nil || edit == nil {
		return
	}
	if frame, ok := edit.Parent().(walk.Widget); ok {
		_ = hb.SetStretchFactor(frame, 1)
	}
}

func (t *toolboxDialog) buildTermPanel(parent walk.Container) (*walk.Composite, error) {
	row, hb := toolboxRow(parent)
	if row == nil {
		return nil, errors.New("创建终端操作行失败")
	}
	edit, err := newFieldEdit(row)
	if err != nil {
		return nil, err
	}
	t.termEdit = edit
	_ = edit.SetToolTipText(i18n.T("toolbox.term.hint"))
	stretchField(hb, edit)
	edit.KeyDown().Attach(func(key walk.Key) {
		if key == walk.KeyReturn {
			t.runTerminal()
		}
	})
	if _, err = newFlatButtonSized(row, i18n.T("toolbox.run"), true, 76, 36, t.runTerminal); err != nil {
		return nil, err
	}
	if _, err = newFlatButtonSized(row, i18n.T("toolbox.clear"), false, 76, 36, func() {
		_ = t.out.SetText("")
	}); err != nil {
		return nil, err
	}
	return row, nil
}

func (t *toolboxDialog) runTerminal() {
	if t.termEdit == nil {
		return
	}
	cmdline := strings.TrimSpace(t.termEdit.Text())
	if cmdline == "" {
		return
	}
	t.appendOutput("> " + cmdline)
	t.send(proto.ToolExec, cmdline, "")
}

func (t *toolboxDialog) buildProcessPanel(parent walk.Container) (*walk.Composite, error) {
	row, _ := toolboxRow(parent)
	if row == nil {
		return nil, errors.New("创建进程操作行失败")
	}
	if _, err := newFlatButtonSized(row, i18n.T("toolbox.refresh"), false, 76, 36, func() {
		t.send(proto.ToolProcesses, "", "")
	}); err != nil {
		return nil, err
	}
	edit, err := newFieldEdit(row)
	if err != nil {
		return nil, err
	}
	t.pidEdit = edit
	_ = edit.SetToolTipText(i18n.T("toolbox.pid"))
	if frame, ok := edit.Parent().(walk.Widget); ok {
		_ = frame.SetMinMaxSize(walk.Size{Width: 160}, walk.Size{Width: 160})
	}
	if _, err = newFlatButtonSized(row, i18n.T("toolbox.kill"), false, 96, 36, t.killProcess); err != nil {
		return nil, err
	}
	_, _ = walk.NewHSpacer(row)
	return row, nil
}

func (t *toolboxDialog) killProcess() {
	if t.pidEdit == nil {
		return
	}
	pid := strings.TrimSpace(t.pidEdit.Text())
	if _, err := strconv.Atoi(pid); err != nil {
		t.setStatus(i18n.T("toolbox.pid.invalid"))
		return
	}
	if walk.MsgBox(t.dlg, i18n.T("toolbox.tab.ps"), i18n.T("toolbox.kill.confirm", "pid", pid),
		walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
		return
	}
	t.send(proto.ToolKill, pid, "")
}

func (t *toolboxDialog) buildServicePanel(parent walk.Container) (*walk.Composite, error) {
	row, hb := toolboxRow(parent)
	if row == nil {
		return nil, errors.New("创建服务操作行失败")
	}
	if _, err := newFlatButtonSized(row, i18n.T("toolbox.refresh"), false, 76, 36, func() {
		t.send(proto.ToolSvcList, "", "")
	}); err != nil {
		return nil, err
	}
	edit, err := newFieldEdit(row)
	if err != nil {
		return nil, err
	}
	t.svcEdit = edit
	_ = edit.SetToolTipText(i18n.T("toolbox.svc.name"))
	stretchField(hb, edit)
	if _, err = newFlatButtonSized(row, i18n.T("toolbox.svc.start"), false, 76, 36, func() {
		t.serviceAction(true)
	}); err != nil {
		return nil, err
	}
	if _, err = newFlatButtonSized(row, i18n.T("toolbox.svc.stop"), false, 76, 36, func() {
		t.serviceAction(false)
	}); err != nil {
		return nil, err
	}
	return row, nil
}

func (t *toolboxDialog) serviceAction(start bool) {
	if t.svcEdit == nil {
		return
	}
	name := strings.TrimSpace(t.svcEdit.Text())
	if name == "" {
		t.setStatus(i18n.T("toolbox.svc.empty"))
		return
	}
	if start {
		t.send(proto.ToolSvcStart, name, "")
		return
	}
	t.send(proto.ToolSvcStop, name, "")
}

func (t *toolboxDialog) buildStartupPanel(parent walk.Container) (*walk.Composite, error) {
	row, _ := toolboxRow(parent)
	if row == nil {
		return nil, errors.New("创建启动项操作行失败")
	}
	if _, err := newFlatButtonSized(row, i18n.T("toolbox.refresh"), false, 76, 36, func() {
		t.send(proto.ToolStartup, "", "")
	}); err != nil {
		return nil, err
	}
	_, _ = walk.NewHSpacer(row)
	return row, nil
}

func (t *toolboxDialog) buildSystemPanel(parent walk.Container) (*walk.Composite, error) {
	row, _ := toolboxRow(parent)
	if row == nil {
		return nil, errors.New("创建系统信息操作行失败")
	}
	if _, err := newFlatButtonSized(row, i18n.T("toolbox.refresh"), false, 76, 36, func() {
		t.send(proto.ToolSysInfo, "", "")
	}); err != nil {
		return nil, err
	}
	_, _ = walk.NewHSpacer(row)
	return row, nil
}

func (t *toolboxDialog) buildPowerPanel(parent walk.Container) (*walk.Composite, error) {
	row, _ := toolboxRow(parent)
	if row == nil {
		return nil, errors.New("创建电源操作行失败")
	}
	actions := []struct{ key, op string }{
		{"shutdown", "shutdown"},
		{"restart", "restart"},
		{"logoff", "logoff"},
	}
	for _, act := range actions {
		op, label := act.op, i18n.T("toolbox.power."+act.key)
		if _, err := newFlatButtonSized(row, label, false, 96, 36, func() {
			if walk.MsgBox(t.dlg, i18n.T("toolbox.tab.power"),
				i18n.T("toolbox.power.confirm", "action", label),
				walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
				return
			}
			t.send(proto.ToolPower, op, "")
		}); err != nil {
			return nil, err
		}
	}
	if lbl, err := walk.NewLabel(row); err == nil {
		lbl.SetName("dim")
		lbl.SetText(i18n.T("toolbox.power.tip"))
		_, _ = walk.NewHSpacer(row)
	}
	return row, nil
}

// send 发起一次工具箱操作；同一时刻只允许一个请求在途。
func (t *toolboxDialog) send(op, arg, arg2 string) {
	if t.s == nil || !t.s.viewer.IsActive() {
		t.setStatus(i18n.T("toolbox.offline"))
		return
	}
	if !t.pending.CompareAndSwap(false, true) {
		t.setStatus(i18n.T("toolbox.busy"))
		return
	}
	t.setStatus(i18n.T("toolbox.running"))
	t.s.viewer.SendTool(proto.ToolRequest{Op: op, Arg: arg, Arg2: arg2})
	t.s.audit("toolbox", toolboxAuditText(op, arg))

	dlg := t.dlg
	time.AfterFunc(toolboxTimeout, func() {
		if t.closed.Load() || !t.pending.Load() {
			return
		}
		dlg.Synchronize(func() {
			if t.closed.Load() || !t.pending.CompareAndSwap(true, false) {
				return
			}
			t.setStatus(i18n.T("toolbox.timeout"))
		})
	})
}

// onResult 处理受控端回传的执行结果，必须在 UI 线程调用。
func (t *toolboxDialog) onResult(r proto.ToolResponse) {
	t.pending.Store(false)
	if r.Output != "" {
		t.appendOutput(r.Output)
	}
	if r.Error != "" {
		t.appendOutput(i18n.T("toolbox.errPrefix", "err", r.Error))
		t.setStatus(i18n.T("toolbox.fail"))
		return
	}
	t.setStatus(i18n.T("toolbox.done"))
}

func (t *toolboxDialog) setStatus(s string) {
	if t.status != nil {
		t.status.SetText(s)
	}
}

// appendOutput 追加输出并滚动到底部；内容过长时只保留最近一段，避免控件变慢。
func (t *toolboxDialog) appendOutput(text string) {
	text = strings.TrimRight(text, "\r\n")
	if text == "" || t.out == nil {
		return
	}
	const limit = 512 << 10
	if t.out.TextLength() > limit {
		cur := t.out.Text()
		_ = t.out.SetText(cur[len(cur)-limit/2:])
	}
	t.out.AppendText(text + "\r\n")
	n := t.out.TextLength()
	t.out.SetTextSelection(n, n)
	t.out.ScrollToCaret()
}

// toolboxAuditText 生成审计记录文字，方便事后追溯目标机上的操作。
func toolboxAuditText(op, arg string) string {
	if arg == "" {
		return op
	}
	return op + ": " + arg
}
