//go:build windows

package ui

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	"golang.org/x/sys/windows"

	"fardesk/internal/i18n"
	"fardesk/internal/recording"
	"fardesk/internal/view"
)

// playerView 回放画面控件：等比居中绘制当前帧，留边使用统一的画面底色。
type playerView struct {
	*walk.CustomWidget

	img         *image.RGBA
	placeholder string
}

func newPlayerView(parent walk.Container) (*playerView, error) {
	pv := &playerView{placeholder: i18n.T("player.empty")}
	cw, err := walk.NewCustomWidgetPixels(parent, 0, pv.paint)
	if err != nil {
		return nil, err
	}
	pv.CustomWidget = cw
	cw.SetPaintMode(walk.PaintBuffered)
	cw.SetInvalidatesOnResize(true)
	return pv, nil
}

// setImage 更新当前帧并请求重绘，只能在 UI 线程调用。
func (pv *playerView) setImage(img *image.RGBA) {
	pv.img = img
	pv.Invalidate()
}

func (pv *playerView) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	hdc := windows.Handle(canvas.HDC())
	cb := pv.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	p := activePalette
	view.FillRect(hdc, 0, 0, w, h, uint32(p.VideoBg))
	img := pv.img
	if img == nil || img.Rect.Dx() <= 0 || img.Rect.Dy() <= 0 {
		size := 14 * canvas.DPI() / 96
		view.DrawTextCentered(hdc, 0, 0, w, h, size, pv.placeholder, uint32(p.Placeholder))
		return nil
	}
	g := view.FitGeom(w, h, img.Rect.Dx(), img.Rect.Dy())
	g.DrawImage(hdc, img)
	return nil
}

// seekBar 自绘进度条：比原生 Trackbar 更贴合主题，拖动/点击即可定位到指定帧。
type seekBar struct {
	*walk.CustomWidget

	frames int
	pos    int
	drag   bool
	onSeek func(int)
}

func newSeekBar(parent walk.Container, frames int, onSeek func(int)) (*seekBar, error) {
	sb := &seekBar{frames: frames, onSeek: onSeek}
	cw, err := walk.NewCustomWidgetPixels(parent, wsTabStop, sb.paint)
	if err != nil {
		return nil, err
	}
	sb.CustomWidget = cw
	cw.SetPaintMode(walk.PaintNoErase)
	cw.SetInvalidatesOnResize(true)
	_ = cw.SetMinMaxSize(walk.Size{Height: 26}, walk.Size{Height: 26})

	cw.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton {
			return
		}
		sb.drag = true
		sb.seekTo(x)
	})
	cw.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if sb.drag && button&walk.LeftButton != 0 {
			sb.seekTo(x)
		}
	})
	cw.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton {
			return
		}
		if sb.drag {
			sb.seekTo(x)
		}
		sb.drag = false
	})
	return sb, nil
}

// setPos 由播放器同步当前帧位置（不触发 onSeek）。
func (sb *seekBar) setPos(i int) {
	if sb.pos == i {
		return
	}
	sb.pos = i
	sb.Invalidate()
}

func (sb *seekBar) seekTo(x int) {
	if sb.frames <= 0 {
		return
	}
	w := int(sb.ClientBoundsPixels().Width)
	if w <= 1 {
		return
	}
	if x < 0 {
		x = 0
	}
	if x > w-1 {
		x = w - 1
	}
	pos := x * (sb.frames - 1) / (w - 1)
	if pos == sb.pos && sb.pos != 0 {
		return
	}
	sb.pos = pos
	sb.Invalidate()
	if sb.onSeek != nil {
		sb.onSeek(pos)
	}
}

func (sb *seekBar) paint(canvas *walk.Canvas, bounds walk.Rectangle) error {
	p := activePalette
	cb := sb.ClientBoundsPixels()
	w, h := int(cb.Width), int(cb.Height)
	hdc := windows.Handle(canvas.HDC())
	view.FillRect(hdc, 0, 0, w, h, uint32(effectiveBg(sb.Parent(), p)))

	dpi := canvas.DPI()
	trackH := 6 * dpi / 96
	y := (h - trackH) / 2
	radius := trackH / 2
	view.FillRoundRect(hdc, 0, y, w, trackH, radius, uint32(p.Border), uint32(p.Border))

	frac := 0.0
	if sb.frames > 1 {
		frac = float64(sb.pos) / float64(sb.frames-1)
	}
	if frac > 0 {
		fw := int(float64(w) * frac)
		if fw < trackH {
			fw = trackH
		}
		view.FillRoundRect(hdc, 0, y, fw, trackH, radius, uint32(p.Accent), uint32(p.Accent))
	}

	d := 12 * dpi / 96
	cx := int(float64(w-d) * frac)
	view.FillRoundRect(hdc, cx, (h-d)/2, d, d, d/2, uint32(p.Accent), uint32(p.Surface))
	return nil
}

// playerDialog 回放窗口状态：帧位置只在 UI 线程读写，定时推进由协程投递。
type playerDialog struct {
	dlg     *walk.Dialog
	view    *playerView
	bar     *seekBar
	playBtn *flatButton
	timeLbl *walk.Label
	rec     *recording.Reader

	pos     int
	playing atomic.Bool
	closed  atomic.Bool
}

// openPlayback 选择录制文件并打开回放窗口。
func (a *App) openPlayback() {
	dlg := walk.FileDialog{
		Title:  i18n.T("player.openTitle"),
		Filter: i18n.T("player.filter"),
	}
	ok, err := dlg.ShowOpen(a.mw)
	if err != nil || !ok {
		return
	}
	showPlayerDialog(a.mw, dlg.FilePath)
}

