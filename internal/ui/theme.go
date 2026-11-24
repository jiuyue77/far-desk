//go:build windows

package ui

import (
	"syscall"
	"time"
	"unsafe"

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
	Field       walk.Color // 输入框底色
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
		Field:       walk.RGB(0xFF, 0xFF, 0xFF),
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
		Field:       walk.RGB(0x0F, 0x17, 0x24),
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

// effectiveBg 计算控件的实际底色：卡片按角色取色，普通容器逐级继承父容器。
func effectiveBg(w walk.Window, p themePalette) walk.Color {
	if w == nil {
		return p.Bg
	}
	switch c := w.(type) {
	case *walk.MainWindow, *walk.Dialog:
		return p.Bg
	case *walk.Composite:
		switch c.Name() {
		case "card":
			return p.Surface
		case "accent":
			return p.Accent
		case "divider":
			return p.Border
		case "field":
			// 输入框外框 Composite 填充边框色，内嵌 LineEdit 四周留出 1px 描边。
			return p.Border
		}
		if parent := c.Parent(); parent != nil {
			return effectiveBg(parent, p)
		}
	}
	return p.Bg
}

// removeEditEdges 去掉输入框的原生 3D 凹边，描边交由外层 "field" Composite 提供。
func removeEditEdges(h win.HWND) {
	ex := win.GetWindowLong(h, win.GWL_EXSTYLE)
	ex &^= win.WS_EX_CLIENTEDGE | win.WS_EX_STATICEDGE
	win.SetWindowLong(h, win.GWL_EXSTYLE, ex)
	win.SetWindowPos(h, 0, 0, 0, 0, 0,
		win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
}

// newFieldEdit 创建带 1px 主题描边的单行输入框：外层 Composite 填充边框色，
// 内嵌 LineEdit 保留 1px 边距，形成细描边效果。
func newFieldEdit(parent walk.Container) (*walk.LineEdit, error) {
	frame, err := walk.NewComposite(parent)
	if err != nil {
		return nil, err
	}
	frame.SetName("field")
	vb := walk.NewVBoxLayout()
	vb.SetMargins(walk.Margins{HNear: 1, VNear: 1, HFar: 1, VFar: 1})
	vb.SetSpacing(0)
	frame.SetLayout(vb)
	// 与 flatSelect 保持同一最小尺寸，使两列表单的列宽和行高严格对齐。
	_ = frame.SetMinMaxSize(walk.Size{Width: 160, Height: 26}, walk.Size{})

	edit, err := walk.NewLineEdit(frame)
	if err != nil {
		frame.Dispose()
		return nil, err
	}
	removeEditEdges(edit.Handle())
	return edit, nil
}

// themeWidget 按控件类型应用背景/文字色。
func themeWidget(w walk.Window, p themePalette) {
	switch c := w.(type) {
	case *walk.TreeView:
		c.SetBackground(themeBrush(p.Surface))
		win.SendMessage(c.Handle(), win.TVM_SETBKCOLOR, 0, uintptr(p.Surface))
		win.SendMessage(c.Handle(), win.TVM_SETTEXTCOLOR, 0, uintptr(p.Text))
	case *walk.TableView:
		c.SetBackground(themeBrush(p.Surface))
	case *walk.LineEdit:
		c.SetBackground(themeBrush(p.Field))
		c.SetTextColor(p.Text)
		removeEditEdges(c.Handle())
	case *walk.TextEdit:
		c.SetBackground(themeBrush(p.Field))
		c.SetTextColor(p.Text)
	case *walk.Label:
		// 透明背景让标签自动融入所在卡片，避免深色模式出现色块。
		c.SetBackground(walk.NullBrush())
		switch c.Name() {
		case "section":
			c.SetTextColor(p.Accent)
		case "dim":
			c.SetTextColor(p.Dim)
		default:
			c.SetTextColor(p.Text)
		}
	case *walk.Composite:
		c.SetBackground(themeBrush(effectiveBg(c, p)))
	case *walk.MainWindow:
		c.SetBackground(themeBrush(p.Bg))
	case *walk.Dialog:
		c.SetBackground(themeBrush(p.Bg))
	case *walk.GroupBox:
		c.SetBackground(themeBrush(effectiveBg(c, p)))
	default:
		// 原生按钮/下拉框/复选框/进度条自行绘制，跳过以免破坏系统主题。
		switch w.(type) {
		case *walk.PushButton, *walk.ComboBox, *walk.CheckBox, *walk.RadioButton,
			*walk.ProgressBar, *walk.StatusBar:
			return
		}
		if wb, ok := w.(interface{ SetBackground(walk.Brush) }); ok {
			if bg := themeBrush(effectiveBg(w, p)); bg != nil {
				wb.SetBackground(bg)
			}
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

// trackHoverAfterMove 光标离开控件后清除悬停态（Walk 未暴露 MouseLeave 事件）。
func trackHoverAfterMove(cw *walk.CustomWidget, hover *bool) {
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
			if cw.IsDisposed() || *hover == inside {
				return
			}
			*hover = inside
			cw.Invalidate()
		})
	})
}

// trackHover 光标离开按钮后清除悬停态。
func (b *flatButton) trackHover() {
	trackHoverAfterMove(b.CustomWidget, &b.hover)
}

func (b *flatButton) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := b.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())

	// 圆角外侧需要与父容器同色，否则四个角会出现异色方块。
	back, fill, border, text := effectiveBg(b.Parent(), p), p.Surface, p.Border, p.Text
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

