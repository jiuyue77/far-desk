//go:build windows

package ui

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/i18n"
	"fardesk/internal/view"
	"fardesk/internal/winui"
)

// themePalette 一套界面配色（walk.Color 为 COLORREF：0x00BBGGRR）。
type themePalette struct {
	Dark          bool
	HighContrast  bool
	Bg            walk.Color // 窗口底色
	Surface       walk.Color // 卡片/表格底色
	Field         walk.Color // 输入框底色
	Border        walk.Color // 分隔线/描边
	BorderStrong  walk.Color // 浮层、聚焦容器描边
	Text          walk.Color
	Dim           walk.Color // 次要文字
	Disabled      walk.Color // 禁用文字与图标
	Accent        walk.Color
	AccentHover   walk.Color
	AccentPressed walk.Color
	AccentText    walk.Color
	Hover         walk.Color // 悬停底色
	Active        walk.Color // 按下底色
	Success       walk.Color // 在线/成功状态
	Warning       walk.Color // 警告
	Danger        walk.Color
	VideoBg       walk.Color // 远程画面留边底色
	Placeholder   walk.Color // 无画面提示文字
	// 悬浮工具条覆盖在画面上，保持深色以与任何窗口主题形成层次。
	BarBg     walk.Color
	BarBorder walk.Color
	BarText   walk.Color
	BarHover  walk.Color
}

// 设计令牌：逻辑像素（100% DPI），绘制时按控件 DPI 换算。
const (
	fontCaption  = 11 // 辅助文字
	fontBody     = 12 // 次要正文
	fontEmphasis = 13 // 正文强调
	fontTitle    = 14 // 标题
	fontHeading  = 16 // 大标题

	radiusSmall   = 4 // 标签、勾选框
	radiusControl = 6 // 按钮、输入框、下拉框
	radiusCard    = 8 // 卡片、品牌标
)

func lightPalette() themePalette {
	return themePalette{
		Bg:            walk.RGB(0xF5, 0xF6, 0xF8),
		Surface:       walk.RGB(0xFF, 0xFF, 0xFF),
		Field:         walk.RGB(0xFF, 0xFF, 0xFF),
		Border:        walk.RGB(0xE3, 0xE6, 0xEA),
		BorderStrong:  walk.RGB(0xCD, 0xD2, 0xD9),
		Text:          walk.RGB(0x1F, 0x23, 0x29),
		Dim:           walk.RGB(0x5C, 0x63, 0x70),
		Disabled:      walk.RGB(0xA8, 0xAE, 0xB8),
		Accent:        walk.RGB(0x4C, 0x9A, 0xFF),
		AccentHover:   walk.RGB(0x52, 0xA6, 0xFF),
		AccentPressed: walk.RGB(0x46, 0x8E, 0xEB),
		AccentText:    walk.RGB(0xFF, 0xFF, 0xFF),
		Hover:         walk.RGB(0xF0, 0xF2, 0xF5),
		Active:        walk.RGB(0xE8, 0xEB, 0xF0),
		Success:       walk.RGB(0x22, 0xA0, 0x6B),
		Warning:       walk.RGB(0xE5, 0xA0, 0x00),
		Danger:        walk.RGB(0xE5, 0x48, 0x4D),
		VideoBg:       walk.RGB(0x0B, 0x0F, 0x16),
		Placeholder:   walk.RGB(0x9C, 0xA3, 0xAF),
		BarBg:         walk.RGB(0xFF, 0xFF, 0xFF),
		BarBorder:     walk.RGB(0xDC, 0xE1, 0xE8),
		BarText:       walk.RGB(0x1F, 0x23, 0x29),
		BarHover:      walk.RGB(0xF0, 0xF2, 0xF5),
	}
}

func darkPalette() themePalette {
	return themePalette{
		Dark:          true,
		Bg:            walk.RGB(0x15, 0x17, 0x1A),
		Surface:       walk.RGB(0x1E, 0x21, 0x26),
		Field:         walk.RGB(0x19, 0x1C, 0x20),
		Border:        walk.RGB(0x2C, 0x30, 0x36),
		BorderStrong:  walk.RGB(0x3A, 0x40, 0x48),
		Text:          walk.RGB(0xE6, 0xE8, 0xEB),
		Dim:           walk.RGB(0xA0, 0xA6, 0xAF),
		Disabled:      walk.RGB(0x5C, 0x63, 0x6E),
		Accent:        walk.RGB(0x4C, 0x9A, 0xFF),
		AccentHover:   walk.RGB(0x52, 0xA6, 0xFF),
		AccentPressed: walk.RGB(0x46, 0x8E, 0xEB),
		AccentText:    walk.RGB(0xFF, 0xFF, 0xFF),
		Hover:         walk.RGB(0x26, 0x2A, 0x30),
		Active:        walk.RGB(0x2E, 0x33, 0x3B),
		Success:       walk.RGB(0x22, 0xA0, 0x6B),
		Warning:       walk.RGB(0xF0, 0xB4, 0x29),
		Danger:        walk.RGB(0xFF, 0x6B, 0x70),
		VideoBg:       walk.RGB(0x0B, 0x0D, 0x10),
		Placeholder:   walk.RGB(0x7C, 0x84, 0x90),
		BarBg:         walk.RGB(0x1A, 0x23, 0x32),
		BarBorder:     walk.RGB(0x31, 0x40, 0x5A),
		BarText:       walk.RGB(0xEA, 0xF1, 0xFB),
		BarHover:      walk.RGB(0x24, 0x31, 0x46),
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
	p := lightPalette()
	if dark {
		p = darkPalette()
	}
	if highContrastEnabled() {
		return highContrastPalette()
	}
	return p
}

const (
	spiGetHighContrast = 0x0042
	highContrastOn     = 0x00000001
)

type highContrastInfo struct {
	cbSize        uint32
	flags         uint32
	defaultScheme *uint16
}

func highContrastEnabled() bool {
	info := highContrastInfo{cbSize: uint32(unsafe.Sizeof(highContrastInfo{}))}
	ok, _, _ := procSystemParametersInfoW.Call(
		spiGetHighContrast,
		uintptr(info.cbSize),
		uintptr(unsafe.Pointer(&info)),
		0,
	)
	return ok != 0 && info.flags&highContrastOn != 0
}

func highContrastPalette() themePalette {
	window := walk.Color(win.GetSysColor(win.COLOR_WINDOW))
	text := walk.Color(win.GetSysColor(win.COLOR_WINDOWTEXT))
	highlight := walk.Color(win.GetSysColor(win.COLOR_HIGHLIGHT))
	return themePalette{
		HighContrast:  true,
		Bg:            window,
		Surface:       window,
		Field:         window,
		Border:        text,
		BorderStrong:  text,
		Text:          text,
		Dim:           text,
		Disabled:      walk.Color(win.GetSysColor(win.COLOR_GRAYTEXT)),
		Accent:        highlight,
		AccentHover:   highlight,
		AccentPressed: highlight,
		AccentText:    walk.Color(win.GetSysColor(win.COLOR_HIGHLIGHTTEXT)),
		Hover:         highlight,
		Active:        highlight,
		Success:       text,
		Warning:       text,
		Danger:        text,
		VideoBg:       window,
		Placeholder:   text,
		BarBg:         window,
		BarBorder:     text,
		BarText:       text,
		BarHover:      highlight,
	}
}

// systemPrefersDark 读取系统「应用主题」设置，缺省按浅色处理。
func systemPrefersDark() bool { return winui.SystemPrefersDark() }

var (
	treeNotifyMu    sync.Mutex
	treeNotifyPrev  = map[win.HWND]uintptr{}
	treeNotifyChild = map[win.HWND]win.HWND{}
	treeHoverItems  = map[win.HWND]uintptr{}
	treeHoverBound  = map[win.HWND]bool{}

	treeSelBg   = walk.RGB(0x4C, 0x9A, 0xFF)
	treeSelText = walk.RGB(0xFF, 0xFF, 0xFF)
)

var treeWndProcPtr = syscall.NewCallback(treeNotifyProc)

// nmTreeCustomDraw 对应 NMTVCUSTOMDRAW（lxn/win 未提供该结构）。
type nmTreeCustomDraw struct {
	win.NMCUSTOMDRAW
	ClrText   win.COLORREF
	ClrTextBk win.COLORREF
	ILevel    int32
}

// installTreeFullRowSelect 用 custom draw 实现 TreeView 整行选中。
// SysTreeView32 没有 ListView 那样的 FULLROWSELECT 原生样式。
// WM_NOTIFY 由父窗口接收，因此子类化父容器而不是树本身。
func installTreeFullRowSelect(tv *walk.TreeView) {
	parent := tv.Parent()
	if parent == nil {
		return
	}
	h := parent.Handle()
	treeNotifyMu.Lock()
	_, ok := treeNotifyPrev[h]
	treeNotifyChild[h] = tv.Handle()
	treeNotifyMu.Unlock()
	if ok {
		bindTreeHover(tv)
		return
	}
	prev := win.SetWindowLongPtr(h, win.GWLP_WNDPROC, treeWndProcPtr)
	treeNotifyMu.Lock()
	treeNotifyPrev[h] = prev
	treeNotifyMu.Unlock()
	bindTreeHover(tv)
}

type treeHitTestInfo struct {
	point win.POINT
	flags uint32
	item  uintptr
}

func bindTreeHover(tv *walk.TreeView) {
	h := tv.Handle()
	treeNotifyMu.Lock()
	if treeHoverBound[h] {
		treeNotifyMu.Unlock()
		return
	}
	treeHoverBound[h] = true
	treeNotifyMu.Unlock()

	tv.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		info := treeHitTestInfo{point: win.POINT{X: int32(x), Y: int32(y)}}
		item := win.SendMessage(h, win.TVM_HITTEST, 0, uintptr(unsafe.Pointer(&info)))
		setTreeHover(h, item)
	})
	// 离开控件由系统 MouseLeave 通知清理；上一版在每次移动时挂 250ms 定时器，
	// 鼠标扫过列表会不断叠加定时器并触发整表重绘，看起来就是持续闪烁。
	installMouseLeaveHandler(h, func() {
		if !tv.IsDisposed() {
			setTreeHover(h, 0)
		}
	})
}

