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
	run   func(filectl.ProgressFunc) (filectl.Progress, error)
}

// fileDialog 双栏文件面板：上为受控端，下为本机。
type fileDialog struct {
	dlg   *walk.Dialog
	sess  *session.Viewer
	files *filectl.Client

	remotePath  string // 空表示盘符列表
	localDir    string
	remoteModel *fileModel
	localModel  *fileModel

	remoteTV       *walk.TableView
	localTV        *walk.TableView
	remotePathEdit *walk.LineEdit
	localPathEdit  *walk.LineEdit
	status         *walk.Label
	progress       *walk.ProgressBar
	closeBtn       *walk.PushButton
	retryBtn       *walk.PushButton
	buttons        []*walk.PushButton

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
func showFiles(owner walk.Form, sess *session.Viewer, files *filectl.Client, title string, restoreFPS int) {
	d := &fileDialog{
		sess:        sess,
		files:       files,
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
	d.dlg.Run()
}

func (d *fileDialog) build(owner walk.Form, title string) error {
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return err
	}
	d.dlg = dlg
	dlg.SetTitle(i18n.T("files.title", "name", title))
	dlg.SetSize(walk.Size{Width: 980, Height: 760})
	dlg.SetLayout(walk.NewVBoxLayout())

	// 受控端
	remoteGroup, _ := walk.NewGroupBox(dlg)
	if remoteGroup != nil {
		_ = remoteGroup.SetTitle(i18n.T("files.remote"))
		remoteGroup.SetLayout(walk.NewVBoxLayout())
	}
	var remoteBtns []*walk.PushButton
	d.remotePathEdit, remoteBtns = pathRow(remoteGroup, i18n.T("files.path"), []rowButton{
		{i18n.T("files.up"), d.remoteUp},
		{i18n.T("files.refresh"), func() { d.reloadRemote(d.remotePath) }},
		{i18n.T("files.mkdir"), d.mkdir},
		{i18n.T("files.delete"), d.remove},
		{i18n.T("files.rename"), d.rename},
		{i18n.T("files.download"), d.download},
	})
	d.buttons = append(d.buttons, remoteBtns...)
	d.remotePathEdit.KeyDown().Attach(func(key walk.Key) {
		if key == walk.KeyReturn {
			d.reloadRemote(strings.TrimSpace(d.remotePathEdit.Text()))
		}
	})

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

	// 本机
	localGroup, _ := walk.NewGroupBox(dlg)
	if localGroup != nil {
		_ = localGroup.SetTitle(i18n.T("files.local"))
		localGroup.SetLayout(walk.NewVBoxLayout())
	}
	d.localDir = defaultLocalDir()
	var localBtns []*walk.PushButton
	d.localPathEdit, localBtns = pathRow(localGroup, i18n.T("files.path"), []rowButton{
		{i18n.T("files.up"), d.localUp},
		{i18n.T("files.refresh"), func() { d.reloadLocal(d.localDir) }},
		{i18n.T("files.upload"), d.upload},
	})
	d.buttons = append(d.buttons, localBtns...)
	d.localPathEdit.KeyDown().Attach(func(key walk.Key) {
		if key == walk.KeyReturn {
			d.reloadLocal(strings.TrimSpace(d.localPathEdit.Text()))
		}
	})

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

	// 底部状态 + 进度条 + 关闭
	bottom, _ := walk.NewComposite(dlg)
	bottom.SetLayout(walk.NewHBoxLayout())
	d.status, _ = walk.NewLabel(bottom)
	if pbar, err := walk.NewProgressBar(bottom); err == nil {
		d.progress = pbar
		pbar.SetRange(0, 100)
		pbar.SetValue(0)
		_ = pbar.SetMinMaxSize(walk.Size{Width: 220, Height: 18}, walk.Size{Width: 220, Height: 18})
	}
	retryBtn, _ := walk.NewPushButton(bottom)
	d.retryBtn = retryBtn
	retryBtn.SetText(i18n.T("files.retry"))
	retryBtn.SetVisible(false)
	retryBtn.Clicked().Attach(func() { d.retryFailed() })
	d.buttons = append(d.buttons, retryBtn)
	_, _ = walk.NewHSpacer(bottom)
	closeBtn, _ := walk.NewPushButton(bottom)
	d.closeBtn = closeBtn
	closeBtn.SetText(i18n.T("common.close"))
	dlg.SetCancelButton(closeBtn)
	closeBtn.Clicked().Attach(func() { dlg.Cancel() })
	// 传输/远端操作期间禁止关闭，避免协程回调落到已销毁的对话框上。
	dlg.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if d.busy.Load() {
			*canceled = true
		}
	})

	themeAll(dlg, activePalette)
	d.reloadRemote("")
	d.reloadLocal(d.localDir)
	return nil
}

type rowButton struct {
	text string
	fn   func()
}

// pathRow 创建「标签 + 路径输入框 + 按钮组」一行，返回输入框与按钮以便统一启停。
func pathRow(parent walk.Container, label string, buttons []rowButton) (*walk.LineEdit, []*walk.PushButton) {
	row, _ := walk.NewComposite(parent)
	row.SetLayout(walk.NewHBoxLayout())
	lbl, _ := walk.NewLabel(row)
	if lbl != nil {
		_ = lbl.SetText(label)
		_ = lbl.SetMinMaxSize(walk.Size{Width: 50}, walk.Size{Width: 50})
	}
	edit, _ := walk.NewLineEdit(row)
	made := make([]*walk.PushButton, 0, len(buttons))
	for _, b := range buttons {
		btn, _ := walk.NewPushButton(row)
		if btn == nil {
			continue
		}
		btn.SetText(b.text)
		fn := b.fn
		btn.Clicked().Attach(fn)
		made = append(made, btn)
	}
	return edit, made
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
func buildTableMenu(tv *walk.TableView, items []menuItem) {
	menu, err := walk.NewMenu()
	if err != nil {
		return
	}
	for _, it := range items {
		if it.sep {
			_ = menu.Actions().Add(walk.NewSeparatorAction())
			continue
		}
		act := walk.NewAction()
		_ = act.SetText(i18n.T(it.key))
		fn := it.fn
		act.Triggered().Attach(func() { fn() })
		_ = menu.Actions().Add(act)
	}
	tv.SetContextMenu(menu)
	tv.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.RightButton {
			return
		}
		if i := tv.IndexAt(x, y); i >= 0 {
			_ = tv.SetCurrentIndex(i)
			_ = tv.SetSelectedIndexes([]int{i})
		}
	})
}

