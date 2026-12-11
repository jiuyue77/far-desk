//go:build windows

package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/filectl"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/session"
)

// fileEntry 文件面板中的一行。
type fileEntry struct {
	Dir     bool
	Drive   bool // 盘符行：Name 仅用于显示，Path 才是真实路径
	Name    string
	Path    string
	Size    int64
	ModTime time.Time
}

// fileModel 文件表格模型。
type fileModel struct {
	walk.TableModelBase
	rows []fileEntry
}

func (m *fileModel) RowCount() int { return len(m.rows) }

func (m *fileModel) Value(row, col int) interface{} {
	if row < 0 || row >= len(m.rows) {
		return ""
	}
	e := m.rows[row]
	switch col {
	case 0:
		if e.Dir && !e.Drive && !strings.HasSuffix(e.Name, `\`) {
			return e.Name + `\`
		}
		return e.Name
	case 1:
		if e.Dir {
			return ""
		}
		return humanBytes(e.Size)
	case 2:
		if e.ModTime.IsZero() {
			return ""
		}
		return e.ModTime.Format("2006-01-02 15:04")
	}
	return ""
}

func (m *fileModel) set(rows []fileEntry) {
	m.rows = rows
	m.PublishRowsReset()
}

func (m *fileModel) at(i int) (fileEntry, bool) {
	if i < 0 || i >= len(m.rows) {
		return fileEntry{}, false
	}
	return m.rows[i], true
}

// xferTask 传输队列中的一项（单个文件或目录）。
type xferTask struct {
	label string
	run   func(*filectl.Client, filectl.ProgressFunc) (filectl.Progress, error)
}

// fileDialog 双栏文件面板：上为受控端，下为本机。
type fileDialog struct {
	dlg   *walk.Dialog
	sv    *sessionView
	sess  *session.Viewer
	files *filectl.Client
	// workers 两个并发传输客户端：控制通道按传输 ID 过滤响应，可同时跑两路。
	workers []*filectl.Client

	remotePath  string // 空表示盘符列表
	localDir    string
	remoteModel *fileModel
	localModel  *fileModel

	remoteTV      *walk.TableView
	localTV       *walk.TableView
	remoteGrid    *fileGrid
	localGrid     *fileGrid
	remoteBar     *pathBar
	localBar      *pathBar
	remoteIcons   bool
	localIcons    bool
	remoteModeBtn *flatButton
	localModeBtn  *flatButton
	status        *walk.Label
	progress      *walk.ProgressBar
	closeBtn      *flatButton
	retryBtn      *flatButton
	queueBtn      *flatButton
	queuePanel    *walk.Composite
	queueText     *walk.TextEdit
	buttons       []*flatButton

	// 传输队列：串行执行，失败项保留供重试。
	queueMu sync.Mutex
	queue   []*xferTask
	failed  []*xferTask
	running bool
	qTotal  int
	qDone   int

	restoreFPS int
	busy       atomic.Bool
}

// showFiles 打开文件管理面板。restoreFPS 为传输结束后恢复的采集帧率。
func showFiles(owner walk.Form, sv *sessionView, title string, restoreFPS int) {
	d := &fileDialog{
		sv:          sv,
		sess:        sv.viewer,
		files:       sv.files,
		remoteModel: &fileModel{},
		localModel:  &fileModel{},
		restoreFPS:  restoreFPS,
	}
	if d.restoreFPS <= 0 {
		d.restoreFPS = 30
	}
	if err := d.build(owner, title); err != nil {
		return
	}
	// 两个并发传输通道：各自持有独立客户端，控制响应按传输 ID 过滤互不干扰。
	for i := 0; i < 2; i++ {
		job := filectl.New(sv.viewer)
		job.SetConflict(sv.files.Conflict())
		job.SetReservations(sv.reservations)
		d.workers = append(d.workers, job)
		sv.addFileSink(job)
	}
	defer func() {
		for _, c := range d.workers {
			sv.removeFileSink(c)
		}
	}()
	d.dlg.Run()
}

func (d *fileDialog) build(owner walk.Form, title string) error {
	dlg, vb := newDialogScaffoldResizable(owner, i18n.T("files.title", "name", title), 900, 620)
	if dlg == nil {
		return fmt.Errorf("创建文件面板失败")
	}
	d.dlg = dlg

	// 主体：左侧上下两个文件区，右侧可折叠的传输队列抽屉。
	body, _ := walk.NewComposite(dlg)
	bodyBox := walk.NewHBoxLayout()
	bodyBox.SetMargins(walk.Margins{})
	bodyBox.SetSpacing(10)
	body.SetLayout(bodyBox)
	panes, _ := walk.NewComposite(body)
	paneBox := walk.NewVBoxLayout()
	paneBox.SetMargins(walk.Margins{})
	paneBox.SetSpacing(10)
	panes.SetLayout(paneBox)
	_ = bodyBox.SetStretchFactor(panes, 1000)

	// 受控端
	remoteGroup := sectionCard(panes, i18n.T("files.remote"))
	var remoteBtns []*flatButton
	d.remoteBar, remoteBtns = newPathBar(remoteGroup, i18n.T("files.path"),
		func(p string) { d.reloadRemote(p) },
		func(p string) { d.reloadRemote(p) },
		[]rowButton{
			{text: i18n.T("files.up"), fn: d.remoteUp},
			{text: i18n.T("files.refresh"), fn: func() { d.reloadRemote(d.remotePath) }},
			{text: i18n.T("files.mkdir"), fn: d.mkdir},
			{text: i18n.T("files.delete"), fn: d.remove},
			{text: i18n.T("files.rename"), fn: d.rename},
			{text: i18n.T("files.download"), fn: d.download},
			{text: i18n.T("files.view"), icon: "grid", fn: func() { d.setIconMode(true, !d.remoteIcons) }},
		})
	if n := len(remoteBtns); n > 0 {
		d.remoteModeBtn = remoteBtns[n-1]
	}
	d.buttons = append(d.buttons, remoteBtns...)

	tv, err := walk.NewTableView(remoteGroup)
	if err != nil {
		dlg.Dispose()
		return err
	}
	d.remoteTV = tv
	addFileColumns(tv)
	_ = tv.SetModel(d.remoteModel)
	_ = tv.SetMultiSelection(true)
	tv.SetCellStyler(&themeStyler{tv: tv})
	if cvb, ok := remoteGroup.Layout().(*walk.BoxLayout); ok {
		_ = cvb.SetStretchFactor(tv, 1000)
	}
	tv.ItemActivated().Attach(func() {
		if e, ok := d.pick(d.remoteTV, d.remoteModel); ok {
			if e.Dir {
				d.reloadRemote(entryPath(d.remotePath, e))
				return
			}
			d.enqueue(d.remoteTasks([]fileEntry{e}))
		}
	})
	d.buildRemoteMenu()
	if grid, gerr := newFileGrid(remoteGroup, i18n.T("files.remote"),
		func(e fileEntry) { d.openEntry(true, e) },
		func(e fileEntry) { d.showGridMenu(true, e) }); gerr == nil {
		d.remoteGrid = grid
		grid.SetVisible(false)
		if cvb, ok := remoteGroup.Layout().(*walk.BoxLayout); ok {
			_ = cvb.SetStretchFactor(grid, 1000)
		}
	}

	// 本机
	localGroup := sectionCard(panes, i18n.T("files.local"))
	d.localDir = defaultLocalDir()
	var localBtns []*flatButton
	d.localBar, localBtns = newPathBar(localGroup, i18n.T("files.path"),
		func(p string) { d.reloadLocal(p) },
		func(p string) { d.reloadLocal(p) },
		[]rowButton{
			{text: i18n.T("files.up"), fn: d.localUp},
			{text: i18n.T("files.refresh"), fn: func() { d.reloadLocal(d.localDir) }},
			{text: i18n.T("files.upload"), fn: d.upload},
			{text: i18n.T("files.view"), icon: "grid", fn: func() { d.setIconMode(false, !d.localIcons) }},
		})
	if n := len(localBtns); n > 0 {
		d.localModeBtn = localBtns[n-1]
	}
	d.buttons = append(d.buttons, localBtns...)

	ltv, err := walk.NewTableView(localGroup)
	if err != nil {
		dlg.Dispose()
		return err
	}
	d.localTV = ltv
	addFileColumns(ltv)
	_ = ltv.SetModel(d.localModel)
	_ = ltv.SetMultiSelection(true)
	ltv.SetCellStyler(&themeStyler{tv: ltv})
	if cvb, ok := localGroup.Layout().(*walk.BoxLayout); ok {
		_ = cvb.SetStretchFactor(ltv, 1000)
	}
	ltv.ItemActivated().Attach(func() {
		if e, ok := d.pick(d.localTV, d.localModel); ok {
			if e.Dir {
				d.reloadLocal(filepath.Join(d.localDir, e.Name))
				return
			}
			d.enqueue(d.localTasks([]fileEntry{e}))
		}
	})
	d.buildLocalMenu()
	if grid, gerr := newFileGrid(localGroup, i18n.T("files.local"),
		func(e fileEntry) { d.openEntry(false, e) },
		func(e fileEntry) { d.showGridMenu(false, e) }); gerr == nil {
		d.localGrid = grid
		grid.SetVisible(false)
		if cvb, ok := localGroup.Layout().(*walk.BoxLayout); ok {
			_ = cvb.SetStretchFactor(grid, 1000)
		}
	}
	// 两张卡片均分多余高度，底栏高度固定。
	_ = paneBox.SetStretchFactor(remoteGroup, 1)
	_ = paneBox.SetStretchFactor(localGroup, 1)
	_ = vb.SetStretchFactor(body, 1000)

	// 传输队列抽屉：宽 240，可折叠，关闭后文件区占满整行。
	queuePanel, _ := walk.NewComposite(body)
	queuePanel.SetName("card")
	queueLayout := walk.NewVBoxLayout()
	queueLayout.SetMargins(walk.Margins{HNear: 8, VNear: 8, HFar: 8, VFar: 8})
	queueLayout.SetSpacing(6)
	queuePanel.SetLayout(queueLayout)
	_ = queuePanel.SetMinMaxSize(walk.Size{Width: 240}, walk.Size{Width: 240})
	d.queuePanel = queuePanel
	if head, herr := walk.NewComposite(queuePanel); herr == nil {
		headBox := walk.NewHBoxLayout()
		headBox.SetMargins(walk.Margins{})
		headBox.SetSpacing(6)
		head.SetLayout(headBox)
		if lbl, lerr := walk.NewLabel(head); lerr == nil {
			lbl.SetName("section")
			lbl.SetText(i18n.T("files.queueTitle"))
		}
		_, _ = walk.NewHSpacer(head)
		if btn, berr := newFlatIconButton(head, "close", 24, 24, i18n.T("common.close"), func() {
			queuePanel.SetVisible(false)
		}); berr == nil {
			_ = btn
		}
	}
	d.queueText, _ = walk.NewTextEdit(queuePanel)
	if d.queueText != nil {
		d.queueText.SetReadOnly(true)
		_ = queueLayout.SetStretchFactor(d.queueText, 1000)
	}
	queuePanel.SetVisible(false)

	// 底部状态 + 进度条 + 关闭
	bottom, _ := walk.NewComposite(dlg)
	hb := walk.NewHBoxLayout()
	hb.SetMargins(walk.Margins{})
	hb.SetSpacing(10)
	bottom.SetLayout(hb)
	// 底栏高度固定，避免窗口拉高时自绘按钮被拉伸。
	_ = bottom.SetMinMaxSize(walk.Size{}, walk.Size{Height: 36})
	d.status, _ = walk.NewLabel(bottom)
	d.status.SetName("dim")
	if pbar, err := walk.NewProgressBar(bottom); err == nil {
		d.progress = pbar
		pbar.SetRange(0, 100)
		pbar.SetValue(0)
		// 空闲时不显示进度条，避免底栏出现一条空白轨道。
		pbar.SetVisible(false)
		_ = pbar.SetMinMaxSize(walk.Size{Width: 220, Height: 18}, walk.Size{Width: 220, Height: 18})
	}
	retryBtn, _ := newFlatButtonSized(bottom, i18n.T("files.retry"), false, 84, 30, func() { d.retryFailed() })
	d.retryBtn = retryBtn
	if retryBtn != nil {
		retryBtn.SetVisible(false)
	}
	d.buttons = append(d.buttons, retryBtn)
	d.queueBtn, _ = newFlatButtonSized(bottom, i18n.T("files.queue"), false, 96, 30, func() {
		if d.queuePanel != nil {
			d.queuePanel.SetVisible(!d.queuePanel.Visible())
			d.updateQueueView()
		}
	})
	_, _ = walk.NewHSpacer(bottom)
	closeBtn, _ := newFlatButtonSized(bottom, i18n.T("common.close"), false, 96, 36, func() { dlg.Cancel() })
	d.closeBtn = closeBtn
	bindDialogKeys(dlg, nil, func() { dlg.Cancel() })
	dlg.DropFiles().Attach(func(paths []string) { d.dropUpload(paths) })
	// 传输/远端操作期间禁止关闭，避免协程回调落到已销毁的对话框上。
	dlg.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if d.busy.Load() {
			*canceled = true
		}
	})

	themeAll(dlg, activePalette)
	d.updateQueueView()
	d.reloadRemote("")
	d.reloadLocal(d.localDir)
	return nil
}

type rowButton struct {
	text string
	icon string
	fn   func()
}

// setIconMode 切换列表/图标视图，两种视图共用同一份目录数据。
func (d *fileDialog) setIconMode(remote, icons bool) {
	if remote {
		d.remoteIcons = icons
		if d.remoteTV != nil {
			d.remoteTV.SetVisible(!icons)
		}
		if d.remoteGrid != nil {
			d.remoteGrid.SetVisible(icons)
		}
		if d.remoteModeBtn != nil {
			d.remoteModeBtn.icon = "list"
			if !icons {
				d.remoteModeBtn.icon = "grid"
			}
			d.remoteModeBtn.Invalidate()
		}
		return
	}
	d.localIcons = icons
	if d.localTV != nil {
		d.localTV.SetVisible(!icons)
	}
	if d.localGrid != nil {
		d.localGrid.SetVisible(icons)
	}
	if d.localModeBtn != nil {
		d.localModeBtn.icon = "list"
		if !icons {
			d.localModeBtn.icon = "grid"
		}
		d.localModeBtn.Invalidate()
	}
}

// openEntry 双击打开：目录进入，文件直接传输。
func (d *fileDialog) openEntry(remote bool, e fileEntry) {
	if remote {
		if e.Dir {
			d.reloadRemote(entryPath(d.remotePath, e))
			return
		}
		d.enqueue(d.remoteTasks([]fileEntry{e}))
		return
	}
	if e.Dir {
		d.reloadLocal(filepath.Join(d.localDir, e.Name))
		return
	}
	d.enqueue(d.localTasks([]fileEntry{e}))
}

// showGridMenu 图标视图右键菜单：打开、传输、刷新。
func (d *fileDialog) showGridMenu(remote bool, e fileEntry) {
	entries := []menuEntry{
		{id: 1, text: i18n.T("files.open"), icon: "folder", enabled: true},
	}
	if remote {
		entries = append(entries, menuEntry{id: 2, text: i18n.T("files.download"), icon: "download", enabled: true})
	} else {
		entries = append(entries, menuEntry{id: 2, text: i18n.T("files.upload"), icon: "upload", enabled: true})
	}
	entries = append(entries, menuEntry{id: 3, text: i18n.T("files.refresh"), icon: "refresh", enabled: true})
	switch popupMenuAt(d.dlg, entries, nil) {
	case 1:
		d.openEntry(remote, e)
	case 2:
		if remote {
			d.enqueue(d.remoteTasks([]fileEntry{e}))
		} else {
			d.enqueue(d.localTasks([]fileEntry{e}))
		}
	case 3:
		if remote {
			d.reloadRemote(d.remotePath)
		} else {
			d.reloadLocal(d.localDir)
		}
	}
}

// dropUpload 把资源管理器拖入的文件直接上传到当前远端目录。
func (d *fileDialog) dropUpload(paths []string) {
	if len(paths) == 0 {
		return
	}
	remoteDir := d.remotePath
	if remoteDir == "" {
		d.setStatus(i18n.T("files.select"))
		return
	}
	tasks := make([]*xferTask, 0, len(paths))
	for _, p := range paths {
		path := p
		tasks = append(tasks, &xferTask{
			label: i18n.T("files.uploadLabel") + " " + filepath.Base(path),
			run: func(c *filectl.Client, fn filectl.ProgressFunc) (filectl.Progress, error) {
				return c.Upload(path, remoteDir, fn)
			},
		})
	}
	d.enqueue(tasks)
}

func addFileColumns(tv *walk.TableView) {
	cols := []struct {
		title string
		width int
	}{
		{i18n.T("files.name"), 380},
		{i18n.T("files.size"), 100},
		{i18n.T("files.modified"), 150},
	}
	for _, c := range cols {
		col := walk.NewTableViewColumn()
		col.SetTitle(c.title)
		col.SetWidth(c.width)
		_ = tv.Columns().Add(col)
	}
}

// menuItem 右键菜单项（sep 为分隔线）。
type menuItem struct {
	key string
	fn  func()
	sep bool
}

// buildTableMenu 构建表格右键菜单，右键时先选中悬停行。
func buildTableMenu(owner walk.Form, tv *walk.TableView, items []menuItem) {
	entries := make([]menuEntry, 0, len(items))
	for _, it := range items {
		entry := menuEntry{id: uint32(len(entries) + 1), enabled: true}
		if it.sep {
			entry.separator = true
			entries = append(entries, entry)
			continue
		}
		entry.text = i18n.T(it.key)
		entry.run = it.fn
		switch {
		case strings.Contains(it.key, "delete"):
			entry.icon, entry.danger = "trash", true
		case strings.Contains(it.key, "rename"):
			entry.icon = "edit"
		case strings.Contains(it.key, "download"):
			entry.icon = "download"
		case strings.Contains(it.key, "upload"):
			entry.icon = "upload"
		case strings.Contains(it.key, "refresh"):
			entry.icon = "refresh"
		default:
			entry.icon = "folder"
		}
		entries = append(entries, entry)
	}
	tv.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.RightButton {
			return
		}
		if i := tv.IndexAt(x, y); i >= 0 {
			_ = tv.SetCurrentIndex(i)
			_ = tv.SetSelectedIndexes([]int{i})
		}
		if id := popupMenuAt(owner, entries, nil); id != 0 {
			for _, entry := range entries {
				if entry.id == id && entry.run != nil {
					entry.run()
					break
				}
			}
		}
	})
}

func (d *fileDialog) buildRemoteMenu() {
	buildTableMenu(d.dlg, d.remoteTV, []menuItem{
		{key: "files.open", fn: d.openRemote},
		{key: "files.download", fn: d.download},
		{sep: true},
		{key: "files.mkdir", fn: d.mkdir},
		{key: "files.rename", fn: d.rename},
		{key: "files.delete", fn: d.remove},
		{sep: true},
		{key: "common.refresh", fn: func() { d.reloadRemote(d.remotePath) }},
	})
}

func (d *fileDialog) buildLocalMenu() {
	buildTableMenu(d.dlg, d.localTV, []menuItem{
		{key: "files.open", fn: d.openLocal},
		{key: "files.upload", fn: d.upload},
		{sep: true},
		{key: "common.refresh", fn: func() { d.reloadLocal(d.localDir) }},
	})
}

// openRemote 双击/右键打开：目录进入，文件直接下载。
func (d *fileDialog) openRemote() {
	e, ok := d.pick(d.remoteTV, d.remoteModel)
	if !ok {
		return
	}
	if e.Dir {
		d.reloadRemote(entryPath(d.remotePath, e))
		return
	}
	d.enqueue(d.remoteTasks([]fileEntry{e}))
}

// openLocal 双击/右键打开：目录进入，文件直接上传。
func (d *fileDialog) openLocal() {
	e, ok := d.pick(d.localTV, d.localModel)
	if !ok {
		return
	}
	if e.Dir {
		d.reloadLocal(filepath.Join(d.localDir, e.Name))
		return
	}
	d.enqueue(d.localTasks([]fileEntry{e}))
}

func (d *fileDialog) setStatus(text string) {
	if d.status != nil {
		_ = d.status.SetText(text)
	}
}

func (d *fileDialog) updateQueueView() {
	if d.queueText == nil || d.queueBtn == nil {
		return
	}
	d.queueMu.Lock()
	pending := append([]*xferTask(nil), d.queue...)
	failed := append([]*xferTask(nil), d.failed...)
	running := d.running
	d.queueMu.Unlock()

	lines := make([]string, 0, len(pending)+len(failed)+1)
	if running {
		lines = append(lines, i18n.T("files.queue.running"))
	}
	for _, task := range pending {
		lines = append(lines, i18n.T("files.queue.pending", "label", task.label))
	}
	for _, task := range failed {
		lines = append(lines, i18n.T("files.queue.failed", "label", task.label))
	}
	if len(lines) == 0 {
		lines = append(lines, i18n.T("files.queue.empty"))
	}
	_ = d.queueText.SetText(strings.Join(lines, "\r\n"))
	d.queueBtn.SetText(fmt.Sprintf("%s (%d)", i18n.T("files.queue"), len(pending)+len(failed)))
}

// setBusy 统一启停操作按钮，避免并发操作同一传输通道。
func (d *fileDialog) setBusy(b bool) {
	d.busy.Store(b)
	for _, btn := range d.buttons {
		if btn != nil {
			btn.SetActive(!b)
		}
	}
	if d.closeBtn != nil {
		d.closeBtn.SetActive(!b)
	}
}

// setProgress 更新进度条（0~100）。
func (d *fileDialog) setProgress(pct float64) {
	if d.progress == nil {
		return
	}
	v := int(pct + 0.5)
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	d.progress.SetValue(v)
}

// throttleVideo 传输期间下调受控端采集帧率以让出带宽，结束后恢复。
func (d *fileDialog) throttleVideo(on bool) {
	if d.sess == nil {
		return
	}
	if on {
		d.sess.SetRemoteFPS(5)
		return
	}
	d.sess.SetRemoteFPS(d.restoreFPS)
}

// pick 取表格当前选中项（优先当前焦点行）。
func (d *fileDialog) pick(tv *walk.TableView, model *fileModel) (fileEntry, bool) {
	indexes := tv.SelectedIndexes()
	if len(indexes) == 0 {
		if i := tv.CurrentIndex(); i >= 0 {
			indexes = []int{i}
		}
	}
	if len(indexes) == 0 {
		return fileEntry{}, false
	}
	return model.at(indexes[0])
}

// picks 取表格全部选中项。
func (d *fileDialog) picks(tv *walk.TableView, model *fileModel) []fileEntry {
	indexes := tv.SelectedIndexes()
	if len(indexes) == 0 {
		if i := tv.CurrentIndex(); i >= 0 {
			indexes = []int{i}
		}
	}
	out := make([]fileEntry, 0, len(indexes))
	for _, i := range indexes {
		if e, ok := model.at(i); ok {
			out = append(out, e)
		}
	}
	return out
}

// ---- 目录加载 ----

func (d *fileDialog) reloadRemote(path string) {
	go func() {
		var rows []fileEntry
		var newPath string
		var err error
		if path == "" {
			var drives []proto.FileDrive
			drives, err = d.files.Drives()
			if err == nil {
				rows = make([]fileEntry, 0, len(drives))
				for _, dr := range drives {
					name := dr.Path
					if dr.Label != "" {
						name = dr.Label + " (" + strings.TrimSuffix(dr.Path, `\`) + ")"
					}
					rows = append(rows, fileEntry{Dir: true, Drive: true, Name: name, Path: dr.Path, Size: dr.Total})
				}
			}
		} else {
			var resp proto.FileListResp
			resp, err = d.files.List(path)
			if err == nil {
				newPath = resp.Path
				rows = make([]fileEntry, 0, len(resp.Entries))
				for _, e := range resp.Entries {
					rows = append(rows, fileEntry{
						Dir:     e.Dir,
						Name:    e.Name,
						Size:    e.Size,
						ModTime: time.Unix(e.ModTime, 0),
					})
				}
				sortEntries(rows)
			}
		}
		d.dlg.Synchronize(func() {
			if err != nil {
				d.setStatus(i18n.T("files.err.remotePath", "err", err.Error()))
				return
			}
			d.remotePath = newPath
			d.remoteModel.set(rows)
			if d.remoteGrid != nil {
				d.remoteGrid.setRows(rows)
			}
			if d.remoteBar != nil {
				d.remoteBar.setPath(newPath)
			}
			d.setStatus("")
		})
	}()
}

func (d *fileDialog) reloadLocal(dir string) {
	rows, err := readLocalDir(dir)
	d.localDir = dir
	if err != nil {
		d.setStatus(i18n.T("files.err.localPath", "err", err.Error()))
		return
	}
	d.localModel.set(rows)
	if d.localGrid != nil {
		d.localGrid.setRows(rows)
	}
	if d.localBar != nil {
		d.localBar.setPath(dir)
	}
}

func readLocalDir(dir string) ([]fileEntry, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	rows := make([]fileEntry, 0, len(ents))
	for _, e := range ents {
		info, err := e.Info()
		if err != nil {
			continue
		}
		rows = append(rows, fileEntry{
			Dir:     e.IsDir(),
			Name:    e.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		})
	}
	sortEntries(rows)
	return rows, nil
}

func sortEntries(rows []fileEntry) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Dir != rows[j].Dir {
			return rows[i].Dir
		}
		return strings.ToLower(rows[i].Name) < strings.ToLower(rows[j].Name)
	})
}

func defaultLocalDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		downloads := filepath.Join(home, "Downloads")
		if st, err := os.Stat(downloads); err == nil && st.IsDir() {
			return downloads
		}
		return home
	}
	return `C:\`
}

// entryPath 返回进入目录时应使用的真实路径：盘符行直接用 Path，
// 普通目录则基于当前路径拼接。
func entryPath(base string, e fileEntry) string {
	if e.Path != "" {
		return e.Path
	}
	return joinRemote(base, e.Name)
}

func joinRemote(base, name string) string {
	if base == "" {
		return name
	}
	if strings.HasSuffix(base, `\`) {
		return base + name
	}
	return base + `\` + name
}

// ---- 按钮动作 ----

func (d *fileDialog) remoteUp() {
	if d.remotePath == "" {
		return
	}
	parent := filepath.Dir(d.remotePath)
	if parent == d.remotePath || parent == "." {
		parent = ""
	}
	d.reloadRemote(parent)
}

func (d *fileDialog) localUp() {
	parent := filepath.Dir(d.localDir)
	if parent == d.localDir || parent == "." {
		return
	}
	d.reloadLocal(parent)
}

func (d *fileDialog) download() {
	entries := d.picks(d.remoteTV, d.remoteModel)
	if len(entries) == 0 {
		d.setStatus(i18n.T("files.select"))
		return
	}
	d.enqueue(d.remoteTasks(entries))
}

func (d *fileDialog) upload() {
	entries := d.picks(d.localTV, d.localModel)
	if len(entries) == 0 {
		d.setStatus(i18n.T("files.select"))
		return
	}
	d.enqueue(d.localTasks(entries))
}

// remoteTasks 把远端选中项转换为下载任务（每个文件/目录一项）。
func (d *fileDialog) remoteTasks(entries []fileEntry) []*xferTask {
	if d.remotePath == "" {
		d.setStatus(i18n.T("files.select"))
		return nil
	}
	localDir := d.localDir
	tasks := make([]*xferTask, 0, len(entries))
	for _, e := range entries {
		src := joinRemote(d.remotePath, e.Name)
		tasks = append(tasks, &xferTask{
			label: i18n.T("files.downloadLabel") + " " + e.Name,
			run: func(c *filectl.Client, fn filectl.ProgressFunc) (filectl.Progress, error) {
				return c.Download(src, localDir, fn)
			},
		})
	}
	return tasks
}

// localTasks 把本机选中项转换为上传任务（每个文件/目录一项）。
func (d *fileDialog) localTasks(entries []fileEntry) []*xferTask {
	if d.remotePath == "" {
		d.setStatus(i18n.T("files.select"))
		return nil
	}
	remoteDir := d.remotePath
	tasks := make([]*xferTask, 0, len(entries))
	for _, e := range entries {
		local := filepath.Join(d.localDir, e.Name)
		tasks = append(tasks, &xferTask{
			label: i18n.T("files.uploadLabel") + " " + e.Name,
			run: func(c *filectl.Client, fn filectl.ProgressFunc) (filectl.Progress, error) {
				return c.Upload(local, remoteDir, fn)
			},
		})
	}
	return tasks
}

func (d *fileDialog) mkdir() {
	if d.remotePath == "" {
		d.setStatus(i18n.T("files.select"))
		return
	}
	name, ok := showInput(d.dlg, i18n.T("files.mkdir.title"), i18n.T("files.mkdir.prompt"), "")
	if !ok {
		return
	}
	path := joinRemote(d.remotePath, name)
	d.remoteOp("files.mkdir", func() error { return d.files.Op("mkdir", path, "") }, d.remotePath)
}

func (d *fileDialog) remove() {
	entries := d.picks(d.remoteTV, d.remoteModel)
	if d.remotePath == "" || len(entries) == 0 {
		d.setStatus(i18n.T("files.select"))
		return
	}
	for _, e := range entries {
		if walk.MsgBox(d.dlg, i18n.T("files.delete"),
			i18n.T("files.deleteConfirm", "name", e.Name),
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			return
		}
	}
	dir := d.remotePath
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, joinRemote(dir, e.Name))
	}
	d.remoteOp("files.delete", func() error {
		for _, p := range paths {
			if err := d.files.Op("delete", p, ""); err != nil {
				return err
			}
		}
		return nil
	}, dir)
}

func (d *fileDialog) rename() {
	e, ok := d.pick(d.remoteTV, d.remoteModel)
	if d.remotePath == "" || !ok {
		d.setStatus(i18n.T("files.select"))
		return
	}
	name, ok := showInput(d.dlg, i18n.T("files.rename.title"), i18n.T("files.rename.prompt"), e.Name)
	if !ok || name == e.Name {
		return
	}
	path := joinRemote(d.remotePath, e.Name)
	d.remoteOp("files.rename", func() error { return d.files.Op("rename", path, name) }, d.remotePath)
}

// remoteOp 在后台执行远端操作，完成后刷新目录。
func (d *fileDialog) remoteOp(labelKey string, fn func() error, reload string) {
	if !d.busy.CompareAndSwap(false, true) {
		d.setStatus(i18n.T("files.busy"))
		return
	}
	d.setBusy(true)
	label := i18n.T(labelKey)
	go func() {
		err := fn()
		d.dlg.Synchronize(func() {
			d.setBusy(false)
			if err != nil {
				msg := i18n.T("files.failed", "label", label, "err", err.Error())
				d.setStatus(msg)
				walk.MsgBox(d.dlg, i18n.T("common.error"), msg, walk.MsgBoxIconError)
				return
			}
			d.reloadRemote(reload)
		})
	}()
}

// enqueue 把任务加入队列并启动串行执行。
func (d *fileDialog) enqueue(tasks []*xferTask) {
	if len(tasks) == 0 {
		return
	}
	d.queueMu.Lock()
	d.queue = append(d.queue, tasks...)
	d.qTotal += len(tasks)
	left := d.qTotal - d.qDone
	if d.running || d.busy.Load() {
		d.queueMu.Unlock()
		d.updateQueueView()
		d.setStatus(i18n.T("files.queued", "n", strconv.Itoa(left)))
		return
	}
	d.running = true
	d.queueMu.Unlock()
	d.updateQueueView()
	d.kick()
}

// kick 启动新一轮执行（最多 2 个并发通道）。
func (d *fileDialog) kick() {
	if !d.busy.CompareAndSwap(false, true) {
		return
	}
	d.setBusy(true)
	d.setProgress(0)
	if d.progress != nil {
		d.progress.SetVisible(true)
	}
	d.throttleVideo(true)
	go d.runQueue()
}

// runQueue 以 2 个并发通道执行队列，失败的保留供重试。
func (d *fileDialog) runQueue() {
	tasks := make(chan *xferTask, len(d.workers))
	var wg sync.WaitGroup
	for _, c := range d.workers {
		wg.Add(1)
		go func(c *filectl.Client) {
			defer wg.Done()
			for task := range tasks {
				d.runTask(c, task)
			}
		}(c)
	}
	for {
		d.queueMu.Lock()
		if len(d.queue) == 0 {
			d.running = false
			d.queueMu.Unlock()
			break
		}
		task := d.queue[0]
		d.queue = d.queue[1:]
		d.qDone++
		d.queueMu.Unlock()
		d.ui(d.updateQueueView)
		tasks <- task
	}
	close(tasks)
	wg.Wait()
	d.finishQueue()
}

// runTask 执行单个任务并刷新进度；2 个通道并行时进度条显示最近更新的任务。
func (d *fileDialog) runTask(c *filectl.Client, task *xferTask) {
	// 同名校验策略可能随时被设置对话框修改，执行前同步到本次使用的通道客户端。
	c.SetConflict(d.files.Conflict())
	d.queueMu.Lock()
	index, total := d.qDone, d.qTotal
	d.queueMu.Unlock()
	label := task.label
	if total > 1 {
		label = i18n.T("files.queueItem", "i", strconv.Itoa(index),
			"n", strconv.Itoa(total), "label", label)
	}
	startMsg := i18n.T("files.transferring", "label", label, "pct", "0",
		"done", "-", "total", "-", "speed", "0", "eta", "-")
	d.dlg.Synchronize(func() { d.setStatus(startMsg) })
	start := time.Now()
	p, err := task.run(c, func(p filectl.Progress) {
		msg := i18n.T("files.transferring",
			"label", label,
			"pct", fmt.Sprintf("%.0f", p.Percent),
			"done", humanBytes(p.Done),
			"total", humanBytes(p.Total),
			"speed", fmt.Sprintf("%.1f", p.SpeedMBps),
			"eta", formatETA(p.RemainingSec))
		d.dlg.Synchronize(func() {
			d.setStatus(msg)
			d.setProgress(p.Percent)
		})
	})

	d.queueMu.Lock()
	if err != nil {
		d.failed = append(d.failed, task)
	}
	d.queueMu.Unlock()
	d.ui(d.updateQueueView)

	d.dlg.Synchronize(func() {
		if err != nil {
			d.setStatus(i18n.T("files.failed", "label", label, "err", err.Error()))
			return
		}
		d.setStatus(i18n.T("files.done", "label", label,
			"total", humanBytes(p.Total),
			"elapsed", time.Since(start).Truncate(time.Millisecond).String()))
		d.setProgress(100)
	})
}

// formatETA 把剩余秒数格式化为 m分s秒。
func formatETA(sec float64) string {
	if sec <= 0 || sec > 24*3600 {
		return "-"
	}
	s := int(sec + 0.5)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm%02ds", s/60, s%60)
}

// finishQueue 队列结束后恢复帧率、刷新目录，并保留失败项供重试。
func (d *fileDialog) finishQueue() {
	d.ui(func() {
		d.setBusy(false)
		d.throttleVideo(false)
		d.queueMu.Lock()
		failed := len(d.failed)
		pending := len(d.queue)
		total, done := d.qTotal, d.qDone
		if pending == 0 {
			d.qTotal, d.qDone = 0, 0
		}
		d.queueMu.Unlock()
		d.updateQueueView()
		if pending > 0 {
			// 收尾期间新加入的任务进入下一轮，避免被 busy 状态丢弃。
			d.queueMu.Lock()
			d.running = true
			d.queueMu.Unlock()
			d.kick()
			return
		}
		if failed > 0 {
			if d.progress != nil {
				d.progress.SetVisible(false)
			}
			if d.retryBtn != nil {
				d.retryBtn.SetVisible(true)
			}
			d.setStatus(i18n.T("files.queueFailed", "n", strconv.Itoa(failed)))
			d.sv.app.notifyT(notifyWarning, "toast.title.transfer", "files.queueFailed", "n", strconv.Itoa(failed))
			return
		}
		if d.retryBtn != nil {
			d.retryBtn.SetVisible(false)
		}
		d.setProgress(0)
		if d.progress != nil {
			d.progress.SetVisible(false)
		}
		if total > 0 {
			d.sv.app.notifyT(notifySuccess, "toast.title.transfer", "files.queueDone", "n", strconv.Itoa(done))
		}
		d.reloadLocal(d.localDir)
		if d.remotePath != "" {
			d.reloadRemote(d.remotePath)
		}
	})
}

// retryFailed 重新入队失败任务（自动按已有文件继续传输）。
func (d *fileDialog) retryFailed() {
	d.queueMu.Lock()
	tasks := d.failed
	d.failed = nil
	d.queueMu.Unlock()
	if len(tasks) == 0 {
		return
	}
	d.enqueue(tasks)
}

// ui 把 fn 投递到对话框线程执行。
func (d *fileDialog) ui(fn func()) {
	if d.dlg == nil || d.dlg.IsDisposed() {
		return
	}
	d.dlg.Synchronize(fn)
}

// showInput 单行文本输入对话框。
func showInput(owner walk.Form, title, prompt, value string) (string, bool) {
	dlg, _ := newDialogScaffold(owner, title, 400, 190)
	if dlg == nil {
		return "", false
	}

	label, _ := walk.NewLabel(dlg)
	if label != nil {
		_ = label.SetText(prompt)
	}
	edit, _ := newFieldEdit(dlg)
	if edit != nil {
		edit.SetText(value)
	}

	out := ""
	confirmed := false
	dialogButtons(dlg, i18n.T("common.ok"), i18n.T("common.cancel"), func() {
		out = strings.TrimSpace(edit.Text())
		if out == "" {
			return
		}
		confirmed = true
		dlg.Accept()
	})
	dlg.Starting().Attach(func() {
		if edit != nil {
			_ = edit.SetFocus()
		}
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	return out, confirmed
}