func setTreeHover(hwnd win.HWND, item uintptr) {
	treeNotifyMu.Lock()
	old := treeHoverItems[hwnd]
	if old == item {
		treeNotifyMu.Unlock()
		return
	}
	treeHoverItems[hwnd] = item
	treeNotifyMu.Unlock()
	// 只重绘进入/离开悬停的两行。整棵控件失效会让鼠标扫过时反复重绘整表，
	// 原生 TreeView 不做双缓冲，看起来就是列表持续闪烁。
	invalidateTreeItem(hwnd, old)
	invalidateTreeItem(hwnd, item)
}

// invalidateTreeItem 失效单个树节点所在整行；节点已不存在时退回整表重绘。
func invalidateTreeItem(hwnd win.HWND, item uintptr) {
	if item == 0 || hwnd == 0 {
		return
	}
	// TVM_GETITEMRECT 的 wParam 为 TRUE 时返回整行矩形，lParam 的 RECT.left 传入节点句柄。
	rc := win.RECT{Left: int32(item)}
	if win.SendMessage(hwnd, win.TVM_GETITEMRECT, 1, uintptr(unsafe.Pointer(&rc))) == 0 {
		win.InvalidateRect(hwnd, nil, false)
		return
	}
	win.InvalidateRect(hwnd, &rc, false)
}

func treeNotifyProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == win.WM_NOTIFY && lParam != 0 {
		nm := (*win.NMHDR)(unsafe.Pointer(lParam))
		treeNotifyMu.Lock()
		child := treeNotifyChild[hwnd]
		prev := treeNotifyPrev[hwnd]
		treeNotifyMu.Unlock()
		if child != 0 && nm.HwndFrom == child && nm.Code == win.NM_CUSTOMDRAW {
			cd := (*nmTreeCustomDraw)(unsafe.Pointer(lParam))
			switch cd.DwDrawStage {
			case win.CDDS_PREPAINT:
				return win.CDRF_NOTIFYITEMDRAW
			case win.CDDS_ITEMPREPAINT:
				treeNotifyMu.Lock()
				hovered := treeHoverItems[child] == cd.DwItemSpec
				treeNotifyMu.Unlock()
				// 整行铺底：原生 TreeView 只重绘文字区域，悬停/选中切换后
				// 旧底色会残留在文字框外，鼠标扫过时看起来就是一块块闪烁。
				row := win.RECT{Top: cd.Rc.Top, Bottom: cd.Rc.Bottom}
				if probe := (win.RECT{Left: int32(cd.DwItemSpec)}); win.SendMessage(
					nm.HwndFrom, win.TVM_GETITEMRECT, 1, uintptr(unsafe.Pointer(&probe))) != 0 {
					row = probe
				}
				bg, fg := activePalette.Surface, activePalette.Text
				if cd.UItemState&win.CDIS_SELECTED != 0 {
					bg, fg = treeSelBg, treeSelText
					// 清掉选中标志，避免系统再画一层宽度只覆盖文字的底色。
					cd.UItemState &^= win.CDIS_SELECTED
				} else if hovered {
					bg = activePalette.Hover
				}
				var rc win.RECT
				win.GetClientRect(nm.HwndFrom, &rc)
				view.FillRect(windows.Handle(cd.Hdc), 0, int(row.Top),
					int(rc.Right), int(row.Bottom-row.Top), uint32(bg))
				cd.ClrText = win.COLORREF(fg)
				cd.ClrTextBk = win.COLORREF(bg)
				return win.CDRF_NEWFONT
			}
		}
		if prev == 0 {
			return win.DefWindowProc(hwnd, msg, wParam, lParam)
		}
		return win.CallWindowProc(prev, hwnd, msg, wParam, lParam)
	}
	treeNotifyMu.Lock()
	prev := treeNotifyPrev[hwnd]
	if msg == win.WM_NCDESTROY {
		delete(treeNotifyPrev, hwnd)
		if child := treeNotifyChild[hwnd]; child != 0 {
			delete(treeHoverItems, child)
			delete(treeHoverBound, child)
		}
		delete(treeNotifyChild, hwnd)
	}
	treeNotifyMu.Unlock()
	if prev == 0 {
		return win.DefWindowProc(hwnd, msg, wParam, lParam)
	}
	return win.CallWindowProc(prev, hwnd, msg, wParam, lParam)
}

// setTreeSelectionColors 在切换主题时同步整行选中的配色。
func setTreeSelectionColors(bg, fg walk.Color) {
	treeSelBg, treeSelText = bg, fg
}

// setCueBanner 设置输入框占位文字；与 Walk 默认实现不同，获得焦点时也保持显示。
func setCueBanner(le *walk.LineEdit, text string) {
	p, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	le.SendMessage(win.EM_SETCUEBANNER, 1, uintptr(unsafe.Pointer(p)))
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
	winui.SetAppDarkMode(p.Dark && !p.HighContrast)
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
		a.sessGrip.Invalidate()
	}
	for _, s := range a.sessions {
		if s.remote != nil {
			s.remote.Invalidate()
		}
	}
	// 统一字体后强制重排一次，避免 Show 之后设置字体留下过期布局。
	a.mw.RequestLayout()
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
		case "card", "topbar", "commandbar":
			return p.Surface
		case "accent":
			return p.Accent
		case "divider", "outline":
			// outline 作为 1px 描边容器，内部再放 card。
			return p.Border
		case "field":
			// 输入框外框 Composite 填充边框色，内嵌 LineEdit 四周留出 1px 描边。
			return p.Border
		case "search":
			// 搜索框自行绘制圆角描边，底色与所在工作台一致。
			return p.Surface
		case "bar":
			// 悬浮工具条覆盖在远程画面上，始终保持深色。
			return p.BarBg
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

