//go:build windows

package ui

import (
	"strings"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/i18n"
	"fardesk/internal/view"
)

// ---- 面包屑地址栏 ----

type crumb struct {
	text string
	path string
}

type crumbItem struct {
	x, w int
	text string
	path string
}

// breadcrumbBar 自绘面包屑：当前段用主文字色，其余段用次要色；
// 超宽时从左侧省略并保留末尾路径，点击任意段跳转。
type breadcrumbBar struct {
	*walk.CustomWidget
	crumbs     []crumb
	hover      int
	onNavigate func(string)
}

func newBreadcrumbBar(parent walk.Container, onNavigate func(string)) (*breadcrumbBar, error) {
	b := &breadcrumbBar{hover: -1, onNavigate: onNavigate}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, b.paint)
	if err != nil {
		return nil, err
	}
	b.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Height: 24}, walk.Size{})
	_ = cw.Accessibility().SetName(i18n.T("files.path"))

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		idx := b.hitTest(x)
		if idx != b.hover {
			b.hover = idx
			cw.Invalidate()
		}
		trackIndexHover(cw, &b.hover)
	})
	cw.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton {
			return
		}
		items := b.items()
		if i := b.hitTest(x); i >= 0 && i < len(items) && items[i].path != "" && b.onNavigate != nil {
			b.onNavigate(items[i].path)
		}
	})
	return b, nil
}

func (b *breadcrumbBar) setPath(path string) {
	b.crumbs = pathCrumbs(path)
	b.hover = -1
	if b.CustomWidget != nil {
		_ = b.SetToolTipText(path)
		b.Invalidate()
	}
}

// items 计算每段的位置；超宽时省略左侧段。
func (b *breadcrumbBar) items() []crumbItem {
	var list []crumbItem
	if b.CustomWidget == nil || len(b.crumbs) == 0 {
		return list
	}
	hdc := win.GetDC(b.Handle())
	if hdc == 0 {
		return list
	}
	defer win.ReleaseDC(b.Handle(), hdc)
	width := int(b.ClientBoundsPixels().Width)
	pad := walk.IntFrom96DPI(8, b.DPI())
	size := walk.IntFrom96DPI(fontBody, b.DPI())
	sep := walk.IntFrom96DPI(12, b.DPI())
	measure := func(text string) int { return view.TextWidth(windows.Handle(hdc), size, text) + pad*2 }

	total := 0
	for i, c := range b.crumbs {
		total += measure(c.text)
		if i > 0 {
			total += sep
		}
	}
	start := 0
	if total > width {
		// 从末尾保留能放下的段，前面统一用省略号。
		avail := width - sep - measure("…")
		start = len(b.crumbs) - 1
		for i := len(b.crumbs) - 1; i >= 0; i-- {
			w := measure(b.crumbs[i].text)
			if avail < w {
				break
			}
			avail -= w + sep
			start = i
		}
		if start < 0 {
			start = 0
		}
	}
	x := 0
	if start > 0 {
		w := measure("…")
		list = append(list, crumbItem{x: x, w: w, text: "…"})
		x += w + sep
	}
	for i := start; i < len(b.crumbs); i++ {
		w := measure(b.crumbs[i].text)
		list = append(list, crumbItem{x: x, w: w, text: b.crumbs[i].text, path: b.crumbs[i].path})
		x += w + sep
	}
	return list
}

func (b *breadcrumbBar) hitTest(x int) int {
	for i, item := range b.items() {
		if x >= item.x && x < item.x+item.w {
			return i
		}
	}
	return -1
}

func (b *breadcrumbBar) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	hdc := windows.Handle(canvas.HDC())
	cb := b.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	view.FillRect(hdc, 0, 0, w, h, uint32(p.Surface))
	items := b.items()
	size := walk.IntFrom96DPI(fontBody, b.DPI())
	for i, item := range items {
		color := p.Dim
		if item.path == "" {
			color = p.Dim
		} else if b.hover == i {
			color = p.Text
			radius := walk.IntFrom96DPI(radiusSmall, b.DPI())
			view.FillRoundRect(hdc, item.x, walk.IntFrom96DPI(2, b.DPI()), item.w,
				h-walk.IntFrom96DPI(4, b.DPI()), radius, uint32(p.Hover), uint32(p.Hover))
		}
		if i == len(items)-1 && item.path != "" {
			color = p.Text
		}
		view.DrawTextLeft(hdc, item.x, 0, item.w, h, size, item.text, uint32(color))
		if i < len(items)-1 {
			view.DrawTextLeft(hdc, item.x+item.w, 0, walk.IntFrom96DPI(12, b.DPI()), h,
				size, "›", uint32(p.Disabled))
		}
	}
	return nil
}

