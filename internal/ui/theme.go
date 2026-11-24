//go:build windows

package ui

import (
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"fardesk/internal/i18n"
	"fardesk/internal/view"
)

// themePalette 一套界面配色（walk.Color 为 COLORREF：0x00BBGGRR）。
type themePalette struct {
	Dark        bool
	Bg          walk.Color // 窗口底色
	Surface     walk.Color // 卡片/表格底色
	Border      walk.Color // 分隔线/描边
	Text        walk.Color
	Dim         walk.Color
	Accent      walk.Color
	AccentHover walk.Color
	AccentText  walk.Color
	Hover       walk.Color
	VideoBg     walk.Color // 远程画面留边底色
	Placeholder walk.Color // 无画面提示文字
	// 悬浮工具条覆盖在画面上，保持深色以与任何窗口主题形成层次。
	BarBg     walk.Color
	BarBorder walk.Color
	BarText   walk.Color
	BarHover  walk.Color
}

func lightPalette() themePalette {
	return themePalette{
		Bg:          walk.RGB(0xF4, 0xF6, 0xFB),
		Surface:     walk.RGB(0xFF, 0xFF, 0xFF),
		Border:      walk.RGB(0xE1, 0xE7, 0xF0),
		Text:        walk.RGB(0x13, 0x1A, 0x26),
		Dim:         walk.RGB(0x6A, 0x77, 0x8C),
		Accent:      walk.RGB(0x25, 0x63, 0xEB),
		AccentHover: walk.RGB(0x1D, 0x4E, 0xD8),
		AccentText:  walk.RGB(0xFF, 0xFF, 0xFF),
		Hover:       walk.RGB(0xE8, 0xF0, 0xFE),
		VideoBg:     walk.RGB(0x0B, 0x0F, 0x16),
		Placeholder: walk.RGB(0x94, 0xA3, 0xB8),
		BarBg:       walk.RGB(0x1B, 0x23, 0x32),
		BarBorder:   walk.RGB(0x2E, 0x3A, 0x4E),
		BarText:     walk.RGB(0xE8, 0xEE, 0xF8),
		BarHover:    walk.RGB(0x26, 0x31, 0x43),
	}
}

func darkPalette() themePalette {
	return themePalette{
		Dark:        true,
		Bg:          walk.RGB(0x0D, 0x13, 0x1D),
		Surface:     walk.RGB(0x14, 0x1C, 0x29),
		Border:      walk.RGB(0x22, 0x30, 0x47),
		Text:        walk.RGB(0xE9, 0xEF, 0xF9),
		Dim:         walk.RGB(0x85, 0x95, 0xAD),
		Accent:      walk.RGB(0x3B, 0x82, 0xF6),
		AccentHover: walk.RGB(0x60, 0xA5, 0xFA),
		AccentText:  walk.RGB(0xFF, 0xFF, 0xFF),
		Hover:       walk.RGB(0x1A, 0x25, 0x36),
		VideoBg:     walk.RGB(0x07, 0x0A, 0x10),
		Placeholder: walk.RGB(0x83, 0x93, 0xAB),
		BarBg:       walk.RGB(0x1A, 0x23, 0x32),
		BarBorder:   walk.RGB(0x31, 0x40, 0x5A),
		BarText:     walk.RGB(0xEA, 0xF1, 0xFB),
		BarHover:    walk.RGB(0x24, 0x31, 0x46),
	}
}

var activePalette = lightPalette()

// resolvePalette 按设置（system/light/dark）解析实际配色。
func resolvePalette(mode string) themePalette {
	dark := false
	switch mode {
	case "dark":
		dark = true
	case "light":
		dark = false
	default:
		dark = systemPrefersDark()
	}
	if dark {
		return darkPalette()
	}
	return lightPalette()
}

// systemPrefersDark 读取「应用使用浅色主题」注册表项，缺省按浅色处理。
func systemPrefersDark() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false
	}
	return v == 0
}

