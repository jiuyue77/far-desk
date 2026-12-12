//go:build windows

package ui

import (
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/i18n"
	"fardesk/internal/view"
)

type menuEntry struct {
	id        uint32
	text      string
	shortcut  string
	icon      string
	enabled   bool
	separator bool
	danger    bool
	action    *walk.Action
	run       func()
}

type commandMenu struct {
	key     string
	entries []menuEntry
	button  *flatButton
}

type menuPaintItem struct {
	entry menuEntry
	dpi   int
}

var (
	menuItemMu      sync.Mutex
	menuItems       = map[uintptr]menuPaintItem{}
	menuOwnerMu     sync.Mutex
	menuOwnerProcs  = map[win.HWND]uintptr{}
	nextMenuItemKey uint32
	menuOwnerProc   = syscall.NewCallback(menuOwnerWndProc)
)

func installMenuOwner(hwnd win.HWND) bool {
	if hwnd == 0 {
		return false
	}
	menuOwnerMu.Lock()
	defer menuOwnerMu.Unlock()
	if menuOwnerProcs[hwnd] != 0 {
		return true
	}
	prev := win.SetWindowLongPtr(hwnd, win.GWLP_WNDPROC, menuOwnerProc)
	if prev == 0 {
		return false
	}
	menuOwnerProcs[hwnd] = prev
	return true
}

func menuOwnerWndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	menuOwnerMu.Lock()
	prev := menuOwnerProcs[hwnd]
	menuOwnerMu.Unlock()

	switch msg {
	case win.WM_MEASUREITEM:
		if lParam != 0 {
			mi := (*win.MEASUREITEMSTRUCT)(unsafe.Pointer(lParam))
			if mi.CtlType == 1 {
				item := getMenuPaintItem(uintptr(mi.ItemData))
				if item.entry.separator {
					mi.ItemWidth = uint32(walk.IntFrom96DPI(220, item.dpi))
					mi.ItemHeight = uint32(walk.IntFrom96DPI(9, item.dpi))
				} else {
					mi.ItemWidth = uint32(walk.IntFrom96DPI(260, item.dpi))
					mi.ItemHeight = uint32(walk.IntFrom96DPI(28, item.dpi))
				}
				return 1
			}
		}
	case win.WM_DRAWITEM:
		if lParam != 0 {
			di := (*win.DRAWITEMSTRUCT)(unsafe.Pointer(lParam))
			if di.CtlType == 1 {
				drawMenuItem(di, getMenuPaintItem(di.ItemData))
				return 1
			}
		}
	case win.WM_NCDESTROY:
		if prev != 0 {
			deleteMenuOwner(hwnd)
			return win.CallWindowProc(prev, hwnd, msg, wParam, lParam)
		}
	}
	if prev == 0 {
		return win.DefWindowProc(hwnd, msg, wParam, lParam)
	}
	return win.CallWindowProc(prev, hwnd, msg, wParam, lParam)
}

func deleteMenuOwner(hwnd win.HWND) {
	menuOwnerMu.Lock()
	delete(menuOwnerProcs, hwnd)
	menuOwnerMu.Unlock()
}

func getMenuPaintItem(key uintptr) menuPaintItem {
	menuItemMu.Lock()
	item := menuItems[key]
	menuItemMu.Unlock()
	return item
}

func drawMenuItem(di *win.DRAWITEMSTRUCT, item menuPaintItem) {
	r := di.RcItem
	w, h := int(r.Right-r.Left), int(r.Bottom-r.Top)
	if w <= 0 || h <= 0 {
		return
	}
	screen := win.HDC(di.HDC)
	// 双缓冲：先画到内存位图再整块贴回。菜单项悬停时会连续收到重绘，
	// 直接在窗口 DC 上「先填底再画内容」会看到一帧底色，表现为来回划鼠标闪烁。
	mem := win.CreateCompatibleDC(screen)
	bmp := win.CreateCompatibleBitmap(screen, int32(w), int32(h))
	if mem == 0 || bmp == 0 {
		if bmp != 0 {
			win.DeleteObject(win.HGDIOBJ(bmp))
		}
		if mem != 0 {
			win.DeleteDC(mem)
		}
		drawMenuContent(windows.Handle(di.HDC), item, di.ItemState, int(r.Left), int(r.Top), w, h)
		return
	}
	old := win.SelectObject(mem, win.HGDIOBJ(bmp))
	drawMenuContent(windows.Handle(mem), item, di.ItemState, 0, 0, w, h)
	// 必须先贴回再恢复旧位图：提前 SelectObject 会把绘制内容连同位图一起换出内存 DC。
	win.BitBlt(screen, r.Left, r.Top, int32(w), int32(h), mem, 0, 0, win.SRCCOPY)
	win.SelectObject(mem, old)
	win.DeleteObject(win.HGDIOBJ(bmp))
	win.DeleteDC(mem)
}