// fieldBg 输入框底色：只读字段用一层更浅的底色区分，文字颜色保持不变。
func fieldBg(p themePalette, readOnly bool) walk.Color {
	if readOnly {
		return p.Hover
	}
	return p.Field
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

// fontSetter 由 Walk 控件包装类型实现，便于统一设置界面字体。
type fontSetter interface {
	Font() *walk.Font
	SetFont(*walk.Font)
}

var (
	uiFontBody    *walk.Font
	uiFontSection *walk.Font
)

// uiFont 返回指定角色使用的界面字体。Walk 默认 8pt "MS Shell Dlg 2"，
// 中文环境下字形与自绘文字不一致，统一为微软雅黑。
func uiFont(section bool) *walk.Font {
	if uiFontBody == nil {
		if f, err := walk.NewFont("Microsoft YaHei UI", 9, 0); err == nil {
			uiFontBody = f
		}
		if f, err := walk.NewFont("Microsoft YaHei UI", 10, 0); err == nil {
			uiFontSection = f
		}
	}
	if section && uiFontSection != nil {
		return uiFontSection
	}
	return uiFontBody
}

// applyUIFont 设置原生控件的界面字体；字体未变化时不重复设置，避免反复触发排版。
func applyUIFont(w walk.Window) {
	fs, ok := w.(fontSetter)
	if !ok {
		return
	}
	section := false
	if lbl, ok := w.(*walk.Label); ok {
		section = lbl.Name() == "section"
	}
	f := uiFont(section)
	if f == nil || fs.Font() == f {
		return
	}
	fs.SetFont(f)
}

// themeWidget 按控件类型应用背景/文字色。
func themeWidget(w walk.Window, p themePalette) {
	applyUIFont(w)
	switch c := w.(type) {
	case *walk.TreeView:
		c.SetBackground(themeBrush(p.Surface))
		removeEditEdges(c.Handle())
		win.SendMessage(c.Handle(), win.TVM_SETBKCOLOR, 0, uintptr(p.Surface))
		win.SendMessage(c.Handle(), win.TVM_SETTEXTCOLOR, 0, uintptr(p.Text))
		// 悬停整行由自定义绘制填充，单缓冲下整表重绘会闪；改用系统自带的双缓冲。
		win.SendMessage(c.Handle(), win.TVM_SETEXTENDEDSTYLE,
			win.TVS_EX_DOUBLEBUFFER, win.TVS_EX_DOUBLEBUFFER)
		// 自定义整行绘制在悬停切换时仍可能露出擦除过程：再加窗口合成，
		// 由 DWM 整帧离屏绘制后一次贴回，彻底消除残留与闪烁。
		if ex := win.GetWindowLong(c.Handle(), win.GWL_EXSTYLE); ex&win.WS_EX_COMPOSITED == 0 {
			win.SetWindowLong(c.Handle(), win.GWL_EXSTYLE, ex|win.WS_EX_COMPOSITED)
			win.SetWindowPos(c.Handle(), 0, 0, 0, 0, 0,
				win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_NOACTIVATE|win.SWP_FRAMECHANGED)
		}
		// 行高 30、缩进 16、整行选中：贴近现代列表的呼吸感。
		c.SetItemHeight(walk.IntFrom96DPI(30, c.DPI()))
		win.SendMessage(c.Handle(), win.TVM_SETINDENT, uintptr(walk.IntFrom96DPI(16, c.DPI())), 0)
		setTreeSelectionColors(p.Accent, p.AccentText)
		installTreeFullRowSelect(c)
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.TableView:
		c.SetBackground(themeBrush(p.Surface))
		win.SendMessage(c.Handle(), win.LVM_SETEXTENDEDLISTVIEWSTYLE,
			win.LVS_EX_DOUBLEBUFFER, win.LVS_EX_DOUBLEBUFFER)
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.LineEdit:
		// 只读字段换一层底色，避免与可编辑输入框看起来一样。
		c.SetBackground(themeBrush(fieldBg(p, c.ReadOnly())))
		c.SetTextColor(p.Text)
		removeEditEdges(c.Handle())
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.TextEdit:
		c.SetBackground(themeBrush(p.Field))
		c.SetTextColor(p.Text)
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.ComboBox:
		// 原生下拉框的列表与滚动条由系统绘制，单独套用原生深色主题。
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
		return
	case *walk.ScrollView:
		c.SetBackground(themeBrush(p.Bg))
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.Label:
		// 透明背景让标签自动融入所在卡片，避免深色模式出现色块。
		c.SetBackground(walk.NullBrush())
		switch c.Name() {
		case "section":
			c.SetTextColor(p.Accent)
		case "link":
			c.SetTextColor(p.Accent)
		case "dim":
			c.SetTextColor(p.Dim)
		case "error":
			c.SetTextColor(p.Danger)
		default:
			c.SetTextColor(p.Text)
		}
	case *walk.Composite:
		c.SetBackground(themeBrush(effectiveBg(c, p)))
		if c.Name() == "search" {
			// 搜索框的圆角描边由子类化的背景绘制完成，换主题后必须重绘。
			c.Invalidate()
		}
	case *walk.MainWindow:
		c.SetBackground(themeBrush(p.Bg))
		winui.DarkFrame(uintptr(c.Handle()), p.Dark)
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.Dialog:
		c.SetBackground(themeBrush(p.Bg))
		winui.DarkFrame(uintptr(c.Handle()), p.Dark)
		winui.ApplyTheme(uintptr(c.Handle()), p.Dark)
	case *walk.GroupBox:
		c.SetBackground(themeBrush(effectiveBg(c, p)))
	case *walk.ProgressBar:
		// 进度条按主题着色，避免深色界面里出现亮色系统底槽。
		win.SendMessage(c.Handle(), win.PBM_SETBKCOLOR, 0, uintptr(p.Field))
		win.SendMessage(c.Handle(), win.PBM_SETBARCOLOR, 0, uintptr(p.Accent))
	case *flatButton:
		// 自绘按钮按 activePalette 取色，切换主题后必须重绘，否则沿用旧配色。
		_ = c.Invalidate()
	case *flatCheck:
		_ = c.Invalidate()
	case *flatSelect:
		_ = c.Invalidate()
	case *brandWidget:
		_ = c.Invalidate()
	case *statusPill:
		_ = c.Invalidate()
	case *emptyStateView:
		_ = c.Invalidate()
	case *barDivider:
		_ = c.Invalidate()
	default:
		// 原生按钮/下拉框/复选框自行绘制，跳过以免破坏系统主题。
		switch w.(type) {
		case *walk.PushButton, *walk.ComboBox, *walk.CheckBox, *walk.RadioButton,
			*walk.StatusBar:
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

	text        string
	icon        string
	iconSize    int // 逻辑像素，0 表示默认 16
	primary     bool
	overlay     bool // 深色悬浮工具条上的浅色按钮
	menu        bool // 菜单栏按钮：静止时无底色无描边，悬停/展开才着色
	menuOpen    bool
	enabled     bool
	hoverAmount float64
	pressed     bool
	onClick     func()
}

func newFlatButton(parent walk.Container, text string, primary bool, onClick func()) (*flatButton, error) {
	return newFlatButtonSized(parent, text, primary, 100, 36, onClick)
}

// SetPrimary 切换强调色样式；标签页用它表示当前会话。
func (b *flatButton) SetPrimary(on bool) {
	if b.primary == on {
		return
	}
	b.primary = on
	b.Invalidate()
}

// newFlatButtonSized 创建指定尺寸的扁平按钮，供会话工具条等紧凑布局使用。
func newFlatButtonSized(parent walk.Container, text string, primary bool, width, height int, onClick func()) (*flatButton, error) {
	return newFlatButtonStyle(parent, text, primary, false, width, height, onClick)
}

// newMenuButton 创建菜单栏按钮：静止状态与命令栏同色且无描边，
// 悬停与菜单展开时只填充浅色底，避免顶部菜单看起来像一排立体按钮。
func newMenuButton(parent walk.Container, text string, width, height int, onClick func()) (*flatButton, error) {
	b, err := newFlatButtonStyle(parent, text, false, false, width, height, onClick)
	if err != nil {
		return nil, err
	}
	b.menu = true
	return b, nil
}

// newOverlayButtonSized 创建悬浮工具条上的深色按钮。
func newOverlayButtonSized(parent walk.Container, text string, width, height int, onClick func()) (*flatButton, error) {
	return newFlatButtonStyle(parent, text, false, true, width, height, onClick)
}

// newOverlayIconButton 创建悬浮工具条上的纯图标按钮（悬停提示补充语义）。
func newOverlayIconButton(parent walk.Container, icon string, width, height int, tooltip string, onClick func()) (*flatButton, error) {
	b, err := newFlatButtonStyle(parent, "", false, true, width, height, onClick)
	if err != nil {
		return nil, err
	}
	b.icon = icon
	_ = b.SetToolTipText(tooltip)
	return b, nil
}

// newFlatButtonIconSized 创建带左侧矢量图标的扁平按钮。
func newFlatButtonIconSized(parent walk.Container, text, icon string, primary bool, width, height int, onClick func()) (*flatButton, error) {
	b, err := newFlatButtonStyle(parent, text, primary, false, width, height, onClick)
	if err != nil {
		return nil, err
	}
	b.icon = icon
	return b, nil
}

// newFlatIconButton 创建纯图标按钮（悬停显示提示）。
func newFlatIconButton(parent walk.Container, icon string, width, height int, tooltip string, onClick func()) (*flatButton, error) {
	b, err := newFlatButtonStyle(parent, "", false, false, width, height, onClick)
	if err != nil {
		return nil, err
	}
	b.icon = icon
	_ = b.SetToolTipText(tooltip)
	return b, nil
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
	if text != "" {
		_ = cw.Accessibility().SetName(text)
	}

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		b.setHovered(true)
	})
	installMouseLeaveHandler(cw.Handle(), func() {
		if !cw.IsDisposed() {
			b.setHovered(false)
		}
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
	cw.KeyDown().Attach(func(key walk.Key) {
		if !b.enabled || (key != walk.KeySpace && key != walk.KeyReturn) || b.pressed {
			return
		}
		b.pressed = true
		cw.Invalidate()
	})
	cw.KeyUp().Attach(func(key walk.Key) {
		if key != walk.KeySpace && key != walk.KeyReturn {
			return
		}
		wasPressed := b.pressed
		b.pressed = false
		cw.Invalidate()
		if wasPressed && b.enabled && b.onClick != nil {
			b.onClick()
		}
	})
	installFocusRedraw(cw.Handle())
	return b, nil
}

// drawIcon 在 size×size 区域内按 24×24 网格绘制矢量图标。
func drawIcon(hdc windows.Handle, name string, x, y, size int, color uint32) {
	if size <= 0 {
		return
	}
	px := func(v int) int { return x + v*size/24 }
	py := func(v int) int { return y + v*size/24 }
	stroke := size / 11
	if stroke < 1 {
		stroke = 1
	}
	switch name {
	case "plus":
		view.DrawLine(hdc, px(12), py(5), px(12), py(19), stroke, color)
		view.DrawLine(hdc, px(5), py(12), px(19), py(12), stroke, color)
	case "folder":
		view.DrawPolyline(hdc, []view.Point{
			{px(3), py(19)}, {px(3), py(6)}, {px(9), py(6)}, {px(11), py(9)},
			{px(21), py(9)}, {px(21), py(19)}, {px(3), py(19)},
		}, stroke, color)
		view.DrawLine(hdc, px(15), py(11), px(15), py(17), stroke, color)
		view.DrawLine(hdc, px(12), py(14), px(18), py(14), stroke, color)
	case "file":
		view.DrawPolyline(hdc, []view.Point{
			{px(6), py(3)}, {px(14), py(3)}, {px(19), py(8)}, {px(19), py(21)},
			{px(6), py(21)}, {px(6), py(3)},
		}, stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(14), py(3)}, {px(14), py(8)}, {px(19), py(8)}}, stroke, color)
	case "settings":
		for _, ly := range []int{7, 12, 17} {
			view.DrawLine(hdc, px(4), py(ly), px(20), py(ly), stroke, color)
		}
		r := size / 10
		if r < 1 {
			r = 1
		}
		view.FillCircle(hdc, px(9), py(7), r, color)
		view.FillCircle(hdc, px(15), py(12), r, color)
		view.FillCircle(hdc, px(7), py(17), r, color)
	case "search":
		view.StrokeCircle(hdc, px(10), py(10), size*6/24, stroke, color)
		view.DrawLine(hdc, px(15), py(15), px(20), py(20), stroke, color)
	case "chevron":
		view.DrawPolyline(hdc, []view.Point{{px(7), py(10)}, {px(12), py(15)}, {px(17), py(10)}}, stroke, color)
	case "monitor":
		view.StrokeRoundRect(hdc, px(3), py(4), px(21)-px(3), py(17)-py(4), size*2/24, stroke, color)
		view.DrawLine(hdc, px(12), py(17), px(12), py(20), stroke, color)
		view.DrawLine(hdc, px(8), py(20), px(16), py(20), stroke, color)
	case "link":
		// 两节链条：配对码直连入口。
		view.StrokeRoundRect(hdc, px(2), py(9), px(11)-px(2), py(15)-py(9), size*3/24, stroke, color)
		view.StrokeRoundRect(hdc, px(13), py(9), px(22)-px(13), py(15)-py(9), size*3/24, stroke, color)
		view.DrawLine(hdc, px(10), py(12), px(14), py(12), stroke, color)
	case "close":
		view.DrawLine(hdc, px(6), py(6), px(18), py(18), stroke, color)
		view.DrawLine(hdc, px(18), py(6), px(6), py(18), stroke, color)
	case "grid":
		for _, gx := range []int{4, 13} {
			for _, gy := range []int{4, 13} {
				view.StrokeRoundRect(hdc, px(gx), py(gy), size*7/24, size*7/24, size/24, stroke, color)
			}
		}
	case "list":
		for _, ly := range []int{6, 12, 18} {
			view.FillCircle(hdc, px(5), py(ly), stroke, color)
			view.DrawLine(hdc, px(9), py(ly), px(20), py(ly), stroke, color)
		}
	case "download":
		view.DrawLine(hdc, px(12), py(4), px(12), py(15), stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(7), py(11)}, {px(12), py(16)}, {px(17), py(11)}}, stroke, color)
		view.DrawLine(hdc, px(5), py(20), px(19), py(20), stroke, color)
	case "upload":
		view.DrawLine(hdc, px(12), py(20), px(12), py(9), stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(7), py(13)}, {px(12), py(8)}, {px(17), py(13)}}, stroke, color)
		view.DrawLine(hdc, px(5), py(4), px(19), py(4), stroke, color)
	case "play":
		view.DrawPolyline(hdc, []view.Point{{px(8), py(5)}, {px(18), py(12)}, {px(8), py(19)}, {px(8), py(5)}}, stroke, color)
	case "info":
		view.StrokeCircle(hdc, px(12), py(12), size*9/24, stroke, color)
		view.FillCircle(hdc, px(12), py(8), stroke, color)
		view.DrawLine(hdc, px(12), py(11), px(12), py(17), stroke, color)
	case "check":
		view.DrawPolyline(hdc, []view.Point{{px(5), py(12)}, {px(10), py(17)}, {px(19), py(7)}}, stroke, color)
	case "warning":
		view.DrawPolyline(hdc, []view.Point{{px(12), py(4)}, {px(21), py(19)}, {px(3), py(19)}, {px(12), py(4)}}, stroke, color)
		view.DrawLine(hdc, px(12), py(9), px(12), py(14), stroke, color)
		view.FillCircle(hdc, px(12), py(17), stroke, color)
	case "error":
		view.StrokeCircle(hdc, px(12), py(12), size*9/24, stroke, color)
		view.DrawLine(hdc, px(8), py(8), px(16), py(16), stroke, color)
		view.DrawLine(hdc, px(16), py(8), px(8), py(16), stroke, color)
	case "history":
		view.StrokeCircle(hdc, px(12), py(12), size*9/24, stroke, color)
		view.DrawLine(hdc, px(12), py(7), px(12), py(12), stroke, color)
		view.DrawLine(hdc, px(12), py(12), px(16), py(14), stroke, color)
	case "edit":
		view.DrawLine(hdc, px(6), py(18), px(17), py(7), stroke, color)
		view.DrawLine(hdc, px(5), py(20), px(9), py(19), stroke, color)
		view.DrawLine(hdc, px(16), py(6), px(19), py(9), stroke, color)
	case "trash":
		view.DrawPolyline(hdc, []view.Point{{px(7), py(8)}, {px(8), py(20)}, {px(16), py(20)}, {px(17), py(8)}}, stroke, color)
		view.DrawLine(hdc, px(5), py(6), px(19), py(6), stroke, color)
		view.DrawLine(hdc, px(9), py(4), px(15), py(4), stroke, color)
		view.DrawLine(hdc, px(10), py(10), px(10), py(17), stroke, color)
		view.DrawLine(hdc, px(14), py(10), px(14), py(17), stroke, color)
	case "refresh":
		view.StrokeCircle(hdc, px(12), py(12), size*8/24, stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(13), py(3)}, {px(19), py(4)}, {px(18), py(10)}}, stroke, color)
	case "keyboard":
		view.StrokeRoundRect(hdc, px(3), py(6), px(21)-px(3), py(18)-py(6), size/8, stroke, color)
		for _, x := range []int{7, 11, 15, 19} {
			view.FillCircle(hdc, px(x), py(10), stroke/2+1, color)
		}
		view.DrawLine(hdc, px(8), py(14), px(16), py(14), stroke, color)
	case "lock":
		view.StrokeRoundRect(hdc, px(5), py(11), px(19)-px(5), py(20)-py(11), size/8, stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(8), py(11)}, {px(8), py(7)}, {px(12), py(4)}, {px(16), py(7)}, {px(16), py(11)}}, stroke, color)
		view.FillCircle(hdc, px(12), py(15), stroke/2+1, color)
	case "volume":
		// 扬声器：箱体 + 两道声波。
		view.DrawPolyline(hdc, []view.Point{
			{px(4), py(9)}, {px(7), py(9)}, {px(12), py(5)}, {px(12), py(19)},
			{px(7), py(15)}, {px(4), py(15)}, {px(4), py(9)},
		}, stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(15), py(9)}, {px(17), py(12)}, {px(15), py(15)}}, stroke, color)
		view.DrawPolyline(hdc, []view.Point{{px(18), py(7)}, {px(21), py(12)}, {px(18), py(17)}}, stroke, color)
	case "mute":
		// 扬声器 + 关闭叉号。
		view.DrawPolyline(hdc, []view.Point{
			{px(4), py(9)}, {px(7), py(9)}, {px(12), py(5)}, {px(12), py(19)},
			{px(7), py(15)}, {px(4), py(15)}, {px(4), py(9)},
		}, stroke, color)
		view.DrawLine(hdc, px(15), py(9), px(21), py(15), stroke, color)
		view.DrawLine(hdc, px(21), py(9), px(15), py(15), stroke, color)
	case "record":
		view.FillCircle(hdc, px(12), py(12), size*5/24, color)
	case "stop":
		view.FillRect(hdc, px(6), py(6), px(18)-px(6), px(18)-py(6), color)
	case "more":
		r := size / 18
		if r < 2 {
			r = 2
		}
		for _, mx := range []int{6, 12, 18} {
			view.FillCircle(hdc, px(mx), py(12), r, color)
		}
	}
}