// themeBrush 为指定颜色创建实心画刷。
// 不能缓存复用：Walk 在画刷从最后一个窗口解绑时会直接 DeleteObject，
// 缓存实例会变成空句柄，之后再拿去 SetBackground 就画不出任何颜色。
func themeBrush(c walk.Color) *walk.SolidColorBrush {
	b, err := walk.NewSolidColorBrush(c)
	if err != nil {
		return nil
	}
	return b
}

// applyTheme 切换全局配色并刷新主窗口。
func (a *App) applyTheme(mode string) {
	p := resolvePalette(mode)
	activePalette = p
	if a.mw == nil {
		return
	}
	themeAll(a.mw, p)
	if a.sessWin != nil {
		themeAll(a.sessWin, p)
	}
	if a.sessBar != nil {
		// 悬浮工具条覆盖在画面上，固定使用深色，与任何窗口主题都能形成层次。
		a.sessBar.SetBackground(themeBrush(p.BarBg))
	}
	if a.sessGrip != nil {
		a.sessGrip.SetBackground(themeBrush(p.BarBg))
		a.sessGrip.SetTextColor(p.BarText)
	}
	if a.remote != nil {
		a.remote.Invalidate()
	}
}

// themeAll 递归应用配色到控件树。
func themeAll(w walk.Window, p themePalette) {
	if w == nil {
		return
	}
	themeWidget(w, p)
	if c, ok := w.(walk.Container); ok {
		children := c.Children()
		for i := 0; i < children.Len(); i++ {
			themeAll(children.At(i), p)
		}
	}
}

// themeWidget 按控件类型应用背景/文字色。
func themeWidget(w walk.Window, p themePalette) {
	bg := themeBrush(p.Bg)
	surface := themeBrush(p.Surface)
	switch c := w.(type) {
	case *walk.TreeView:
		c.SetBackground(surface)
		win.SendMessage(c.Handle(), win.TVM_SETBKCOLOR, 0, uintptr(p.Surface))
		win.SendMessage(c.Handle(), win.TVM_SETTEXTCOLOR, 0, uintptr(p.Text))
	case *walk.TableView:
		c.SetBackground(surface)
	case *walk.TextEdit, *walk.LineEdit:
		c.SetBackground(surface)
	case *walk.Label:
		c.SetBackground(bg)
		c.SetTextColor(p.Text)
	case *walk.GroupBox:
		c.SetBackground(bg)
	case *walk.Composite, *walk.MainWindow, *walk.Dialog:
		c.SetBackground(bg)
	default:
		if wb, ok := w.(interface{ SetBackground(walk.Brush) }); ok && bg != nil {
			// 原生按钮/下拉框自行绘制，跳过以免破坏系统主题
			switch w.(type) {
			case *walk.PushButton, *walk.ComboBox, *walk.CheckBox, *walk.RadioButton,
				*walk.ProgressBar, *walk.StatusBar:
				return
			}
			wb.SetBackground(bg)
		}
	}
}

// themeStyler 为表格普通行应用主题配色，选中/当前行保留系统高亮。
type themeStyler struct {
	tv *walk.TableView
}

func (s *themeStyler) StyleCell(style *walk.CellStyle) {
	row := style.Row()
	if row == s.tv.CurrentIndex() {
		return
	}
	for _, i := range s.tv.SelectedIndexes() {
		if i == row {
			return
		}
	}
	style.BackgroundColor = activePalette.Surface
	style.TextColor = activePalette.Text
}

// flatButton 自绘扁平按钮（圆角 + 强调色），用于顶部按钮条与悬浮工具条。
type flatButton struct {
	*walk.CustomWidget

	text    string
	primary bool
	overlay bool // 深色悬浮工具条上的浅色按钮
	enabled bool
	hover   bool
	pressed bool
	onClick func()
}

func newFlatButton(parent walk.Container, text string, primary bool, onClick func()) (*flatButton, error) {
	return newFlatButtonSized(parent, text, primary, 100, 36, onClick)
}

// newFlatButtonSized 创建指定尺寸的扁平按钮，供会话工具条等紧凑布局使用。
func newFlatButtonSized(parent walk.Container, text string, primary bool, width, height int, onClick func()) (*flatButton, error) {
	return newFlatButtonStyle(parent, text, primary, false, width, height, onClick)
}