// OWNERDRAW 菜单项状态位。lxn/win 里的 ODS_* 常量与 Win32 头文件不一致
// （其 ODS_SELECTED 实际是 ODS_HOTLIGHT 位），若沿用会让悬停高亮来回跳，
// 这里按 Win32 定义重新声明。
const (
	odsSelected = 0x0001
	odsGrayed   = 0x0002
	odsDisabled = 0x0004
	odsHotlight = 0x0040
)

// drawMenuContent 在指定 DC 的 (x, y) 处绘制一个菜单项。
func drawMenuContent(hdc windows.Handle, item menuPaintItem, state uint32, x, y, w, h int) {
	p := activePalette
	if item.entry.separator {
		view.FillRect(hdc, x+walk.IntFrom96DPI(8, item.dpi), y+h/2,
			w-2*walk.IntFrom96DPI(8, item.dpi), 1, uint32(p.Border))
		return
	}

	disabled := state&(odsDisabled|odsGrayed) != 0 || !item.entry.enabled
	fill, text := p.Surface, p.Text
	if state&(odsSelected|odsHotlight) != 0 && !disabled {
		// 选中行用稍深的 Active 而不是 Hover：深色主题下 Hover 与卡片色几乎重合。
		fill = p.Active
	}
	if disabled {
		text = p.Disabled
	} else if item.entry.danger {
		text = p.Danger
	}
	view.FillRect(hdc, x, y, w, h, uint32(fill))

	pad := walk.IntFrom96DPI(12, item.dpi)
	iconSize := walk.IntFrom96DPI(16, item.dpi)
	iconX := x + pad
	if item.entry.icon != "" {
		drawIcon(hdc, item.entry.icon, iconX, y+(h-iconSize)/2, iconSize, uint32(text))
	}
	labelX := x + pad + walk.IntFrom96DPI(24, item.dpi)
	fontSize := walk.IntFrom96DPI(fontBody, item.dpi)
	labelWidth := w - (labelX - x) - pad
	if item.entry.shortcut != "" {
		shortcutSize := walk.IntFrom96DPI(fontCaption, item.dpi)
		shortcutWidth := view.TextWidth(hdc, shortcutSize, item.entry.shortcut)
		view.DrawTextLeft(hdc, x+w-pad-shortcutWidth, y, shortcutWidth, h,
			shortcutSize, item.entry.shortcut, uint32(p.Dim))
		labelWidth -= shortcutWidth + walk.IntFrom96DPI(20, item.dpi)
	}
	view.DrawTextLeft(hdc, labelX, y, labelWidth, h, fontSize, item.entry.text, uint32(text))
}