// showPlayerDialog 打开内置播放器回放 MJPEG AVI 录制文件。
func showPlayerDialog(owner walk.Form, path string) {
	rec, err := recording.Open(path)
	if err != nil {
		walk.MsgBox(owner, i18n.T("player.title"), i18n.T("player.openFailed", "err", err.Error()),
			walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	dlg, vb := newDialogScaffoldResizable(owner, i18n.T("player.title")+" - "+filepath.Base(path), 960, 640)
	if dlg == nil {
		rec.Close()
		return
	}
	p := &playerDialog{dlg: dlg, rec: rec}

	pv, err := newPlayerView(dlg)
	if err != nil {
		rec.Close()
		dlg.Dispose()
		return
	}
	p.view = pv
	_ = vb.SetStretchFactor(pv, 1)

	row, err := walk.NewComposite(dlg)
	if err != nil {
		rec.Close()
		dlg.Dispose()
		return
	}
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	row.SetLayout(hb)
	_ = row.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})

	toggle := func() { p.togglePlay() }
	step := func(n int) { p.step(n) }

	if p.playBtn, err = newFlatButtonSized(row, i18n.T("player.play"), true, 88, 36, toggle); err != nil {
		rec.Close()
		dlg.Dispose()
		return
	}
	_, _ = newFlatButtonSized(row, i18n.T("player.prev"), false, 76, 36, func() { step(-1) })
	_, _ = newFlatButtonSized(row, i18n.T("player.next"), false, 76, 36, func() { step(1) })

	if p.bar, err = newSeekBar(row, rec.Frames, func(i int) { p.showFrame(i) }); err != nil {
		rec.Close()
		dlg.Dispose()
		return
	}
	_ = hb.SetStretchFactor(p.bar, 1)

	if p.timeLbl, err = walk.NewLabel(row); err != nil {
		rec.Close()
		dlg.Dispose()
		return
	}
	_ = p.timeLbl.SetMinMaxSize(walk.Size{Width: 108}, walk.Size{Width: 108})

	_, _ = newFlatButtonSized(row, i18n.T("common.close"), false, 76, 36, func() { dlg.Cancel() })

	bindDialogKeys(dlg, toggle, func() { dlg.Cancel() })
	addShortcut := func(key walk.Key, fn func()) {
		act := walk.NewAction()
		if err := act.SetShortcut(walk.Shortcut{Key: key}); err != nil {
			return
		}
		act.Triggered().Attach(fn)
		_ = dlg.ShortcutActions().Add(act)
	}
	addShortcut(walk.KeySpace, toggle)
	addShortcut(walk.KeyLeft, func() { step(-1) })
	addShortcut(walk.KeyRight, func() { step(1) })

	p.showFrame(0)
	themeAll(dlg, activePalette)

	// 按文件帧率推进：定时器只标记“该前进一帧”，解码仍在 UI 线程完成，
	// 避免与控件绘制并发访问图像。
	done := make(chan struct{})
	fps := rec.FPS
	if fps <= 0 {
		fps = 10
	}
	go func() {
		ticker := time.NewTicker(time.Second / time.Duration(fps))
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if !p.playing.Load() || p.closed.Load() {
					continue
				}
				dlg.Synchronize(func() {
					if p.closed.Load() {
						return
					}
					if p.pos+1 >= p.rec.Frames {
						p.setPlaying(false)
						return
					}
					p.showFrame(p.pos + 1)
				})
			}
		}
	}()

	dlg.Run()
	p.closed.Store(true)
	close(done)
	rec.Close()
}

// togglePlay 播放/暂停；停在末帧时再次播放从头开始。
func (p *playerDialog) togglePlay() {
	if p.playing.Load() {
		p.setPlaying(false)
		return
	}
	if p.pos >= p.rec.Frames-1 {
		p.showFrame(0)
	}
	p.setPlaying(true)
}

func (p *playerDialog) setPlaying(on bool) {
	if p.playing.Swap(on) == on {
		return
	}
	if on {
		p.playBtn.SetText(i18n.T("player.pause"))
	} else {
		p.playBtn.SetText(i18n.T("player.play"))
	}
}

// step 逐帧前进/后退，操作时暂停播放。
func (p *playerDialog) step(n int) {
	p.setPlaying(false)
	p.showFrame(p.pos + n)
}

// showFrame 解码并显示指定帧。
func (p *playerDialog) showFrame(i int) {
	if i < 0 {
		i = 0
	}
	if i >= p.rec.Frames {
		i = p.rec.Frames - 1
	}
	if i < 0 {
		return
	}
	p.pos = i
	if data, err := p.rec.Frame(i); err == nil {
		if img, derr := jpeg.Decode(bytes.NewReader(data)); derr == nil {
			p.view.setImage(toRGBA(img))
		}
	}
	p.bar.setPos(i)
	p.timeLbl.SetText(p.timeText(i))
}

// timeText 生成「当前时间 / 总时长」文本。
func (p *playerDialog) timeText(i int) string {
	fps := p.rec.FPS
	if fps <= 0 {
		fps = 10
	}
	cur := time.Duration(float64(i)/float64(fps)) * time.Second
	total := time.Duration(float64(p.rec.Frames)/float64(fps)) * time.Second
	return fmt.Sprintf("%s / %s", formatPlayTime(cur), formatPlayTime(total))
}

func formatPlayTime(d time.Duration) string {
	sec := int(d / time.Second)
	if sec < 0 {
		sec = 0
	}
	h, m, s := sec/3600, sec%3600/60, sec%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

// toRGBA 把任意解码结果转为绘图接口需要的 *image.RGBA。
func toRGBA(img image.Image) *image.RGBA {
	if r, ok := img.(*image.RGBA); ok {
		return r
	}
	b := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	return dst
}