// newOverlayButtonSized 创建悬浮工具条上的深色按钮。
func newOverlayButtonSized(parent walk.Container, text string, width, height int, onClick func()) (*flatButton, error) {
	return newFlatButtonStyle(parent, text, false, true, width, height, onClick)
}

func newFlatButtonStyle(parent walk.Container, text string, primary, overlay bool, width, height int, onClick func()) (*flatButton, error) {
	b := &flatButton{text: text, primary: primary, overlay: overlay, enabled: true, onClick: onClick}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, b.paint)
	if err != nil {
		return nil, err
	}
	b.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Width: width, Height: height}, walk.Size{Width: width, Height: height})

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if !b.hover {
			b.hover = true
			cw.Invalidate()
		}
		b.trackHover()
	})
	cw.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || !b.enabled {
			return
		}
		b.pressed = true
		cw.Invalidate()
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton {
			return
		}
		wasPressed := b.pressed
		b.pressed = false
		cw.Invalidate()
		if wasPressed && b.enabled && b.onClick != nil {
			b.onClick()
		}
	})
	return b, nil
}

// trackHover 光标离开按钮后清除悬停态（Walk 未暴露 MouseLeave 事件）。
func (b *flatButton) trackHover() {
	cw := b.CustomWidget
	time.AfterFunc(300*time.Millisecond, func() {
		if cw.IsDisposed() {
			return
		}
		var pt win.POINT
		if !win.GetCursorPos(&pt) {
			return
		}
		var r win.RECT
		if !win.GetWindowRect(cw.Handle(), &r) {
			return
		}
		inside := int(pt.X) >= int(r.Left) && int(pt.X) < int(r.Right) &&
			int(pt.Y) >= int(r.Top) && int(pt.Y) < int(r.Bottom)
		cw.Synchronize(func() {
			if cw.IsDisposed() || b.hover == inside {
				return
			}
			b.hover = inside
			cw.Invalidate()
		})
	})
}

func (b *flatButton) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := b.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())

	// 圆角外侧需要与父容器同色，否则四个角会出现异色方块。
	back, fill, border, text := p.Bg, p.Surface, p.Border, p.Text
	if b.overlay {
		back, fill, border, text = p.BarBg, p.BarBg, p.BarBorder, p.BarText
	}
	if b.primary {
		fill, border, text = p.Accent, p.Accent, p.AccentText
	}
	if b.hover && b.enabled {
		if b.primary {
			fill = p.AccentHover
			border = p.AccentHover
		} else if b.overlay {
			fill, border = p.BarHover, p.Accent
		} else {
			fill, border = p.Hover, p.Accent
		}
	}
	if b.pressed {
		if b.primary {
			fill = p.AccentHover
		} else if b.overlay {
			fill = p.BarHover
		} else {
			fill = p.Surface
		}
	}
	if !b.enabled {
		fill, border, text = back, p.Border, p.Dim
	}

	view.FillRect(hdc, 0, 0, w, h, uint32(back))
	radius := 8 * canvas.DPI() / 96
	view.FillRoundRect(hdc, 0, 0, w, h, radius, uint32(fill), uint32(border))
	size := 14 * canvas.DPI() / 96
	if size < 12 {
		size = 12
	}
	view.DrawTextCentered(hdc, 0, 0, w, h, size, b.text, uint32(text))
	return nil
}

func (b *flatButton) SetActive(on bool) {
	if b.enabled == on {
		return
	}
	b.enabled = on
	b.Invalidate()
}

func (b *flatButton) SetText(s string) {
	if b.text == s {
		return
	}
	b.text = s
	b.Invalidate()
}

// themeSettingsIndex 主题选项与 store.Settings.Theme 的对应顺序。
var themeModes = []string{"system", "light", "dark"}

func themeModeIndex(mode string) int {
	for i, m := range themeModes {
		if m == mode {
			return i
		}
	}
	return 0
}

// settingsThemeNames 主题下拉框显示文字。
func settingsThemeNames() []string {
	return []string{
		i18n.T("settings.theme.system"),
		i18n.T("settings.theme.light"),
		i18n.T("settings.theme.dark"),
	}
}