// barDivider 悬浮工具条中的分组分隔线。
type barDivider struct{ *walk.CustomWidget }

func newBarDivider(parent walk.Container) (*barDivider, error) {
	d := &barDivider{}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, d.paint)
	if err != nil {
		return nil, err
	}
	d.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	_ = cw.SetMinMaxSize(walk.Size{Width: 1, Height: 20}, walk.Size{Width: 1, Height: 20})
	return d, nil
}

func (d *barDivider) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := d.ClientBoundsPixels()
	h := int(cb.Height)
	line := walk.IntFrom96DPI(16, canvas.DPI())
	y := (h - line) / 2
	view.FillRect(windows.Handle(canvas.HDC()), 0, y, 1, line, uint32(p.BarBorder))
	return nil
}

// brandWidget 顶部工作台的品牌区：集成 Logo、产品名与副标题。
type brandWidget struct {
	*walk.CustomWidget
}

func newBrandWidget(parent walk.Container) (*brandWidget, error) {
	b := &brandWidget{}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, b.paint)
	if err != nil {
		return nil, err
	}
	b.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	return b, nil
}

func (b *brandWidget) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := b.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	dpi := canvas.DPI()
	view.FillRect(hdc, 0, 0, w, h, uint32(effectiveBg(b.Parent(), p)))

	logo := 26 * dpi / 96
	ly := (h - logo) / 2
	view.FillRoundRect(hdc, 0, ly, logo, logo, radiusCard*dpi/96, uint32(p.Accent), uint32(p.Accent))
	drawIcon(hdc, "monitor", 4*dpi/96, ly+4*dpi/96, logo-8*dpi/96, uint32(p.AccentText))

	tx := logo + 8*dpi/96
	titleH := h * 9 / 16
	view.DrawTextLeftWeight(hdc, tx, -1, w-tx, titleH+1, fontHeading*dpi/96, "FarDesk", uint32(p.Text), 600)
	view.DrawTextLeft(hdc, tx, titleH-2*dpi/96, w-tx, h-titleH+2*dpi/96, fontCaption*dpi/96, i18n.T("app.subtitle"), uint32(p.Dim))
	return nil
}