// trackIndexHover 光标离开控件后清除索引悬停态。
func trackIndexHover(cw *walk.CustomWidget, hover *int) {
	time.AfterFunc(300*time.Millisecond, func() {
		if cw.IsDisposed() {
			return
		}
		var pt win.POINT
		var r win.RECT
		inside := win.GetCursorPos(&pt) && win.GetWindowRect(cw.Handle(), &r) &&
			int(pt.X) >= int(r.Left) && int(pt.X) < int(r.Right) &&
			int(pt.Y) >= int(r.Top) && int(pt.Y) < int(r.Bottom)
		cw.Synchronize(func() {
			if cw.IsDisposed() {
				return
			}
			if !inside && *hover >= 0 {
				*hover = -1
				cw.Invalidate()
			}
		})
	})
}

// pathCrumbs 把 Windows 路径拆成可点击的层级；空路径表示盘符列表。
func pathCrumbs(path string) []crumb {
	if path == "" {
		return []crumb{{text: i18n.T("files.thisPC"), path: ""}}
	}
	clean := strings.TrimRight(path, `\/`)
	if clean == "" {
		return []crumb{{text: path, path: path}}
	}
	// UNC 路径：\\server\share 作为根，后续目录逐级追加。
	if strings.HasPrefix(clean, `\\`) {
		rest := strings.TrimPrefix(clean, `\\`)
		parts := strings.Split(rest, `\`)
		if len(parts) < 2 {
			return []crumb{{text: clean, path: clean}}
		}
		root := `\\` + parts[0] + `\` + parts[1]
		crumbs := []crumb{{text: root, path: root}}
		acc := root
		for _, part := range parts[2:] {
			if part == "" {
				continue
			}
			acc += `\` + part
			crumbs = append(crumbs, crumb{text: part, path: acc})
		}
		return crumbs
	}
	parts := strings.FieldsFunc(clean, func(r rune) bool { return r == '\\' || r == '/' })
	crumbs := make([]crumb, 0, len(parts))
	acc := ""
	for i, part := range parts {
		switch {
		case i == 0:
			acc = part
			if strings.HasSuffix(part, ":") {
				acc += `\`
			}
		default:
			if strings.HasSuffix(acc, `\`) || strings.HasSuffix(acc, "/") {
				acc += part
			} else {
				acc += `\` + part
			}
		}
		crumbs = append(crumbs, crumb{text: part, path: acc})
	}
	if len(crumbs) == 0 {
		return []crumb{{text: path, path: path}}
	}
	return crumbs
}

// ---- 路径栏：面包屑 + 可切换的路径输入框 ----

type pathBar struct {
	row       *walk.Composite
	crumb     *breadcrumbBar
	edit      *walk.LineEdit
	editFrame walk.Window
	editBtn   *flatButton
	editing   bool
	onEnter   func(string)
}

func newPathBar(parent walk.Container, label string, onNavigate, onEnter func(string), buttons []rowButton) (*pathBar, []*flatButton) {
	row, _ := walk.NewComposite(parent)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(8)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 30})

	if lbl, err := walk.NewLabel(row); err == nil {
		lbl.SetName("dim")
		lbl.SetText(label)
		_ = lbl.SetMinMaxSize(walk.Size{Width: 40}, walk.Size{Width: 40})
	}

	p := &pathBar{row: row, onEnter: onEnter}
	if crumb, err := newBreadcrumbBar(row, onNavigate); err == nil {
		p.crumb = crumb
	}
	if edit, err := newFieldEdit(row); err == nil {
		p.edit = edit
		p.editFrame = edit.Parent()
		p.editFrame.SetVisible(false)
		edit.KeyDown().Attach(func(key walk.Key) {
			switch key {
			case walk.KeyReturn:
				text := strings.TrimSpace(edit.Text())
				p.setEditMode(false)
				if p.onEnter != nil {
					p.onEnter(text)
				}
			case walk.KeyEscape:
				p.setEditMode(false)
			}
		})
	}
	if btn, err := newFlatIconButton(row, "edit", 24, 24, i18n.T("files.pathEdit"), func() {
		p.setEditMode(!p.editing)
	}); err == nil {
		p.editBtn = btn
	}

	made := make([]*flatButton, 0, len(buttons))
	for _, b := range buttons {
		fn := b.fn
		var btn *flatButton
		if b.icon != "" {
			btn, _ = newFlatIconButton(row, b.icon, 28, 28, b.text, fn)
		} else {
			btn, _ = newFlatButtonSized(row, b.text, false, 84, 30, fn)
		}
		if btn == nil {
			continue
		}
		made = append(made, btn)
	}
	return p, made
}

func (p *pathBar) setPath(path string) {
	if p.crumb != nil {
		p.crumb.setPath(path)
	}
	if p.edit != nil {
		_ = p.edit.SetText(path)
	}
}

func (p *pathBar) setEditMode(on bool) {
	if p.editing == on || p.edit == nil || p.editFrame == nil {
		return
	}
	p.editing = on
	if p.crumb != nil {
		p.crumb.SetVisible(!on)
	}
	p.editFrame.SetVisible(on)
	if on {
		_ = p.edit.SetFocus()
	} else if p.crumb != nil {
		p.crumb.Invalidate()
	}
	p.row.RequestLayout()
}

// ---- 图标视图 ----

// fileGrid 文件图标视图：大图标 + 文件名，支持单击选中、双击打开、右键菜单。
type fileGrid struct {
	*walk.CustomWidget
	rows    []fileEntry
	sel     int
	hover   int
	scroll  int
	lastAt  time.Time
	lastIdx int
	onOpen  func(fileEntry)
	onMenu  func(fileEntry)
}

func newFileGrid(parent walk.Container, name string, onOpen, onMenu func(fileEntry)) (*fileGrid, error) {
	g := &fileGrid{sel: -1, hover: -1, lastIdx: -1, onOpen: onOpen, onMenu: onMenu}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, g.paint)
	if err != nil {
		return nil, err
	}
	g.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Height: 160}, walk.Size{})
	_ = cw.Accessibility().SetName(name)
	installFocusRedraw(cw.Handle())

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		idx := g.indexAt(x, y)
		if idx != g.hover {
			g.hover = idx
			cw.Invalidate()
		}
		trackIndexHover(cw, &g.hover)
	})
	cw.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		_ = cw.SetFocus()
		idx := g.indexAt(x, y)
		if idx >= 0 {
			g.sel = idx
			cw.Invalidate()
		}
		switch button {
		case walk.RightButton:
			if idx >= 0 && g.onMenu != nil {
				g.onMenu(g.rows[idx])
			}
		case walk.LeftButton:
			now := time.Now()
			if idx >= 0 && idx == g.lastIdx && now.Sub(g.lastAt) < 400*time.Millisecond && g.onOpen != nil {
				g.onOpen(g.rows[idx])
				g.lastAt = time.Time{}
				return
			}
			g.lastAt, g.lastIdx = now, idx
		}
	})
	cw.MouseWheel().Attach(func(x, y int, button walk.MouseButton) {
		if walk.MouseWheelEventDelta(button) > 0 {
			if g.scroll > 0 {
				g.scroll--
			}
		} else {
			g.scroll++
		}
		g.clampScroll()
		cw.Invalidate()
	})
	cw.KeyDown().Attach(func(key walk.Key) {
		switch key {
		case walk.KeyLeft:
			g.moveSel(-1)
		case walk.KeyRight:
			g.moveSel(1)
		case walk.KeyUp:
			g.moveSel(-g.columns())
		case walk.KeyDown:
			g.moveSel(g.columns())
		case walk.KeyReturn:
			if g.sel >= 0 && g.sel < len(g.rows) && g.onOpen != nil {
				g.onOpen(g.rows[g.sel])
			}
		}
	})
	return g, nil
}

func (g *fileGrid) setRows(rows []fileEntry) {
	g.rows = rows
	g.sel = -1
	g.hover = -1
	g.scroll = 0
	if g.CustomWidget != nil {
		g.Invalidate()
	}
}

func (g *fileGrid) selected() (fileEntry, bool) {
	if g.sel < 0 || g.sel >= len(g.rows) {
		return fileEntry{}, false
	}
	return g.rows[g.sel], true
}

func (g *fileGrid) moveSel(delta int) {
	if len(g.rows) == 0 {
		return
	}
	if g.sel < 0 {
		g.sel = 0
	} else {
		g.sel += delta
	}
	if g.sel < 0 {
		g.sel = 0
	}
	if g.sel >= len(g.rows) {
		g.sel = len(g.rows) - 1
	}
	g.ensureVisible()
	g.Invalidate()
}

func (g *fileGrid) cellSize() (int, int) {
	dpi := g.DPI()
	return walk.IntFrom96DPI(104, dpi), walk.IntFrom96DPI(88, dpi)
}

func (g *fileGrid) columns() int {
	cw, _ := g.cellSize()
	w := int(g.ClientBoundsPixels().Width) - walk.IntFrom96DPI(12, g.DPI())
	if cw <= 0 {
		return 1
	}
	n := w / cw
	if n < 1 {
		n = 1
	}
	return n
}

func (g *fileGrid) visibleRows() int {
	_, ch := g.cellSize()
	h := int(g.ClientBoundsPixels().Height) - walk.IntFrom96DPI(8, g.DPI())
	if ch <= 0 {
		return 1
	}
	n := h / ch
	if n < 1 {
		n = 1
	}
	return n
}

func (g *fileGrid) maxScroll() int {
	cols := g.columns()
	rows := (len(g.rows) + cols - 1) / cols
	max := rows - g.visibleRows()
	if max < 0 {
		max = 0
	}
	return max
}

func (g *fileGrid) clampScroll() {
	if g.scroll < 0 {
		g.scroll = 0
	}
	if max := g.maxScroll(); g.scroll > max {
		g.scroll = max
	}
}

func (g *fileGrid) ensureVisible() {
	cols := g.columns()
	if cols <= 0 || g.sel < 0 {
		return
	}
	row := g.sel / cols
	vis := g.visibleRows()
	if row < g.scroll {
		g.scroll = row
	}
	if row >= g.scroll+vis {
		g.scroll = row - vis + 1
	}
	g.clampScroll()
}

func (g *fileGrid) indexAt(x, y int) int {
	cw, ch := g.cellSize()
	pad := walk.IntFrom96DPI(6, g.DPI())
	cols := g.columns()
	if cols <= 0 || cw <= 0 || ch <= 0 {
		return -1
	}
	col := (x - pad) / cw
	row := (y - pad) / ch
	if col < 0 || col >= cols || row < 0 {
		return -1
	}
	idx := (g.scroll+row)*cols + col
	if idx < 0 || idx >= len(g.rows) {
		return -1
	}
	return idx
}

func (g *fileGrid) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	hdc := windows.Handle(canvas.HDC())
	cb := g.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	view.FillRect(hdc, 0, 0, w, h, uint32(p.Surface))
	cw, ch := g.cellSize()
	pad := walk.IntFrom96DPI(6, g.DPI())
	cols := g.columns()
	size := walk.IntFrom96DPI(fontBody, g.DPI())
	iconSize := walk.IntFrom96DPI(32, g.DPI())
	for i, e := range g.rows {
		row := i/cols - g.scroll
		if row < 0 {
			continue
		}
		col := i % cols
		x := pad + col*cw
		y := pad + row*ch
		if y >= h {
			break
		}
		if i == g.sel || i == g.hover {
			fill := p.Hover
			if i == g.sel {
				fill = p.Active
			}
			radius := walk.IntFrom96DPI(radiusControl, g.DPI())
			view.FillRoundRect(hdc, x+2, y+2, cw-4, ch-4, radius, uint32(fill), uint32(fill))
		}
		icon := "file"
		if e.Drive {
			icon = "monitor"
		} else if e.Dir {
			icon = "folder"
		}
		drawIcon(hdc, icon, x+(cw-iconSize)/2, y+walk.IntFrom96DPI(8, g.DPI()), iconSize, uint32(p.Accent))
		view.DrawTextCentered(hdc, x+walk.IntFrom96DPI(4, g.DPI()),
			y+ch-iconSize-walk.IntFrom96DPI(4, g.DPI()), cw-walk.IntFrom96DPI(8, g.DPI()),
			walk.IntFrom96DPI(18, g.DPI()), size, e.Name, uint32(p.Text))
	}
	// 内容超出一屏时在右侧画一个不可交互的细指示条。
	if max := g.maxScroll(); max > 0 {
		vis := g.visibleRows()
		total := max + vis
		thumbH := h * vis / total
		if thumbH < walk.IntFrom96DPI(24, g.DPI()) {
			thumbH = walk.IntFrom96DPI(24, g.DPI())
		}
		top := 0
		if max > 0 {
			top = (h - thumbH) * g.scroll / max
		}
		barW := walk.IntFrom96DPI(4, g.DPI())
		color := blendColor(p.Text, p.Surface, 0.22)
		view.FillRoundRect(hdc, w-barW-walk.IntFrom96DPI(4, g.DPI()), top, barW, thumbH,
			barW/2, uint32(color), uint32(color))
	}
	drawFocusRing(hdc, g.Handle(), 0, 0, w, h, 0, p.Accent, p.Surface)
	return nil
}