// flatCheck 自绘复选框：原生 CheckBox 的文字颜色无法跟随深色主题。
type flatCheck struct {
	*walk.CustomWidget

	text     string
	checked  bool
	hover    bool
	enabled  bool
	onToggle func(bool)
}

// newFlatCheck 创建指定宽度的自绘复选框。
func newFlatCheck(parent walk.Container, text string, checked bool, width int, onToggle func(bool)) (*flatCheck, error) {
	b := &flatCheck{text: text, checked: checked, enabled: true, onToggle: onToggle}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, b.paint)
	if err != nil {
		return nil, err
	}
	b.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Width: width, Height: 26}, walk.Size{Width: width, Height: 26})

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if !b.hover {
			b.hover = true
			cw.Invalidate()
		}
		b.trackHover()
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || !b.enabled {
			return
		}
		b.toggle()
	})
	cw.KeyDown().Attach(func(key walk.Key) {
		if key != walk.KeySpace || !b.enabled {
			return
		}
		b.toggle()
	})
	return b, nil
}

func (b *flatCheck) toggle() {
	b.checked = !b.checked
	b.Invalidate()
	if b.onToggle != nil {
		b.onToggle(b.checked)
	}
}

func (b *flatCheck) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := b.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	view.FillRect(hdc, 0, 0, w, h, uint32(effectiveBg(b.Parent(), p)))

	dpi := canvas.DPI()
	box := 18 * dpi / 96
	gap := 8 * dpi / 96
	x := 2 * dpi / 96
	y := (h - box) / 2

	fill, border := p.Field, p.Dim
	if b.checked {
		fill, border = p.Accent, p.Accent
	} else if b.hover && b.enabled {
		border = p.Accent
	}
	if !b.enabled {
		fill, border = p.Field, p.Dim
	}
	view.FillRoundRect(hdc, x, y, box, box, 4*dpi/96, uint32(fill), uint32(border))
	if b.checked {
		size := 12 * dpi / 96
		if size < 10 {
			size = 10
		}
		view.DrawTextCentered(hdc, x, y, box, box, size, "✓", uint32(p.AccentText))
	}

	text := p.Text
	if !b.enabled {
		text = p.Dim
	}
	size := 14 * dpi / 96
	if size < 12 {
		size = 12
	}
	textX := x + box + gap
	view.DrawTextLeft(hdc, textX, 0, w-textX-2*dpi/96, h, size, b.text, uint32(text))
	return nil
}

func (b *flatCheck) trackHover() {
	trackHoverAfterMove(b.CustomWidget, &b.hover)
}

// Checked 返回当前勾选状态。
func (b *flatCheck) Checked() bool { return b.checked }

// SetChecked 设置勾选状态（不触发回调）。
func (b *flatCheck) SetChecked(v bool) {
	if b.checked == v {
		return
	}
	b.checked = v
	b.Invalidate()
}

// SetActive 启用/禁用复选框。
func (b *flatCheck) SetActive(on bool) {
	if b.enabled == on {
		return
	}
	b.enabled = on
	b.Invalidate()
}

// SetText 更新复选框文字。
func (b *flatCheck) SetText(s string) {
	if b.text == s {
		return
	}
	b.text = s
	b.Invalidate()
}

// flatSelect 自绘下拉选择框：原生 ComboBox 无法跟随深色主题，这里以弹出菜单实现。
type flatSelect struct {
	*walk.CustomWidget

	items    []string
	idx      int
	hover    bool
	enabled  bool
	onChange func(int)
}

// newFlatSelect 创建自绘下拉选择框。
func newFlatSelect(parent walk.Container, items []string, selected int, onChange func(int)) (*flatSelect, error) {
	s := &flatSelect{items: items, enabled: true, onChange: onChange}
	s.idx = selected
	s.clampIndex()
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, s.paint)
	if err != nil {
		return nil, err
	}
	s.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Width: 160, Height: 26}, walk.Size{Height: 26})

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if !s.hover {
			s.hover = true
			cw.Invalidate()
		}
		s.trackHover()
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || !s.enabled {
			return
		}
		s.openMenu()
	})
	cw.KeyDown().Attach(func(key walk.Key) {
		if !s.enabled {
			return
		}
		switch key {
		case walk.KeySpace, walk.KeyReturn:
			s.openMenu()
		case walk.KeyDown:
			s.step(1)
		case walk.KeyUp:
			s.step(-1)
		}
	})
	return s, nil
}