// 信息栏可点击指标。Label 是静态控件：SS_NOTIFY 只会把 STN_CLICKED 发给父窗口，
// Walk 的 MouseUp/MouseMove 事件不会触发，因此直接子类化静态控件自身的窗口过程。
var handCursor = win.LoadCursor(0, win.MAKEINTRESOURCE(win.IDC_HAND))

type labelClick struct {
	orig uintptr
	fn   func()
}

var (
	labelClickMu   sync.Mutex
	labelClickProc uintptr
	labelClicks    = map[syscall.Handle]*labelClick{}
)

// makeLabelClickable 让标签可点击，用于底部信息栏的会话指标。
func makeLabelClickable(label *walk.Label, fn func()) {
	if label == nil || fn == nil {
		return
	}
	h := syscall.Handle(label.Handle())
	labelClickMu.Lock()
	defer labelClickMu.Unlock()
	if st, ok := labelClicks[h]; ok {
		st.fn = fn
		return
	}
	if labelClickProc == 0 {
		labelClickProc = syscall.NewCallback(labelClickWndProc)
	}
	orig := win.SetWindowLongPtr(win.HWND(h), win.GWLP_WNDPROC, labelClickProc)
	labelClicks[h] = &labelClick{orig: orig, fn: fn}
}

func labelClickWndProc(hwnd syscall.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	labelClickMu.Lock()
	st := labelClicks[hwnd]
	labelClickMu.Unlock()
	if st == nil {
		return win.DefWindowProc(win.HWND(hwnd), msg, wParam, lParam)
	}
	switch msg {
	case win.WM_LBUTTONUP:
		if st.fn != nil {
			st.fn()
		}
		return 0
	case win.WM_SETCURSOR:
		win.SetCursor(handCursor)
		return 1
	}
	if st.orig != 0 {
		return win.CallWindowProc(st.orig, win.HWND(hwnd), msg, wParam, lParam)
	}
	return win.DefWindowProc(win.HWND(hwnd), msg, wParam, lParam)
}