func popupMenuAt(owner walk.Form, entries []menuEntry, anchor walk.Window) uint32 {
	if owner == nil || !installMenuOwner(owner.Handle()) {
		return 0
	}
	hmenu := win.CreatePopupMenu()
	if hmenu == 0 {
		return 0
	}
	defer win.DestroyMenu(hmenu)
	// 弹层默认背景是系统白色，深色主题下菜单项四周会露出白边；
	// 用主题卡片色作为菜单背景刷，菜单边缘与菜单项保持同色。
	if brush := win.CreateBrushIndirect(&win.LOGBRUSH{
		LbStyle: win.BS_SOLID,
		LbColor: win.COLORREF(activePalette.Surface),
	}); brush != 0 {
		win.SetMenuInfo(hmenu, &win.MENUINFO{
			CbSize:  uint32(unsafe.Sizeof(win.MENUINFO{})),
			FMask:   win.MIM_BACKGROUND,
			HbrBack: brush,
		})
		defer win.DeleteObject(win.HGDIOBJ(brush))
	}

	dpi := owner.DPI()
	itemKeys := make([]uintptr, len(entries))
	menuItemMu.Lock()
	for i := range entries {
		key := uintptr(atomic.AddUint32(&nextMenuItemKey, 1))
		itemKeys[i] = key
		entry := entries[i]
		if entry.action != nil {
			entry.text = entry.action.Text()
			entry.enabled = entry.action.Enabled()
		}
		menuItems[key] = menuPaintItem{entry: entry, dpi: dpi}
	}
	menuItemMu.Unlock()
	defer func() {
		menuItemMu.Lock()
		for _, key := range itemKeys {
			delete(menuItems, key)
		}
		menuItemMu.Unlock()
	}()

	for i := range entries {
		item := menuItems[itemKeys[i]].entry
		state := uint32(win.MFS_ENABLED)
		if !item.enabled {
			state = win.MFS_DISABLED
		}
		itemType := uint32(win.MFT_OWNERDRAW)
		if item.separator {
			itemType = win.MFT_OWNERDRAW
		}
		id := item.id
		if id == 0 {
			id = uint32(i + 1)
		}
		win.InsertMenuItem(hmenu, uint32(i), true, &win.MENUITEMINFO{
			CbSize:     uint32(unsafe.Sizeof(win.MENUITEMINFO{})),
			FMask:      win.MIIM_ID | win.MIIM_FTYPE | win.MIIM_STATE | win.MIIM_DATA,
			FType:      itemType,
			FState:     state,
			WID:        id,
			DwItemData: itemKeys[i],
		})
	}
	runtime.KeepAlive(entries)

	var pt win.POINT
	if anchor != nil {
		var r win.RECT
		if !win.GetWindowRect(anchor.Handle(), &r) {
			return 0
		}
		pt = win.POINT{X: r.Left, Y: r.Bottom}
	} else if !win.GetCursorPos(&pt) {
		return 0
	}
	win.SetForegroundWindow(owner.Handle())
	cmd := win.TrackPopupMenuEx(hmenu,
		win.TPM_LEFTALIGN|win.TPM_TOPALIGN|win.TPM_RETURNCMD,
		pt.X, pt.Y, owner.Handle(), nil)
	win.PostMessage(owner.Handle(), win.WM_NULL, 0, 0)
	return uint32(cmd)
}

func (a *App) popupMenu(entries []menuEntry) uint32 {
	return popupMenuAt(a.sessWin, entries, nil)
}

func (a *App) buildCommandBar(parent walk.Container) error {
	bar, err := walk.NewComposite(parent)
	if err != nil {
		return err
	}
	bar.SetName("commandbar")
	a.cmdbar = bar
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{HNear: 12, VNear: 2, HFar: 12, VFar: 2})
	hb.SetSpacing(2)
	bar.SetLayout(hb)
	if err := bar.SetMinMaxSize(walk.Size{Height: 34}, walk.Size{Height: 34}); err != nil {
		return err
	}

	for i := range a.menus {
		menuIndex := i
		menu := &a.menus[i]
		button, err := newMenuButton(bar, i18n.T(menu.key), 76, 30, func() {
			a.showCommandMenu(menuIndex)
		})
		if err != nil {
			return err
		}
		menu.button = button
		_ = button.Accessibility().SetName(i18n.T(menu.key))
		a.bindText(menu.key, button.SetText)
	}
	// 菜单按钮宽度固定；末尾弹性占位吃掉多余宽度，避免按钮被等分到整行。
	if spacer, err := walk.NewHSpacer(bar); err == nil {
		_ = hb.SetStretchFactor(spacer, 1000)
	}

	// Alt 助记键：与 Windows 菜单习惯一致，按 Alt+F/D/V/H 直接展开对应菜单。
	accelerators := []walk.Key{walk.KeyF, walk.KeyD, walk.KeyV, walk.KeyH}
	for i := 0; i < len(a.menus) && i < len(accelerators); i++ {
		index := i
		act := walk.NewAction()
		if err := act.SetShortcut(walk.Shortcut{Modifiers: walk.ModAlt, Key: accelerators[i]}); err != nil {
			continue
		}
		act.Triggered().Attach(func() { a.showCommandMenu(index) })
		_ = a.mw.ShortcutActions().Add(act)
	}
	return nil
}

func (a *App) showCommandMenu(index int) {
	if index < 0 || index >= len(a.menus) {
		return
	}
	menu := &a.menus[index]
	if menu.button == nil {
		return
	}
	// 打开菜单前刷新一次动作状态：会话建立、设备选中都会改变可用性，
	// 若沿用旧状态，「连接详情」「断开连接」会被画成禁用并静默忽略点击。
	a.updateActions()
	// 先立即重绘为展开态，再进入模态菜单循环；TrackPopupMenuEx 返回后恢复。
	menu.button.setMenuOpen(true)
	win.UpdateWindow(menu.button.Handle())
	id := popupMenuAt(a.mw, menu.entries, menu.button)
	menu.button.setMenuOpen(false)
	for _, entry := range menu.entries {
		if entry.id == id && entry.action != nil && entry.action.Enabled() && entry.run != nil {
			entry.run()
			return
		}
	}
}
