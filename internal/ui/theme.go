//go:build windows

package ui

import (
	"sync"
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
}

func lightPalette() themePalette {
	return themePalette{
		Bg:          walk.RGB(0xF3, 0xF4, 0xF6),
		Surface:     walk.RGB(0xFF, 0xFF, 0xFF),
		Border:      walk.RGB(0xD8, 0xDD, 0xE4),
		Text:        walk.RGB(0x1F, 0x23, 0x28),
		Dim:         walk.RGB(0x6B, 0x72, 0x80),
		Accent:      walk.RGB(0x2F, 0x6F, 0xED),
		AccentHover: walk.RGB(0x25, 0x5F, 0xD6),
		AccentText:  walk.RGB(0xFF, 0xFF, 0xFF),
		Hover:       walk.RGB(0xE6, 0xED, 0xFC),
		VideoBg:     walk.RGB(0x14, 0x17, 0x1C),
		Placeholder: walk.RGB(0xA8, 0xB0, 0xBC),
	}
}

func darkPalette() themePalette {
	return themePalette{
		Dark:        true,
		Bg:          walk.RGB(0x1E, 0x21, 0x26),
		Surface:     walk.RGB(0x26, 0x2A, 0x31),
		Border:      walk.RGB(0x36, 0x3C, 0x45),
		Text:        walk.RGB(0xE6, 0xE9, 0xEF),
		Dim:         walk.RGB(0x9A, 0xA3, 0xAE),
		Accent:      walk.RGB(0x4C, 0x8D, 0xFF),
		AccentHover: walk.RGB(0x6A, 0x9F, 0xFF),
		AccentText:  walk.RGB(0x0B, 0x0F, 0x16),
		Hover:       walk.RGB(0x2F, 0x36, 0x40),
		VideoBg:     walk.RGB(0x10, 0x12, 0x15),
		Placeholder: walk.RGB(0xA7, 0xAF, 0xBA),
	}
}

var (
	activePalette = lightPalette()
	brushMu       sync.Mutex
	brushCache    = map[walk.Color]*walk.SolidColorBrush{}
)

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

// themeBrush 返回（并缓存）指定颜色的实心画刷。
func themeBrush(c walk.Color) *walk.SolidColorBrush {
	brushMu.Lock()
	defer brushMu.Unlock()
	if b, ok := brushCache[c]; ok {
		return b
	}
	b, err := walk.NewSolidColorBrush(c)
	if err != nil {
		return nil
	}
	brushCache[c] = b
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
		// 悬浮工具条使用表面色，与画面区域形成层次。
		a.sessBar.SetBackground(themeBrush(p.Surface))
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

// flatButton 自绘扁平按钮（圆角 + 强调色），用于顶部按钮条。
type flatButton struct {
	*walk.CustomWidget

	text    string
	primary bool
	enabled bool
	hover   bool
	pressed bool
	onClick func()
}

func newFlatButton(parent walk.Container, text string, primary bool, onClick func()) (*flatButton, error) {
	return newFlatButtonSized(parent, text, primary, 92, 32, onClick)
}

// newFlatButtonSized 创建指定尺寸的扁平按钮，供会话工具条等紧凑布局使用。
func newFlatButtonSized(parent walk.Container, text string, primary bool, width, height int, onClick func()) (*flatButton, error) {
	b := &flatButton{text: text, primary: primary, enabled: true, onClick: onClick}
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

	view.FillRect(hdc, 0, 0, w, h, uint32(p.Bg))

	fill, border, text := p.Surface, p.Border, p.Text
	if b.primary {
		fill, border, text = p.Accent, p.Accent, p.AccentText
	}
	if b.hover && b.enabled {
		if b.primary {
			fill = p.AccentHover
			border = p.AccentHover
		} else {
			fill = p.Hover
			border = p.Accent
		}
	}
	if b.pressed {
		if b.primary {
			fill = p.AccentHover
		} else {
			fill = p.Surface
		}
	}
	if !b.enabled {
		fill, border, text = p.Bg, p.Border, p.Dim
	}

	view.FillRoundRect(hdc, 0, 0, w, h, 6, uint32(fill), uint32(border))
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
