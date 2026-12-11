//go:build windows

package ui

import (
	"sync"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"fardesk/internal/view"
)

// user32 的 ShowScrollBar 未包含在 lxn/win 中。
var procShowScrollBar = windows.NewLazySystemDLL("user32.dll").NewProc("ShowScrollBar")

// thinScrollbar 覆盖在列表右侧留白处的现代细滚动条。
//
// 原生 SysTreeView32 的滚动条由系统按经典样式绘制，SetWindowTheme 无法改成
// 现代窄条（Win11 实测无变化），因此隐藏原生滚动条后自绘：位置与视口每 120ms
// 从 GetScrollInfo 同步，拖动/点击轨道通过 WM_VSCROLL 驱动控件自身滚动，
// 鼠标滚轮与键盘导航仍由 TreeView 原生处理。
type thinScrollbar struct {
	*walk.CustomWidget

	tree     *walk.TreeView
	hover    bool
	dragging bool
	grabY    int

	min, max, page, pos int
	shown               bool
	lastBounds          walk.Rectangle

	stop     chan struct{}
	stopOnce sync.Once
}

func newThinScrollbar(parent walk.Container, tree *walk.TreeView) (*thinScrollbar, error) {
	s := &thinScrollbar{tree: tree, stop: make(chan struct{})}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, s.paint)
	if err != nil {
		return nil, err
	}
	s.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Width: 8, Height: 40}, walk.Size{Width: 8, Height: 40})
	cw.SetVisible(false)

	// 隐藏系统经典滚动条，随后由自绘细条接管外观。
	procShowScrollBar.Call(uintptr(tree.Handle()), uintptr(win.SB_VERT), 0)

	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if !s.hover {
			s.hover = true
			cw.Invalidate()
		}
		if s.dragging {
			s.dragTo(y)
		}
	})
	installMouseLeaveHandler(cw.Handle(), func() {
		if !cw.IsDisposed() && s.hover && !s.dragging {
			s.hover = false
			cw.Invalidate()
		}
	})
	cw.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || !s.shown {
			return
		}
		if y >= s.thumbY() && y <= s.thumbY()+s.thumbH() {
			s.grabY = y - s.thumbY()
		} else {
			// 点击轨道空白处：把滑块中心直接移到指针位置。
			s.grabY = s.thumbH() / 2
			s.dragTo(y)
		}
		s.dragging = true
		win.SetCapture(cw.Handle())
		cw.Invalidate()
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || !s.dragging {
			return
		}
		s.dragging = false
		win.ReleaseCapture()
		win.SendMessage(s.tree.Handle(), win.WM_VSCROLL, uintptr(win.SB_ENDSCROLL), 0)
		cw.Invalidate()
	})

	s.start()
	return s, nil
}

// start 启动轮询：TreeView 没有滚动事件通知，只能定期读取滚动状态同步滑块。
func (s *thinScrollbar) start() {
	go func() {
		ticker := time.NewTicker(120 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
				tv := s.tree
				if tv == nil || tv.IsDisposed() {
					return
				}
				tv.Synchronize(s.sync)
			}
		}
	}()
}

// stopPolling 停止轮询（窗口销毁时调用）。
func (s *thinScrollbar) stopPolling() {
	s.stopOnce.Do(func() { close(s.stop) })
}

// sync 在 UI 线程读取滚动信息并刷新滑块；同时持续压制原生滚动条。
func (s *thinScrollbar) sync() {
	tv := s.tree
	if tv == nil || tv.IsDisposed() {
		s.stopPolling()
		return
	}
	if !tv.Visible() {
		if s.shown {
			s.shown = false
			s.SetVisible(false)
		}
		return
	}
	procShowScrollBar.Call(uintptr(tv.Handle()), uintptr(win.SB_VERT), 0)

	var si win.SCROLLINFO
	si.CbSize = uint32(unsafe.Sizeof(si))
	si.FMask = win.SIF_RANGE | win.SIF_PAGE | win.SIF_POS
	need := false
	if win.GetScrollInfo(tv.Handle(), win.SB_VERT, &si) {
		s.min, s.max = int(si.NMin), int(si.NMax)
		s.page, s.pos = int(si.NPage), int(si.NPos)
		need = s.page > 0 && s.max-s.min+1 > s.page
	}
	s.layout()
	if s.shown != need {
		s.shown = need
		s.SetVisible(need)
	}
	if need {
		s.Invalidate()
	}
}