func (s *flatSelect) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := s.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	view.FillRect(hdc, 0, 0, w, h, uint32(effectiveBg(s.Parent(), p)))

	dpi := canvas.DPI()
	fill, border, text := p.Field, p.Border, p.Text
	if s.hover && s.enabled {
		border = p.Accent
	}
	if !s.enabled {
		text = p.Dim
	}
	view.FillRoundRect(hdc, 0, 0, w, h, 6*dpi/96, uint32(fill), uint32(border))

	pad := 10 * dpi / 96
	arrow := 14 * dpi / 96
	size := 13 * dpi / 96
	if size < 12 {
		size = 12
	}
	view.DrawTextLeft(hdc, pad, 0, w-2*pad-arrow, h, size, s.Text(), uint32(text))
	view.DrawTextCentered(hdc, w-pad-arrow, 0, arrow, h, size, "▾", uint32(p.Dim))
	return nil
}

// openMenu 在控件下方弹出原生菜单，选择后更新索引并回调。
func (s *flatSelect) openMenu() {
	if !s.enabled || len(s.items) == 0 {
		return
	}
	hmenu := win.CreatePopupMenu()
	if hmenu == 0 {
		return
	}
	defer win.DestroyMenu(hmenu)

	for i, item := range s.items {
		state := uint32(win.MFS_ENABLED)
		if i == s.idx {
			state |= win.MFS_CHECKED
		}
		win.InsertMenuItem(hmenu, uint32(i), true, &win.MENUITEMINFO{
			CbSize:     uint32(unsafe.Sizeof(win.MENUITEMINFO{})),
			FMask:      win.MIIM_ID | win.MIIM_STRING | win.MIIM_STATE,
			FType:      win.MFT_STRING,
			FState:     state,
			WID:        uint32(i + 1),
			DwTypeData: syscall.StringToUTF16Ptr(item),
		})
	}

	root := win.GetAncestor(s.Handle(), win.GA_ROOT)
	if root == 0 {
		return
	}
	win.SetForegroundWindow(root)
	pt := win.POINT{X: 0, Y: int32(s.ClientBoundsPixels().Height)}
	win.ClientToScreen(s.Handle(), &pt)
	cmd := win.TrackPopupMenuEx(hmenu,
		win.TPM_LEFTALIGN|win.TPM_TOPALIGN|win.TPM_RETURNCMD|win.TPM_NOANIMATION,
		pt.X, pt.Y, root, nil)
	if cmd > 0 {
		idx := int(cmd) - 1
		if idx >= 0 && idx < len(s.items) {
			s.SetCurrentIndex(idx)
			if s.onChange != nil {
				s.onChange(idx)
			}
		}
	}
	win.PostMessage(root, win.WM_NULL, 0, 0)
}

// step 在选项间循环切换，并触发回调。
func (s *flatSelect) step(delta int) {
	n := len(s.items)
	if n == 0 {
		return
	}
	next := (s.idx + delta + n) % n
	s.SetCurrentIndex(next)
	if s.onChange != nil {
		s.onChange(next)
	}
}

func (s *flatSelect) trackHover() {
	trackHoverAfterMove(s.CustomWidget, &s.hover)
}

// clampIndex 把当前索引夹取到合法范围（空列表归 0）。
func (s *flatSelect) clampIndex() {
	if s.idx < 0 || s.idx >= len(s.items) {
		s.idx = 0
	}
}

// Items 返回全部选项文本。
func (s *flatSelect) Items() []string { return s.items }

// SetItems 替换选项，保留当前索引并夹取。
func (s *flatSelect) SetItems(items []string) {
	s.items = items
	s.clampIndex()
	s.Invalidate()
}

// CurrentIndex 返回当前选中项索引。
func (s *flatSelect) CurrentIndex() int { return s.idx }

// SetCurrentIndex 设置当前选中项（不触发回调）。
func (s *flatSelect) SetCurrentIndex(i int) {
	s.idx = i
	s.clampIndex()
	s.Invalidate()
}

// Text 返回当前选中项文本。
func (s *flatSelect) Text() string {
	if s.idx >= 0 && s.idx < len(s.items) {
		return s.items[s.idx]
	}
	return ""
}

// SetActive 启用/禁用下拉框。
func (s *flatSelect) SetActive(on bool) {
	if s.enabled == on {
		return
	}
	s.enabled = on
	s.Invalidate()
}

// SetOnChange 设置选项变更回调。
func (s *flatSelect) SetOnChange(fn func(int)) {
	s.onChange = fn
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