func (d *fileDialog) buildRemoteMenu() {
	buildTableMenu(d.remoteTV, []menuItem{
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
	buildTableMenu(d.localTV, []menuItem{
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

// setBusy 统一启停操作按钮，避免并发操作同一传输通道。
func (d *fileDialog) setBusy(b bool) {
	d.busy.Store(b)
	for _, btn := range d.buttons {
		if btn != nil {
			btn.SetEnabled(!b)
		}
	}
	if d.closeBtn != nil {
		d.closeBtn.SetEnabled(!b)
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
			_ = d.remotePathEdit.SetText(newPath)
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
	_ = d.localPathEdit.SetText(dir)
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
			run: func(fn filectl.ProgressFunc) (filectl.Progress, error) {
				return d.files.Download(src, localDir, fn)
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
			run: func(fn filectl.ProgressFunc) (filectl.Progress, error) {
				return d.files.Upload(local, remoteDir, fn)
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
	if d.running {
		left := d.qTotal - d.qDone
		d.queueMu.Unlock()
		d.setStatus(i18n.T("files.queued", "n", strconv.Itoa(left)))
		return
	}
	d.running = true
	d.queueMu.Unlock()

	if !d.busy.CompareAndSwap(false, true) {
		d.queueMu.Lock()
		d.running = false
		d.queue = nil
		d.qTotal, d.qDone = 0, 0
		d.queueMu.Unlock()
		d.setStatus(i18n.T("files.busy"))
		return
	}
	d.setBusy(true)
	d.setProgress(0)
	d.throttleVideo(true)
	go d.runQueue()
}

// runQueue 串行执行队列中的任务，失败的保留供重试。
func (d *fileDialog) runQueue() {
	for {
		d.queueMu.Lock()
		if len(d.queue) == 0 {
			d.running = false
			d.queueMu.Unlock()
			d.finishQueue()
			return
		}
		task := d.queue[0]
		d.queue = d.queue[1:]
		d.qDone++
		index, total := d.qDone, d.qTotal
		d.queueMu.Unlock()

		label := task.label
		if total > 1 {
			label = i18n.T("files.queueItem", "i", strconv.Itoa(index),
				"n", strconv.Itoa(total), "label", label)
		}
		startMsg := i18n.T("files.transferring", "label", label, "pct", "0",
			"done", "-", "total", "-", "speed", "0")
		d.dlg.Synchronize(func() { d.setStatus(startMsg) })
		start := time.Now()
		p, err := task.run(func(p filectl.Progress) {
			msg := i18n.T("files.transferring",
				"label", label,
				"pct", fmt.Sprintf("%.0f", p.Percent),
				"done", humanBytes(p.Done),
				"total", humanBytes(p.Total),
				"speed", fmt.Sprintf("%.1f", p.SpeedMBps))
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
}

// finishQueue 队列结束后恢复帧率、刷新目录，并保留失败项供重试。
func (d *fileDialog) finishQueue() {
	d.ui(func() {
		d.setBusy(false)
		d.throttleVideo(false)
		d.queueMu.Lock()
		failed := len(d.failed)
		d.qTotal, d.qDone = 0, 0
		d.queueMu.Unlock()
		if failed > 0 {
			if d.retryBtn != nil {
				d.retryBtn.SetVisible(true)
			}
			d.setStatus(i18n.T("files.queueFailed", "n", strconv.Itoa(failed)))
			return
		}
		if d.retryBtn != nil {
			d.retryBtn.SetVisible(false)
		}
		d.setProgress(0)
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
	dlg, err := walk.NewDialog(owner)
	if err != nil {
		return "", false
	}
	dlg.SetTitle(title)
	dlg.SetSize(walk.Size{Width: 380, Height: 180})
	dlg.SetLayout(walk.NewVBoxLayout())

	label, _ := walk.NewLabel(dlg)
	if label != nil {
		_ = label.SetText(prompt)
	}
	edit, _ := walk.NewLineEdit(dlg)
	if edit != nil {
		edit.SetText(value)
		_ = edit.SetFocus()
	}

	btnRow, _ := walk.NewComposite(dlg)
	btnRow.SetLayout(walk.NewHBoxLayout())
	_, _ = walk.NewHSpacer(btnRow)
	okBtn, _ := walk.NewPushButton(btnRow)
	okBtn.SetText(i18n.T("common.ok"))
	cancelBtn, _ := walk.NewPushButton(btnRow)
	cancelBtn.SetText(i18n.T("common.cancel"))
	dlg.SetDefaultButton(okBtn)
	dlg.SetCancelButton(cancelBtn)

	out := ""
	confirmed := false
	cancelBtn.Clicked().Attach(func() { dlg.Cancel() })
	okBtn.Clicked().Attach(func() {
		out = strings.TrimSpace(edit.Text())
		if out == "" {
			return
		}
		confirmed = true
		dlg.Accept()
	})
	themeAll(dlg, activePalette)
	dlg.Run()
	return out, confirmed
}
