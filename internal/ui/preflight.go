//go:build windows

package ui

// 连接前自检：检查受控端/端口、管理员凭据等，
// 把结论与修复建议写入设备配置；需要注入临时受控端时先展示改动并取得用户确认。

import (
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/devmgr"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
)

// tcpReachable 在超时时间内探测目标地址是否可建立 TCP 连接。
func tcpReachable(addr string, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// farDeskPreflight 自研方式连接前自检：配对密码、控制端口、管理员凭据、系统版本。
// 直连可用时静默通过；需要回退到管理员凭据自动安装时先让用户确认。
func (a *App) farDeskPreflight(dev devmgr.Device) bool {
	port := dev.CtrlPort
	if port <= 0 || port > 65535 {
		port = proto.DefaultControlPort
	}
	addr := net.JoinHostPort(dev.IP, strconv.Itoa(port))
	keySet := strings.TrimSpace(dev.ConnectKey) != ""
	portOpen := false
	if keySet {
		portOpen = tcpReachable(addr, 800*time.Millisecond)
	}
	pass, _ := a.devices.Credential(dev)
	credSet := strings.TrimSpace(dev.AdminUser) != "" && (pass != "" || dev.EmptyPassword)

	pairText := i18n.T("precheck.unset")
	if keySet {
		pairText = i18n.T("precheck.set")
	}
	portText := i18n.T("precheck.portSkip")
	if keySet {
		if portOpen {
			portText = i18n.T("precheck.portOpen", "addr", addr)
		} else {
			portText = i18n.T("precheck.portClosed", "addr", addr)
		}
	}
	credText := i18n.T("precheck.credAsk")
	if credSet {
		credText = i18n.T("precheck.credSaved")
	}

	summary := strings.Join([]string{
		i18n.T("precheck.linePair", "value", pairText),
		i18n.T("precheck.linePort", "value", portText),
		i18n.T("precheck.lineCred", "value", credText),
	}, "\n")

	advice := i18n.T("precheck.adviceDirect")
	switch {
	case keySet && !portOpen:
		advice = i18n.T("precheck.advicePort", "addr", addr, "port", strconv.Itoa(port))
	case !keySet:
		advice = i18n.T("precheck.adviceNoKey")
	}
	a.saveCheckReport(dev, summary, advice)

	if keySet && portOpen {
		return true
	}
	return showPrecheckDialog(a.mw, summary, advice)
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

// showPrecheckDialog 展示自检结论与建议，返回 true 表示继续连接。
func showPrecheckDialog(owner walk.Form, summary, advice string) bool {
	proceed := false
	dlg, _ := newDialogScaffold(owner, i18n.T("precheck.title"), 620, 380)
	if dlg == nil {
		return false
	}
	card := sectionCard(dlg, i18n.T("precheck.results"))
	for _, line := range strings.Split(summary, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if lbl, err := walk.NewLabel(card); err == nil {
			lbl.SetName("dim")
			lbl.SetText(line)
		}
	}
	adviceCard := sectionCard(dlg, i18n.T("precheck.advice"))
	// 建议文案较长，按对话框内容宽度折行，避免把对话框撑出屏幕。
	dimParagraph(adviceCard, advice, 552)

	row, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	_, _ = walk.NewHSpacer(row)
	_, _ = newFlatButtonSized(row, i18n.T("precheck.continue"), true, 120, 36, func() {
		proceed = true
		dlg.Accept()
	})
	_, _ = newFlatButtonSized(row, i18n.T("common.cancel"), false, 96, 36, func() { dlg.Cancel() })
	bindDialogKeys(dlg, nil, func() { dlg.Cancel() })

	themeAll(dlg, activePalette)
	dlg.Run()
	return proceed
}
