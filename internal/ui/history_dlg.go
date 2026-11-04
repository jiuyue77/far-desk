//go:build windows

package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lxn/walk"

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
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.T("history.title"))
	dlg.SetSize(walk.Size{Width: 900, Height: 520})
	dlg.SetLayout(walk.NewVBoxLayout())

	tv, err := walk.NewTableView(dlg)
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

	status, _ := walk.NewLabel(dlg)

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
	btnRow.SetLayout(walk.NewHBoxLayout())
	clearBtn, _ := walk.NewPushButton(btnRow)
	clearBtn.SetText(i18n.T("history.clear"))
	_, _ = walk.NewHSpacer(btnRow)
	closeBtn, _ := walk.NewPushButton(btnRow)
	closeBtn.SetText(i18n.T("common.close"))
	dlg.SetDefaultButton(closeBtn)
	dlg.SetCancelButton(closeBtn)

	clearBtn.Clicked().Attach(func() {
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
	closeBtn.Clicked().Attach(func() { dlg.Cancel() })

	themeAll(dlg, activePalette)
	dlg.Run()
}