// layout 按 TreeView 当前像素位置把细条放到右侧留白处。
func (s *thinScrollbar) layout() {
	tv := s.tree
	if tv == nil || tv.Parent() == nil {
		return
	}
	b := tv.BoundsPixels()
	dpi := tv.DPI()
	w := 8 * dpi / 96
	if w < 6 {
		w = 6
	}
	rect := walk.Rectangle{
		X:      int(b.X) + int(b.Width) + 4*dpi/96,
		Y:      int(b.Y) + 2*dpi/96,
		Width:  w,
		Height: int(b.Height) - 4*dpi/96,
	}
	if rect.Height < 0 {
		rect.Height = 0
	}
	if rect == s.lastBounds {
		return
	}
	s.lastBounds = rect
	_ = s.SetBoundsPixels(rect)
}

// thumbH 滑块高度：按可视比例缩放，并保证最小可拖动高度。
func (s *thinScrollbar) thumbH() int {
	h := int(s.ClientBoundsPixels().Height)
	rows := s.max - s.min + 1
	if s.page <= 0 || rows <= 0 {
		return h
	}
	th := h * s.page / rows
	minH := 24 * s.DPI() / 96
	if th < minH {
		th = minH
	}
	if th > h {
		th = h
	}
	return th
}

// thumbY 滑块顶部位置：按当前位置在可滚动区间内的比例换算。
func (s *thinScrollbar) thumbY() int {
	h := int(s.ClientBoundsPixels().Height)
	th := s.thumbH()
	span := s.max - s.min + 1 - s.page
	if span <= 0 || h <= th {
		return 0
	}
	frac := float64(s.pos-s.min) / float64(span)
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	return int(float64(h-th) * frac)
}

// dragTo 把滑块拖到指针所在位置对应的滚动位置。
func (s *thinScrollbar) dragTo(y int) {
	h := int(s.ClientBoundsPixels().Height)
	th := s.thumbH()
	span := s.max - s.min + 1 - s.page
	if span <= 0 || h <= th {
		return
	}
	ty := y - s.grabY
	if ty < 0 {
		ty = 0
	}
	if ty > h-th {
		ty = h - th
	}
	pos := s.min + int(float64(ty)/float64(h-th)*float64(span)+0.5)
	s.scrollTo(pos)
}

func (s *thinScrollbar) scrollTo(pos int) {
	last := s.max - s.page + 1
	if last < s.min {
		last = s.min
	}
	if pos < s.min {
		pos = s.min
	}
	if pos > last {
		pos = last
	}
	diff := pos - s.pos
	if diff == 0 {
		return
	}
	// TreeView 不响应程序发送的 SB_THUMBTRACK，只能按行滚动消息逐行移动；
	// 拖动时每次移动量很小，逐行发送的开销可以忽略。
	msg := uintptr(win.SB_LINEDOWN)
	if diff < 0 {
		msg = uintptr(win.SB_LINEUP)
		diff = -diff
	}
	for i := 0; i < diff; i++ {
		win.SendMessage(s.tree.Handle(), win.WM_VSCROLL, msg, 0)
	}
	s.pos = pos
	s.Invalidate()
}

func (s *thinScrollbar) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := s.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	// 轨道与卡片同色，静止时不抢视觉；滑块悬停/拖动时加深。
	view.FillRect(hdc, 0, 0, w, h, uint32(p.Surface))
	if !s.shown || s.page <= 0 || w <= 2 {
		return nil
	}
	th := s.thumbH()
	if th <= 0 {
		return nil
	}
	color := p.BorderStrong
	if s.hover || s.dragging {
		color = p.Dim
	}
	view.FillRoundRect(hdc, 0, s.thumbY(), w, th, w/2, uint32(color), uint32(color))
	return nil
}