// barGrip 悬浮工具条左侧的拖动手柄：自绘 2×3 圆点，
// 不依赖字体里是否存在「≡」这类符号，避免出现方块占位。
type barGrip struct {
	*walk.CustomWidget
}

func newBarGrip(parent walk.Container) (*barGrip, error) {
	g := &barGrip{}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, g.paint)
	if err != nil {
		return nil, err
	}
	g.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	_ = cw.SetMinMaxSize(walk.Size{Width: 20, Height: 32}, walk.Size{Width: 20, Height: 32})
	return g, nil
}

func (g *barGrip) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := g.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	view.FillRect(hdc, 0, 0, w, h, uint32(p.BarBg))
	dpi := canvas.DPI()
	dot := 2 * dpi / 96
	if dot < 2 {
		dot = 2
	}
	gap := 3 * dpi / 96
	cx := (w - (2*dot + gap)) / 2
	cy := (h - (3*dot + 2*gap)) / 2
	for col := 0; col < 2; col++ {
		for row := 0; row < 3; row++ {
			view.FillRect(hdc, cx+col*(dot+gap), cy+row*(dot+gap), dot, dot, uint32(p.Dim))
		}
	}
	return nil
}

// statusText 底部信息栏左侧的状态文字。
// Walk 的左对齐 static 不会随容器增长，长状态只能截断；自绘控件可以吃满剩余宽度，
// 需要时按省略号截断。
type statusText struct {
	*walk.CustomWidget
	text string
}

func newStatusText(parent walk.Container) (*statusText, error) {
	s := &statusText{}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, s.paint)
	if err != nil {
		return nil, err
	}
	s.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	return s, nil
}

// SetText 更新状态文字。
func (s *statusText) SetText(text string) {
	if s.text == text {
		return
	}
	s.text = text
	s.Invalidate()
}

func (s *statusText) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := s.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	view.FillRect(hdc, 0, 0, w, h, uint32(effectiveBg(s.Parent(), p)))
	view.DrawTextLeft(hdc, 0, 0, w, h, fontBody*canvas.DPI()/96, s.text, uint32(p.Text))
	return nil
}

// statusPill 顶部工作台的在线状态胶囊。
type statusPill struct {
	*walk.CustomWidget

	online int
	total  int
}

func newStatusPill(parent walk.Container) (*statusPill, error) {
	s := &statusPill{}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, s.paint)
	if err != nil {
		return nil, err
	}
	s.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	return s, nil
}

// SetStats 更新在线/总数并重绘。
func (s *statusPill) SetStats(online, total int) {
	if s.online == online && s.total == total {
		return
	}
	s.online, s.total = online, total
	s.Invalidate()
}

func (s *statusPill) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := s.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	dpi := canvas.DPI()
	view.FillRect(hdc, 0, 0, w, h, uint32(effectiveBg(s.Parent(), p)))

	pillH := 24 * dpi / 96
	y := (h - pillH) / 2
	view.FillRoundRect(hdc, 0, y, w, pillH, pillH/2, uint32(p.Hover), uint32(p.Border))

	dot := 8 * dpi / 96
	cx := 12 * dpi / 96
	dotColor := p.Dim
	if s.online > 0 {
		dotColor = p.Success
	}
	view.FillCircle(hdc, cx, h/2, dot/2, uint32(dotColor))

	textX := cx + dot/2 + 6*dpi/96
	text := i18n.T("home.stats", "online", fmt.Sprint(s.online), "total", fmt.Sprint(s.total))
	view.DrawTextLeft(hdc, textX, 0, w-textX-8*dpi/96, h, fontBody*dpi/96, text, uint32(p.Text))
	return nil
}

// searchField 主窗口搜索框：自绘圆角描边与放大镜，内部仍是原生 LineEdit。
// Walk 的 Composite 只能填充单色底，这里子类化其 WM_ERASEBKGND，
// 既保留原生输入法/选中/键盘行为，又得到单层圆角外观（不再内外两层框）。
type searchField struct {
	frame *walk.Composite
	edit  *walk.LineEdit
}

var (
	searchFieldMu   sync.Mutex
	searchFields    = map[win.HWND]*searchField{}
	searchFieldPrev = map[win.HWND]uintptr{}
)

var searchFieldProc = syscall.NewCallback(searchFieldWndProc)

// newSearchField 创建搜索框：外层是自绘圆角容器，内嵌无边框输入框。
func newSearchField(parent walk.Container, cue string) (*walk.Composite, *walk.LineEdit, error) {
	frame, err := walk.NewComposite(parent)
	if err != nil {
		return nil, nil, err
	}
	frame.SetName("search")
	box := walk.NewHBoxLayout()
	// 左侧 30px 留给放大镜；四周留 4px，让输入框的直角落在圆角填充内，不会切到描边。
	box.SetMargins(walk.Margins{HNear: 30, VNear: 4, HFar: 4, VFar: 4})
	box.SetSpacing(0)
	frame.SetLayout(box)
	if err := frame.SetMinMaxSize(walk.Size{Width: 180, Height: 32}, walk.Size{Width: 260, Height: 32}); err != nil {
		return nil, nil, err
	}

	edit, err := walk.NewLineEdit(frame)
	if err != nil {
		frame.Dispose()
		return nil, nil, err
	}
	removeEditEdges(edit.Handle())
	_ = edit.SetMinMaxSize(walk.Size{Width: 80, Height: 24}, walk.Size{Width: 400, Height: 24})
	setCueBanner(edit, cue)

	sf := &searchField{frame: frame, edit: edit}
	// WS_CLIPCHILDREN：背景只绘制子控件以外的区域（描边、圆角与图标），不会盖住输入框。
	style := win.GetWindowLong(frame.Handle(), win.GWL_STYLE)
	win.SetWindowLong(frame.Handle(), win.GWL_STYLE, style|win.WS_CLIPCHILDREN)
	prev := win.SetWindowLongPtr(frame.Handle(), win.GWLP_WNDPROC, searchFieldProc)
	searchFieldMu.Lock()
	searchFields[frame.Handle()] = sf
	searchFieldPrev[frame.Handle()] = prev
	searchFieldMu.Unlock()

	installFocusChangeHandler(edit.Handle(), func(bool) { frame.Invalidate() })
	frame.SizeChanged().Attach(func() { frame.Invalidate() })
	// 点击图标或描边留白处也把焦点交给输入框。
	frame.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button == walk.LeftButton {
			edit.SetFocus()
		}
	})
	return frame, edit, nil
}

func searchFieldWndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	searchFieldMu.Lock()
	sf := searchFields[hwnd]
	prev := searchFieldPrev[hwnd]
	if msg == win.WM_NCDESTROY {
		delete(searchFields, hwnd)
		delete(searchFieldPrev, hwnd)
	}
	searchFieldMu.Unlock()
	if sf != nil && msg == win.WM_ERASEBKGND {
		paintSearchField(sf, win.HDC(wParam))
		return 1
	}
	if prev == 0 {
		return win.DefWindowProc(hwnd, msg, wParam, lParam)
	}
	return win.CallWindowProc(prev, hwnd, msg, wParam, lParam)
}

func paintSearchField(sf *searchField, hdc win.HDC) {
	p := activePalette
	dpi := sf.frame.DPI()
	cb := sf.frame.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	if w <= 0 || h <= 0 {
		return
	}
	dc := windows.Handle(hdc)
	view.FillRect(dc, 0, 0, w, h, uint32(effectiveBg(sf.frame.Parent(), p)))
	border := p.Border
	if win.GetFocus() == sf.edit.Handle() {
		border = p.Accent
	}
	view.FillRoundRect(dc, 0, 0, w, h, radiusControl*dpi/96, uint32(p.Field), uint32(border))
	icon := 16 * dpi / 96
	drawIcon(dc, "search", 10*dpi/96, (h-icon)/2, icon, uint32(p.Dim))
}

// emptyStateView 设备卡片的空状态：居中图标 + 提示文字。
type emptyStateView struct {
	*walk.CustomWidget

	text string
}

func newEmptyStateView(parent walk.Container) (*emptyStateView, error) {
	e := &emptyStateView{}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, e.paint)
	if err != nil {
		return nil, err
	}
	e.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	return e, nil
}

// SetText 更新空状态提示。
func (e *emptyStateView) SetText(s string) {
	if e.text == s {
		return
	}
	e.text = s
	e.Invalidate()
}

func (e *emptyStateView) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := e.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	dpi := canvas.DPI()
	view.FillRect(hdc, 0, 0, w, h, uint32(p.Surface))

	iconSize := 64 * dpi / 96
	gap := 14 * dpi / 96
	textH := 24 * dpi / 96
	iy := (h - iconSize - gap - textH) / 2
	if iy < 8 {
		iy = 8
	}
	ix := (w - iconSize) / 2
	drawIcon(hdc, "monitor", ix, iy, iconSize, uint32(p.Dim))

	badge := 24 * dpi / 96
	bx := ix + iconSize - badge + 2*dpi/96
	by := iy + iconSize - badge + 2*dpi/96
	view.FillCircle(hdc, bx+badge/2, by+badge/2, badge/2, uint32(p.Accent))
	drawIcon(hdc, "plus", bx+badge/4, by+badge/4, badge/2, uint32(p.AccentText))

	view.DrawTextCentered(hdc, 0, iy+iconSize+gap, w, textH, fontEmphasis*dpi/96, e.text, uint32(p.Dim))
	return nil
}

var (
	focusPrevMu         sync.Mutex
	focusPrev           = map[win.HWND]uintptr{}
	focusLostHandlers   = map[win.HWND]func(){}
	focusChangeHandlers = map[win.HWND]func(bool){}
	mouseLeaveHandlers  = map[win.HWND]func(){}
	hiddenCursorWindows = map[win.HWND]bool{}
)

var focusWndProcPtr = syscall.NewCallback(focusWndProc)

// installFocusRedraw 让自绘控件在键盘焦点变化时重绘，用于显示焦点环。
func installFocusRedraw(hwnd win.HWND) {
	focusPrevMu.Lock()
	_, ok := focusPrev[hwnd]
	focusPrevMu.Unlock()
	if ok {
		return
	}
	prev := win.SetWindowLongPtr(hwnd, win.GWLP_WNDPROC, focusWndProcPtr)
	focusPrevMu.Lock()
	focusPrev[hwnd] = prev
	focusPrevMu.Unlock()
}

func installFocusLostHandler(hwnd win.HWND, handler func()) {
	installFocusRedraw(hwnd)
	focusPrevMu.Lock()
	focusLostHandlers[hwnd] = handler
	focusPrevMu.Unlock()
}

// installFocusChangeHandler 在控件获得/失去键盘焦点时回调（用于刷新外层自绘容器）。
func installFocusChangeHandler(hwnd win.HWND, handler func(bool)) {
	installFocusRedraw(hwnd)
	focusPrevMu.Lock()
	focusChangeHandlers[hwnd] = handler
	focusPrevMu.Unlock()
}

// installMouseLeaveHandler 在鼠标离开自绘控件时回调（Walk 未暴露 MouseLeave 事件）。
func installMouseLeaveHandler(hwnd win.HWND, handler func()) {
	installFocusRedraw(hwnd)
	focusPrevMu.Lock()
	mouseLeaveHandlers[hwnd] = handler
	focusPrevMu.Unlock()
}

// installHiddenCursor 让控件在客户区不显示系统箭头。
// 远程画面自己绘制目标机光标，系统箭头停在控制端物理位置会把两者叠在一起。
func installHiddenCursor(hwnd win.HWND) {
	installFocusRedraw(hwnd)
	focusPrevMu.Lock()
	hiddenCursorWindows[hwnd] = true
	focusPrevMu.Unlock()
}

func focusWndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == win.WM_SETFOCUS || msg == win.WM_KILLFOCUS {
		win.InvalidateRect(hwnd, nil, false)
	}
	focusPrevMu.Lock()
	prev := focusPrev[hwnd]
	onLostFocus := focusLostHandlers[hwnd]
	onFocusChange := focusChangeHandlers[hwnd]
	onMouseLeave := mouseLeaveHandlers[hwnd]
	hideCursor := hiddenCursorWindows[hwnd]
	if msg == win.WM_NCDESTROY {
		delete(focusPrev, hwnd)
		delete(focusLostHandlers, hwnd)
		delete(focusChangeHandlers, hwnd)
		delete(mouseLeaveHandlers, hwnd)
		delete(hiddenCursorWindows, hwnd)
	}
	focusPrevMu.Unlock()
	// 客户区内的光标由自己隐藏：直接把光标句柄置空并返回 TRUE，
	// 系统就不再设置类光标。不能改用「全透明位图光标」替代——无掩码的
	// 32bpp 透明位图会被画成一块不透明的黑色方块。
	if msg == win.WM_SETCURSOR && hideCursor && win.LOWORD(uint32(lParam)) == win.HTCLIENT {
		win.SetCursor(0)
		return 1
	}
	// 只有登记过离开通知的窗口才需要跟踪，避免给普通控件增加额外消息开销。
	if msg == win.WM_MOUSEMOVE && onMouseLeave != nil {
		// 每次进入客户区后系统只发送一次 WM_MOUSELEAVE，需要重新登记。
		win.TrackMouseEvent(&win.TRACKMOUSEEVENT{
			CbSize:    uint32(unsafe.Sizeof(win.TRACKMOUSEEVENT{})),
			DwFlags:   win.TME_LEAVE,
			HwndTrack: hwnd,
		})
	}
	if msg == win.WM_MOUSELEAVE && onMouseLeave != nil {
		onMouseLeave()
	}
	if (msg == win.WM_SETFOCUS || msg == win.WM_KILLFOCUS) && onFocusChange != nil {
		onFocusChange(msg == win.WM_SETFOCUS)
	}
	if (msg == win.WM_KILLFOCUS || msg == win.WM_NCDESTROY) && onLostFocus != nil {
		onLostFocus()
	}
	if prev == 0 {
		return win.DefWindowProc(hwnd, msg, wParam, lParam)
	}
	return win.CallWindowProc(prev, hwnd, msg, wParam, lParam)
}

