//go:build windows

package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/audit"
	"fardesk/internal/history"
	"fardesk/internal/i18n"
)

// historyModel 连接历史表格模型。
type historyModel struct {
	walk.TableModelBase
	rows []history.Record
}

func (m *historyModel) RowCount() int { return len(m.rows) }

func (m *historyModel) Value(row, col int) interface{} {
	if row < 0 || row >= len(m.rows) {
		return ""
	}
	r := m.rows[row]
	switch col {
	case 0:
		return r.StartedAt.Format("2006-01-02 15:04:05")
	case 1:
		return r.Name
	case 2:
		return r.IP
	case 3:
		return strings.ToUpper(r.Protocol)
	case 4:
		return (time.Duration(r.DurationSec * float64(time.Second))).Truncate(time.Second).String()
	case 5:
		return r.Reason
	}
	return ""
}

func (m *historyModel) set(rows []history.Record) {
	m.rows = rows
	m.PublishRowsReset()
}

// showHistory 显示本机连接历史。
func showHistory(owner walk.Form) {
	dlg, vb := newDialogScaffoldResizable(owner, i18n.T("history.title"), 900, 520)
	if dlg == nil {
		return
	}
	card := sectionCard(dlg, i18n.T("history.title"))

	tv, err := walk.NewTableView(card)
	if err != nil {
		dlg.Dispose()
		return
	}

	cols := []struct {
		title string
		width int
	}{
		{i18n.T("history.time"), 150},
		{i18n.T("history.device"), 150},
		{i18n.T("history.ip"), 130},
		{i18n.T("history.protocol"), 70},
		{i18n.T("history.duration"), 80},
		{i18n.T("history.reason"), 280},
	}
	for _, c := range cols {
		col := walk.NewTableViewColumn()
		col.SetTitle(c.title)
		col.SetWidth(c.width)
		_ = tv.Columns().Add(col)
	}

	model := &historyModel{}
	tv.SetModel(model)
	tv.SetCellStyler(&themeStyler{tv: tv})
	// 卡片独占多余高度，让表格随窗口拉伸（底栏已固定高度）。
	_ = vb.SetStretchFactor(card, 1000)
	if cvb, ok := card.Layout().(*walk.BoxLayout); ok {
		_ = cvb.SetStretchFactor(tv, 1)
	}

	status, _ := walk.NewLabel(dlg)
	status.SetName("dim")

	load := func() {
		records, err := history.Load(500)
		if err != nil {
			_ = status.SetText(i18n.T("files.failed", "label", i18n.T("history.title"), "err", err.Error()))
			return
		}
		model.set(records)
		if len(records) == 0 {
			_ = status.SetText(i18n.T("history.empty"))
		} else {
			_ = status.SetText(fmt.Sprintf("%d", len(records)))
		}
	}
	load()

	btnRow, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	btnRow.SetLayout(hb)
	// 底栏高度固定，避免窗口拉高时自绘按钮被拉伸。
	_ = btnRow.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = newFlatButtonSized(btnRow, i18n.T("history.clear"), false, 96, 32, func() {
		if walk.MsgBox(dlg, i18n.T("history.clear"),
			i18n.T("history.clear.confirm"),
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			return
		}
		if err := history.Clear(); err != nil {
			walk.MsgBox(dlg, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
			return
		}
		load()
	})
	_, _ = newFlatButtonSized(btnRow, i18n.T("history.exportAudit"), false, 110, 32, func() {
		fd := &walk.FileDialog{
			Title:       i18n.T("history.exportAudit"),
			Filter:      "JSON Lines (*.jsonl)|*.jsonl|所有文件 (*.*)|*.*",
			FilePath:    "fardesk-audit.jsonl",
			FilterIndex: 1,
		}
		ok, err := fd.ShowSave(dlg)
		if err != nil {
			walk.MsgBox(dlg, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
			return
		}
		if !ok {
			return
		}
		if err := audit.Export(fd.FilePath); err != nil {
			walk.MsgBox(dlg, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
			return
		}
		walk.MsgBox(dlg, i18n.T("history.title"),
			i18n.T("history.exportAudit.done", "path", fd.FilePath), walk.MsgBoxIconInformation|walk.MsgBoxOK)
	})
	_, _ = walk.NewHSpacer(btnRow)
	_, _ = newFlatButtonSized(btnRow, i18n.T("common.close"), false, 96, 36, func() { dlg.Cancel() })
	bindDialogKeys(dlg, func() { dlg.Cancel() }, func() { dlg.Cancel() })

	themeAll(dlg, activePalette)
	dlg.Run()
}