// blendColor 把前景色按 alpha 叠到背景色上，得到等效的不透明颜色。
func blendColor(fg, bg walk.Color, alpha float64) walk.Color {
	mix := func(f, b byte) byte {
		return byte(float64(f)*alpha + float64(b)*(1-alpha) + 0.5)
	}
	return walk.RGB(
		mix(byte(fg), byte(bg)),
		mix(byte(fg>>8), byte(bg>>8)),
		mix(byte(fg>>16), byte(bg>>16)),
	)
}

// drawFocusRing 在控件获得键盘焦点时绘制 2px 焦点环（鼠标点击不显示）。
func drawFocusRing(hdc windows.Handle, hwnd win.HWND, x, y, w, h, radius int, accent, back walk.Color) {
	if win.GetFocus() != hwnd {
		return
	}
	if activePalette.HighContrast {
		view.StrokeRoundRect(hdc, x, y, w, h, radius+2, 2, uint32(accent))
		return
	}
	view.StrokeRoundRect(hdc, x, y, w, h, radius, 2, uint32(blendColor(accent, back, 0.4)))
}

func (b *flatButton) setHovered(hover bool) {
	amount := 0.0
	if hover {
		amount = 1
	}
	if b.hoverAmount == amount {
		return
	}
	b.hoverAmount = amount
	b.Invalidate()
}

// setMenuOpen 标记菜单展开状态；展开期间按钮保持浅色底，与弹出的菜单连成一体。
func (b *flatButton) setMenuOpen(open bool) {
	if b.menuOpen == open {
		return
	}
	b.menuOpen = open
	b.Invalidate()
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
	if b.menu {
		// 菜单栏按钮与命令栏同色、不画描边；只有悬停或展开时才显示浅色底。
		fill, border = back, back
		if b.enabled && b.hoverAmount > 0 {
			fill = blendColor(p.Active, back, b.hoverAmount)
			border = fill
		}
		if b.pressed || b.menuOpen {
			fill, border = p.Active, p.Active
		}
	}
	if !b.menu && b.hoverAmount > 0 && b.enabled {
		amount := b.hoverAmount
		if b.primary {
			fill = blendColor(p.AccentHover, p.Accent, amount)
			border = fill
		} else if b.overlay {
			fill = blendColor(p.BarHover, p.BarBg, amount)
			border = blendColor(p.Accent, p.BarBorder, amount)
		} else {
			fill = blendColor(p.Hover, p.Surface, amount)
			border = blendColor(p.Accent, p.Border, amount)
		}
	}
	if !b.menu && b.pressed {
		if b.primary {
			fill = p.AccentPressed
		} else if b.overlay {
			fill = p.BarHover
		} else {
			fill = p.Active
		}
	}
	if !b.enabled {
		if b.menu {
			fill, border = back, back
		} else {
			fill, border = back, p.Border
		}
		text = p.Disabled
	}

	view.FillRect(hdc, 0, 0, w, h, uint32(back))
	radius := radiusControl * canvas.DPI() / 96
	view.FillRoundRect(hdc, 0, 0, w, h, radius, uint32(fill), uint32(border))
	if b.menu {
		// 菜单栏用弱描边表示键盘焦点，避免强调色圆环破坏菜单栏的平静观感。
		drawFocusRing(hdc, b.Handle(), 0, 0, w, h, radius, p.BorderStrong, back)
	} else {
		drawFocusRing(hdc, b.Handle(), 0, 0, w, h, radius, p.Accent, back)
	}
	size := fontTitle * canvas.DPI() / 96
	textW := view.TextWidth(hdc, size, b.text)
	iconSize := b.iconSize
	if iconSize <= 0 {
		iconSize = 16
	}
	iconSize = iconSize * canvas.DPI() / 96
	gap := 6 * canvas.DPI() / 96
	total := textW
	if b.icon != "" {
		total += iconSize
		if b.text != "" {
			total += gap
		}
	}
	x := (w - total) / 2
	if x < 2 {
		x = 2
	}
	if b.icon != "" {
		drawIcon(hdc, b.icon, x, (h-iconSize)/2, iconSize, uint32(text))
		x += iconSize
		if b.text != "" {
			x += gap
		}
	}
	if b.text != "" {
		// 宽度不足时按控件实际可用宽度省略，避免长设备名溢出按钮。
		view.DrawTextLeft(hdc, x, 0, w-x-4, h, size, b.text, uint32(text))
	}
	return nil
}

func (b *flatButton) SetActive(on bool) {
	if b.enabled == on {
		return
	}
	b.enabled = on
	b.Invalidate()
}

// SetIcon 切换按钮图标（例如静音/取消静音、录制/停止录制）。
func (b *flatButton) SetIcon(name string) {
	if b.icon == name {
		return
	}
	b.icon = name
	b.Invalidate()
}

func (b *flatButton) SetText(s string) {
	if b.text == s {
		return
	}
	b.text = s
	_ = b.Accessibility().SetName(s)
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
	})
	installMouseLeaveHandler(cw.Handle(), func() {
		if !cw.IsDisposed() && b.hover {
			b.hover = false
			cw.Invalidate()
		}
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || !b.enabled {
			return
		}
		b.toggle()
	})
	cw.KeyDown().Attach(func(key walk.Key) {
		if (key != walk.KeySpace && key != walk.KeyReturn) || !b.enabled {
			return
		}
		b.toggle()
	})
	installFocusRedraw(cw.Handle())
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
	back := effectiveBg(b.Parent(), p)
	view.FillRect(hdc, 0, 0, w, h, uint32(back))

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
		fill, border = p.Field, p.Disabled
	}
	view.FillRoundRect(hdc, x, y, box, box, radiusSmall*dpi/96, uint32(fill), uint32(border))
	drawFocusRing(hdc, b.Handle(), x, y, box, box, radiusSmall*dpi/96, p.Accent, back)
	if b.checked {
		view.DrawTextCentered(hdc, x, y, box, box, fontBody*dpi/96, "✓", uint32(p.AccentText))
	}

	text := p.Text
	if !b.enabled {
		text = p.Disabled
	}
	size := fontTitle * dpi / 96
	textX := x + box + gap
	view.DrawTextLeft(hdc, textX, 0, w-textX-2*dpi/96, h, size, b.text, uint32(text))
	return nil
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
	overlay  bool // 深色悬浮工具条上的下拉框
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
	})
	installMouseLeaveHandler(cw.Handle(), func() {
		if !cw.IsDisposed() && s.hover {
			s.hover = false
			cw.Invalidate()
		}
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
	installFocusRedraw(cw.Handle())
	return s, nil
}

// newOverlaySelect 创建悬浮工具条上的深色下拉框。
func newOverlaySelect(parent walk.Container, width int, onChange func(int)) (*flatSelect, error) {
	s, err := newFlatSelect(parent, nil, 0, onChange)
	if err != nil {
		return nil, err
	}
	s.overlay = true
	_ = s.SetMinMaxSize(walk.Size{Width: width, Height: 26}, walk.Size{Width: width, Height: 26})
	return s, nil
}

func (s *flatSelect) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := s.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	back := effectiveBg(s.Parent(), p)
	view.FillRect(hdc, 0, 0, w, h, uint32(back))

	dpi := canvas.DPI()
	fill, border, text := p.Field, p.Border, p.Text
	if s.overlay {
		fill, border, text = p.BarBg, p.BarBorder, p.BarText
	}
	if s.hover && s.enabled {
		border = p.Accent
		if s.overlay {
			fill = p.BarHover
		}
	}
	if !s.enabled {
		text = p.Disabled
	}
	view.FillRoundRect(hdc, 0, 0, w, h, radiusControl*dpi/96, uint32(fill), uint32(border))
	drawFocusRing(hdc, s.Handle(), 0, 0, w, h, radiusControl*dpi/96, p.Accent, back)

	pad := 10 * dpi / 96
	arrow := 14 * dpi / 96
	size := fontEmphasis * dpi / 96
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
