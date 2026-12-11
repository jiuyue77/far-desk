//go:build windows

// Package ui FarDesk 主控端 Walk 图形界面（M4）。
//
// 结构：主窗口 = 菜单 + 工具栏 + 左侧设备树 + 右侧远程画面 + 状态栏。
// 连接流程：选择设备 → 校验/输入管理员凭据 → 生成会话密码 → 推送并启动 agent
// → 等待反向回连 → 建立会话；断开后按设置清理远端 agent。
package ui

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"fardesk/internal/agent"
	"fardesk/internal/agentcfg"
	"fardesk/internal/audit"
	"fardesk/internal/clipboard"
	"fardesk/internal/deploy"
	"fardesk/internal/devmgr"
	"fardesk/internal/filectl"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/session"
	"fardesk/internal/store"
	"fardesk/internal/transport"
	"fardesk/internal/winui"
	"fardesk/internal/xfer"
)

// Version 主控端版本
const Version = "1.1.0"

// tbButton 按钮条中的按钮与其对应菜单动作。
type tbButton struct {
	btn *flatButton
	act *walk.Action
	key string
}

// textBinding 界面文字与其 i18n key 的绑定，切换语言时统一刷新。
type textBinding struct {
	key string
	set func(string)
}

// App 应用状态
type App struct {
	mw          *walk.MainWindow
	topbar      *walk.Composite
	cmdbar      *walk.Composite
	bar         *walk.Composite
	icon        *walk.Icon
	brand       *brandWidget
	pill        *statusPill
	search      *walk.LineEdit
	searchFrame *walk.Composite
	emptyView   *emptyStateView
	card        *walk.Composite
	cardGrid    *walk.GridLayout
	filter      string

	settings    store.Settings
	devices     *devmgr.Manager
	tree        *deviceTree
	treeView    *walk.TreeView
	status      *statusText
	info        *walk.Label
	quality     *walk.Label
	settingsBtn *flatButton
	localBtn    *flatButton

	actAddDevice   *walk.Action
	actAddPair     *walk.Action
	actAddGroup    *walk.Action
	actImport      *walk.Action
	actExport      *walk.Action
	actConnect     *walk.Action
	actDisconnect  *walk.Action
	actEditDevice  *walk.Action
	actDelete      *walk.Action
	actRenameGroup *walk.Action
	actDeleteGroup *walk.Action
	actDetails     *walk.Action
	actSettings    *walk.Action
	actLocal       *walk.Action
	actProbe       *walk.Action
	actFixRDP      *walk.Action

	tbButtons  []tbButton
	texts      []textBinding
	menus      []commandMenu
	actionRuns map[*walk.Action]func()

	sessions                     []*sessionView
	sessMu                       sync.Mutex
	activeS                      *sessionView
	tabDragSource                *sessionView
	tabDragStartX, tabDragStartY int32
	tabDragMoved                 bool
	dataHub                      *session.DataHub
	clip                         *clipboard.Watcher
	listener                     *transport.TCPListener
	quicLn                       *transport.QUICListener
	udpLn                        *transport.UDPListener
	dataLn                       *transport.TCPListener
	share                        *deploy.Share

	// 远程会话独立窗口：仅在有会话时显示，主窗口只保留设备列表
	sessWin              *walk.MainWindow
	tabStrip             *walk.Composite
	stage                *walk.Composite
	sessBar              *walk.Composite
	sessFoot             *walk.Composite
	sessGrip             *barGrip
	sessInfo             *walk.Label
	sessQuality          *walk.Label
	btnQualityDown       *flatButton
	btnQualityUp         *flatButton
	btnCombo             *flatButton
	btnAudio             *flatButton
	btnPrivacy           *flatButton
	displaySel           *flatSelect
	btnFullscreen        *flatButton
	btnSessionSettings   *flatButton
	btnSessionFiles      *flatButton
	btnToolbox           *flatButton
	btnRecord            *flatButton
	btnCancelXfer        *flatButton
	btnSessionDisconnect *flatButton
	// RDP 外部会话专用按钮：打开 .rdp 与重开窗口（自研会话时隐藏）
	btnRDPOpen     *flatButton
	btnRDPReopen   *flatButton
	btnBarHide     *flatButton
	btnToolbarShow *flatButton
	qualityIdx     int
	barX, barY     int  // 悬浮工具条在视频容器内的像素坐标
	barPlaced      bool // 用户是否手动拖动过工具条
	barHidden      bool // 本次会话是否隐藏了工具条

	// 全屏：切换前保存窗口样式与位置，退出时原样还原
	fullscreen     bool
	fsStyle        uintptr
	fsExStyle      uintptr
	fsPlace        win.WINDOWPLACEMENT
	fsMaximized    bool
	fsBarWasHidden bool
	fsBarTimer     *time.Timer
	fsSettleTimer  *time.Timer

	stopProbe chan struct{}
	closing   atomic.Bool
	// bootstrap 引导版启动：自动打开本机无人值守，供目标机设置配对密码
	bootstrap bool
	// auth 按来源 IP 限制会话密码暴力破解
	auth authLimiter

	// 剪贴板同步任务队列：只保留最新一项，避免长传输期间积压过期内容。
	clipSignal  chan struct{}
	clipMu      sync.Mutex
	clipPending func()
	// 通知历史与 Toast：传输、剪贴板、会话事件统一入口。
	notifyMu      sync.Mutex
	notifications []notification
	toasts        []*toastWindow
	// toolbox 当前打开的远程工具箱；模态对话框，同时最多一个。
	toolbox *toolboxDialog
	// xferBusy 是否有拖拽上传/剪贴板同步在传输中（控制“取消传输”按钮）。
	xferBusy atomic.Bool
}

// Run 启动主控端 GUI，阻塞直到主窗口关闭。
func Run() error {
	settings := store.LoadSettings()
	if settings.PairKey == "" {
		// 固定配对密码：手动安装的常驻 agent 每次都用它回连，避免每次生成新密码。
		settings.PairKey = randomPassword()
		if err := store.SaveSettings(settings); err != nil {
			log.Printf("保存配对密码失败: %v", err)
		}
	}
	i18n.SetLang(settings.Language)
	activePalette = resolvePalette(settings.Theme)
	// 进程级深色模式必须在创建菜单和窗口前设置，否则标题栏/菜单不跟随。
	winui.SetAppDarkMode(activePalette.Dark && !activePalette.HighContrast)
	// 清理上次运行遗留的剪贴板暂存文件。
	xfer.CleanupStaging(24 * time.Hour)

	app := &App{settings: settings}
	// 引导版：下载地址 /d 未带会话参数时下发，启动后直接打开「本机无人值守」，
	// 让目标机用户设置配对密码，主控端再用配对码添加该设备。
	if cfg, ok := agentcfg.FromSelf(); ok && cfg.Bootstrap && cfg.Server == "" {
		app.bootstrap = true
	}
	m, err := devmgr.Load()
	if err != nil {
		return err
	}
	app.devices = m

	if err := app.initSession(); err != nil {
		return err
	}
	if err := app.initNetwork(); err != nil {
		return err
	}
	// 内网下载服务：自动推送失败时，供目标机浏览器下载带参数的 agent.exe。
	app.share = deploy.NewShare()
	if err := app.buildWindow(); err != nil {
		return err
	}

	app.startAccept()
	app.startProbe()
	app.startClipboard()
	app.startHealth()
	app.refreshTree()
	app.updateActions()

	app.mw.Show()
	app.buildChrome()
	// 首个可聚焦控件默认是命令栏「文件」按钮，会把焦点框画成一个常驻描边；
	// 启动后把焦点交给搜索框，既不画描边也方便直接输入过滤。
	if app.search != nil {
		app.search.SetFocus()
	}
	app.applyTheme(settings.Theme)
	app.updateActions()
	app.startShare()
	if app.bootstrap {
		app.setStatus(i18n.T("share.bootstrap"))
		time.AfterFunc(400*time.Millisecond, func() {
			if app.closing.Load() {
				return
			}
			app.mw.Synchronize(app.openLocal)
		})
	}

	app.mw.Run()
	app.shutdown()
	return nil
}

func (a *App) initSession() error {
	clipW := &clipboard.Watcher{}
	clipW.Mark()
	a.clip = clipW
	a.clipSignal = make(chan struct{}, 1)
	a.dataHub = session.NewDataHub()

	a.qualityIdx = qualityModeIndex(a.settings.QualityMode)
	return nil
}

func (a *App) initNetwork() error {
	l, err := transport.ListenTCP(fmt.Sprintf(":%d", a.settings.ListenPort))
	if err != nil {
		return fmt.Errorf("监听端口 %d 失败: %w", a.settings.ListenPort, err)
	}
	a.listener = l

	// QUIC 与 TCP 使用同一端口号（UDP/TCP 互不影响）。始终尝试监听，
	// 这样无论受控端选择 TCP、QUIC 还是自动模式都能接入；UDP 不可用时仅失去 QUIC。
	if ql, qerr := transport.ListenQUIC(fmt.Sprintf(":%d", a.settings.ListenPort)); qerr != nil {
		log.Printf("QUIC 监听失败（UDP %d 不可用，仅 TCP 可用）: %v", a.settings.ListenPort, qerr)
	} else {
		a.quicLn = ql
	}

	// 可靠 UDP 与 QUIC 同属 UDP，使用主控端口 + UDPPortOffset 错开监听。
	udpPort := a.settings.ListenPort + transport.UDPPortOffset
	if ul, uerr := transport.ListenUDP(fmt.Sprintf(":%d", udpPort), a.settings.PairKey); uerr != nil {
		log.Printf("可靠 UDP 监听失败（UDP %d 不可用，UDP 传输不可用）: %v", udpPort, uerr)
	} else {
		a.udpLn = ul
	}

	dl, err := transport.ListenTCP(fmt.Sprintf(":%d", a.settings.DataPort))
	if err != nil {
		l.Close()
		return fmt.Errorf("文件传输端口 %d 失败: %w", a.settings.DataPort, err)
	}
	a.dataLn = dl
	port := a.settings.DataPort
	if ta, ok := dl.Addr().(*net.TCPAddr); ok {
		port = ta.Port
	}
	a.dataHub.SetListener(dl, port)
	go a.dataHub.AcceptData()
	return nil
}

func (a *App) buildWindow() error {
	mw, err := walk.NewMainWindow()
	if err != nil {
		return err
	}
	a.mw = mw
	// 窗口与任务栏图标取自 exe 内嵌资源；失败时保持系统默认图标。
	a.icon = appIcon()
	if a.icon != nil {
		_ = mw.SetIcon(a.icon)
	}
	mw.SetTitle(i18n.T("app.title"))
	mw.SetSize(initialSize(mw.DPI()))
	mainLayout := walk.NewVBoxLayout()
	mw.SetLayout(mainLayout)

	// 底部信息栏用自绘 Composite 实现，便于跟随主题配色（原生状态栏在深色下仍是亮色）。
	a.mw.StatusBar().SetVisible(false)
	a.buildMenu()
	if !win.SetMenu(a.mw.Handle(), 0) {
		return fmt.Errorf("隐藏系统菜单栏失败")
	}
	win.DrawMenuBar(a.mw.Handle())
	// 移除菜单后必须触发非客户区重算，否则窗口顶部仍保留原生菜单栏高度。
	win.SetWindowPos(a.mw.Handle(), 0, 0, 0, 0, 0,
		win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
	if err := a.buildCommandBar(mw); err != nil {
		return err
	}
	// BoxLayout 的默认伸展因子为 1：命令栏必须显式保持 1，内容区给大值独占剩余高度，
	// 否则两者平分后命令栏被最大高度截断，顶部出现空白。
	_ = mainLayout.SetStretchFactor(a.cmdbar, 1)

	content, err := walk.NewComposite(mw)
	if err != nil {
		return err
	}
	if err := mainLayout.SetStretchFactor(content, 1000); err != nil {
		return err
	}
	// 三行网格：顶部工作台 / 设备卡片 / 信息栏，只有卡片吃掉富余高度。
	grid := walk.NewGridLayout()
	grid.SetMargins(walk.Margins{})
	grid.SetSpacing(0)
	content.SetLayout(grid)

	// 顶部工作台：品牌、在线胶囊、搜索、添加与设置。
	top, err := walk.NewComposite(content)
	if err != nil {
		return err
	}
	top.SetName("topbar")
	topHBox := walk.NewHBoxLayout()
	topHBox.SetMargins(walk.Margins{HNear: 12, VNear: 10, HFar: 10, VFar: 10})
	topHBox.SetSpacing(8)
	top.SetLayout(topHBox)
	if err := top.SetMinMaxSize(walk.Size{Height: 52}, walk.Size{Height: 52}); err != nil {
		return err
	}
	a.topbar = top

	if a.brand, err = newBrandWidget(top); err != nil {
		return err
	}
	_ = a.brand.SetMinMaxSize(walk.Size{Width: 120, Height: 32}, walk.Size{Width: 120, Height: 32})

	if a.pill, err = newStatusPill(top); err != nil {
		return err
	}
	_ = a.pill.SetMinMaxSize(walk.Size{Width: 104, Height: 32}, walk.Size{Width: 104, Height: 32})
	_ = a.pill.SetToolTipText(i18n.T("app.listening", "port", fmt.Sprint(a.settings.ListenPort), "dataPort", fmt.Sprint(a.settings.DataPort)))

	if _, err = walk.NewHSpacer(top); err != nil {
		return err
	}

	// 搜索框：外层 1px 描边，左侧放大镜，内嵌 LineEdit。
	searchFrame, err := walk.NewComposite(top)
	if err != nil {
		return err
	}
	searchFrame.SetName("field")
	searchBox := walk.NewHBoxLayout()
	searchBox.SetMargins(walk.Margins{HNear: 1, VNear: 1, HFar: 1, VFar: 1})
	searchBox.SetSpacing(0)
	searchFrame.SetLayout(searchBox)
	if err := searchFrame.SetMinMaxSize(walk.Size{Width: 156, Height: 32}, walk.Size{Width: 224, Height: 32}); err != nil {
		return err
	}
	a.searchFrame = searchFrame
	if _, err = newSearchIconWidget(searchFrame); err != nil {
		return err
	}
	edit, err := walk.NewLineEdit(searchFrame)
	if err != nil {
		return err
	}
	removeEditEdges(edit.Handle())
	_ = edit.SetMinMaxSize(walk.Size{Width: 122, Height: 22}, walk.Size{Width: 186, Height: 22})
	setCueBanner(edit, i18n.T("home.search"))
	edit.TextChanged().Attach(func() { a.setFilter(edit.Text()) })
	edit.KeyDown().Attach(func(key walk.Key) {
		if key == walk.KeyEscape {
			_ = edit.SetText("")
		}
	})
	a.search = edit

	// 操作区在窗口显示后由 buildChrome 填充。
	actions, err := walk.NewComposite(top)
	if err != nil {
		return err
	}
	actionBox := walk.NewHBoxLayout()
	actionBox.SetMargins(walk.Margins{})
	actionBox.SetSpacing(6)
	actions.SetLayout(actionBox)
	if err := actions.SetMinMaxSize(walk.Size{Height: 32}, walk.Size{Height: 32}); err != nil {
		return err
	}
	a.bar = actions

	// 设备卡片：Bg 上 1px 描边的白色面板。
	body, err := walk.NewComposite(content)
	if err != nil {
		return err
	}
	bodyBox := walk.NewGridLayout()
	bodyBox.SetMargins(walk.Margins{HNear: 12, VNear: 10, HFar: 12, VFar: 4})
	bodyBox.SetSpacing(0)
	body.SetLayout(bodyBox)
	outline, err := walk.NewComposite(body)
	if err != nil {
		return err
	}
	outline.SetName("outline")
	outlineBox := walk.NewGridLayout()
	outlineBox.SetMargins(walk.Margins{HNear: 1, VNear: 1, HFar: 1, VFar: 1})
	outlineBox.SetSpacing(0)
	outline.SetLayout(outlineBox)
	card, err := walk.NewComposite(outline)
	if err != nil {
		return err
	}
	card.SetName("card")
	cardGrid := walk.NewGridLayout()
	// 设备树与空状态都留出内边距，行选中底色不再贴到卡片描边上。
	cardGrid.SetMargins(walk.Margins{HNear: 6, VNear: 6, HFar: 6, VFar: 6})
	cardGrid.SetSpacing(0)
	card.SetLayout(cardGrid)
	a.card = card
	a.cardGrid = cardGrid

	tv, err := walk.NewTreeView(card)
	if err != nil {
		return err
	}
	a.treeView = tv
	a.tree = newDeviceTree()
	if err := tv.SetModel(a.tree); err != nil {
		return err
	}
	tv.CurrentItemChanged().Attach(func() { a.updateActions() })
	tv.ItemActivated().Attach(func() { a.connectSelected() })

	if a.emptyView, err = newEmptyStateView(card); err != nil {
		return err
	}
	a.emptyView.SetVisible(false)

	// 网格统一拉伸单元格内容，避免 BoxLayout 的交叉轴对齐导致卡片不占满。
	if err := bodyBox.SetRange(outline, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := outlineBox.SetRange(card, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := cardGrid.SetRange(tv, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := cardGrid.SetRange(a.emptyView, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}

	// 底部信息栏：整行一个 Composite，内部三段文字（左状态 / 中指标 / 右质量）。
	footer, err := walk.NewComposite(content)
	if err != nil {
		return err
	}
	footHBox := walk.NewHBoxLayout()
	// 上下留白撑出与现代界面相符的状态栏高度（Label 自身高度不可控）。
	footHBox.SetMargins(walk.Margins{HNear: 16, VNear: 5, HFar: 16, VFar: 5})
	footHBox.SetSpacing(12)
	footer.SetLayout(footHBox)
	if err := footer.SetMinMaxSize(walk.Size{Height: 30}, walk.Size{Height: 30}); err != nil {
		return err
	}
	// 状态文字用自绘控件：Walk 的左对齐 static 不会增长，长状态会被截断成省略号。
	if a.status, err = newStatusText(footer); err != nil {
		return err
	}
	if a.info, err = walk.NewLabel(footer); err != nil {
		return err
	}
	a.info.SetName("link")
	if a.quality, err = walk.NewLabel(footer); err != nil {
		return err
	}
	// 中间段只展示关键指标，点击后弹出完整连接详情。
	_ = a.info.SetToolTipText(i18n.T("status.infoTooltip"))
	makeLabelClickable(a.info, func() {
		if s := a.activeSession(); s != nil && !s.detailsSnapshot().Started.IsZero() {
			a.openDetails()
		}
	})
	if err := a.quality.SetTextAlignment(walk.AlignFar); err != nil {
		return err
	}
	a.setStatus(i18n.T("app.listening", "port", fmt.Sprint(a.settings.ListenPort), "dataPort", fmt.Sprint(a.settings.DataPort)))

	if err := grid.SetRange(top, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := grid.SetRange(body, walk.Rectangle{X: 0, Y: 1, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := grid.SetRange(footer, walk.Rectangle{X: 0, Y: 2, Width: 1, Height: 1}); err != nil {
		return err
	}
	for row, factor := range []int{1, 1000, 1} {
		if err := grid.SetRowStretchFactor(row, factor); err != nil {
			return err
		}
	}

	a.buildTreeMenu()

	// 允许窗口缩到比顶部工作台自然宽度更窄：窄宽度下由 adaptTopbar 隐藏次要元素。
	mw.SizeChanged().Attach(func() { a.adaptTopbar() })
	_ = mw.SetMinMaxSize(walk.Size{Width: 680, Height: 500}, walk.Size{})

	mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		a.closing.Store(true)
		a.disconnectAll()
	})
	if err := a.buildSessionWindow(); err != nil {
		return err
	}
	content.RequestLayout()
	return nil
}

// buildSessionWindow 创建远程会话窗口，启动时隐藏，有会话后显示。
// 顶部标签条切换多个并行会话，画面区堆叠各会话的控件，工具条作用于当前会话。
func (a *App) buildSessionWindow() error {
	sw, err := walk.NewMainWindow()
	if err != nil {
		return err
	}
	a.sessWin = sw
	if a.icon != nil {
		_ = sw.SetIcon(a.icon)
	}
	sw.SetTitle(i18n.T("session.window"))
	sw.SetSize(walk.Size{Width: 1280, Height: 800})
	// 归属主窗口：从属窗口始终位于主窗口之上，连接后不会被主窗口遮住。
	win.SetWindowLongPtr(sw.Handle(), win.GWLP_HWNDPARENT, uintptr(a.mw.Handle()))
	// 三行网格：标签条 / 画面区 / 会话信息栏，画面区吃掉全部富余空间。
	grid := walk.NewGridLayout()
	grid.SetMargins(walk.Margins{})
	grid.SetSpacing(0)
	sw.SetLayout(grid)
	sw.StatusBar().SetVisible(false)

	// 标签条：每个会话一个标签与关闭按钮，位置由 layoutTabs 手动计算。
	tabs, err := walk.NewComposite(sw)
	if err != nil {
		return err
	}
	// 没有布局的 Composite 会被 Walk 当成 nil 布局项交给排版线程，必须给空网格布局。
	if err := tabs.SetLayout(walk.NewGridLayout()); err != nil {
		return err
	}
	tabs.SetBackground(themeBrush(activePalette.Bg))
	_ = tabs.SetMinMaxSize(walk.Size{Height: 36}, walk.Size{Height: 36})
	a.tabStrip = tabs

	// 画面区：各会话的画面容器铺满，悬浮工具条作为其子控件手动定位（拖动/隐藏）。
	stage, err := walk.NewComposite(sw)
	if err != nil {
		return err
	}
	if err := stage.SetLayout(walk.NewGridLayout()); err != nil {
		return err
	}
	a.stage = stage

	// 悬浮工具条：拖动手柄 / 画质 / 声音 / 设置 / 文件 / 断开 / 隐藏。
	sessBar, err := walk.NewComposite(stage)
	if err != nil {
		return err
	}
	sessHBox := walk.NewHBoxLayout()
	sessHBox.SetMargins(walk.Margins{HNear: 4, VNear: 2, HFar: 4, VFar: 2})
	sessHBox.SetSpacing(6)
	sessHBox.SetAlignment(walk.AlignHNearVNear)
	sessBar.SetLayout(sessHBox)
	a.sessBar = sessBar
	// 尺寸与位置由 layoutSessionVideo 按 DPI 和按钮内容计算。
	_ = sessBar.SetBoundsPixels(walk.Rectangle{X: 8, Y: 8, Width: 528, Height: 40})
	// 命名后主题切换会延续悬浮条的固定深色，不会被画面区底色覆盖。
	sessBar.SetName("bar")
	sessBar.SetBackground(themeBrush(activePalette.BarBg))

	grip, gerr := newBarGrip(sessBar)
	if gerr == nil {
		grip.SetToolTipText(i18n.T("session.toolbar.drag"))
		a.sessGrip = grip
		a.attachBarDrag(grip)
	}
	a.attachBarDrag(sessBar)
	// 拖动手柄与操作区分隔。
	if _, err = newBarDivider(sessBar); err != nil {
		return err
	}

	// 显示器选择：仅多显示器目标机且 agent 版本支持时显示。
	if a.displaySel, err = newOverlaySelect(sessBar, 190, a.selectDisplay); err != nil {
		return err
	}
	a.displaySel.SetActive(false)
	a.displaySel.SetVisible(false)
	_ = a.displaySel.SetToolTipText(i18n.T("session.display.tip"))

	if a.btnCombo, err = newOverlayButtonSized(sessBar, i18n.T("session.combo"),
		68, 32, a.showComboMenu); err != nil {
		return err
	}
	_ = a.btnCombo.SetToolTipText(i18n.T("session.combo.tip"))

	if a.btnFullscreen, err = newOverlayButtonSized(sessBar, i18n.T("session.fullscreen"),
		96, 32, a.toggleSessionFullscreen); err != nil {
		return err
	}
	_ = a.btnFullscreen.SetToolTipText(i18n.T("session.fullscreen.tip"))

	audioLabel := i18n.T("session.audio.off")
	if a.settings.AudioEnabled {
		audioLabel = i18n.T("session.audio.on")
	}
	if a.btnQualityDown, err = newOverlayButtonSized(sessBar, i18n.T("session.quality.down"),
		80, 32, func() { a.adjustQuality(-10) }); err != nil {
		return err
	}
	_ = a.btnQualityDown.SetToolTipText(i18n.T("session.quality.down.tip"))
	if a.btnQualityUp, err = newOverlayButtonSized(sessBar, i18n.T("session.quality.up"),
		80, 32, func() { a.adjustQuality(10) }); err != nil {
		return err
	}
	_ = a.btnQualityUp.SetToolTipText(i18n.T("session.quality.up.tip"))
	if a.btnAudio, err = newOverlayButtonSized(sessBar, audioLabel, 92, 32, a.toggleAudio); err != nil {
		return err
	}
	if a.btnPrivacy, err = newOverlayButtonSized(sessBar, i18n.T("session.privacy.off"),
		92, 32, a.togglePrivacy); err != nil {
		return err
	}
	_ = a.btnPrivacy.SetToolTipText(i18n.T("session.privacy.tip"))
	// 传输/显示控制与会话操作分隔。
	if _, err = newBarDivider(sessBar); err != nil {
		return err
	}
	if a.btnSessionSettings, err = newOverlayButtonSized(sessBar, i18n.T("session.settings"),
		68, 32, a.openSessionSettings); err != nil {
		return err
	}
	if a.btnSessionFiles, err = newOverlayButtonSized(sessBar, i18n.T("session.files"),
		68, 32, a.openFiles); err != nil {
		return err
	}
	if a.btnToolbox, err = newOverlayButtonSized(sessBar, i18n.T("session.toolbox"),
		68, 32, a.openToolbox); err != nil {
		return err
	}
	_ = a.btnToolbox.SetToolTipText(i18n.T("session.toolbox.tip"))
	if a.btnRecord, err = newOverlayButtonSized(sessBar, i18n.T("session.record"),
		76, 32, a.toggleSessionRecording); err != nil {
		return err
	}
	_ = a.btnRecord.SetToolTipText(i18n.T("session.record.tip"))
	if a.btnCancelXfer, err = newOverlayButtonSized(sessBar, i18n.T("session.cancelXfer"),
		92, 32, a.cancelTransfer); err != nil {
		return err
	}
	// 只在拖拽上传/剪贴板同步进行中显示，避免工具条常驻一个无效按钮。
	a.btnCancelXfer.SetVisible(false)
	if a.btnSessionDisconnect, err = newOverlayButtonSized(sessBar, i18n.T("session.disconnect"),
		68, 32, a.disconnect); err != nil {
		return err
	}
	if a.btnRDPOpen, err = newOverlayButtonSized(sessBar, i18n.T("session.rdp.openFile"),
		92, 32, a.openRDPFile); err != nil {
		return err
	}
	a.btnRDPOpen.SetVisible(false)
	if a.btnRDPReopen, err = newOverlayButtonSized(sessBar, i18n.T("session.rdp.reopen"),
		68, 32, a.reopenRDP); err != nil {
		return err
	}
	a.btnRDPReopen.SetVisible(false)
	if a.btnBarHide, err = newOverlayButtonSized(sessBar, "▾", 30, 32, func() {
		a.setSessionBarVisible(false)
	}); err != nil {
		return err
	}
	_ = a.btnBarHide.SetToolTipText(i18n.T("session.toolbar.hide"))

	// 会话信息栏：协议/分辨率/帧率/码率/RTT/丢帧/编码与实际画质，每秒刷新。
	foot, err := walk.NewComposite(sw)
	if err != nil {
		return err
	}
	a.sessFoot = foot
	footHBox := walk.NewHBoxLayout()
	footHBox.SetMargins(walk.Margins{HNear: 12, VNear: 5, HFar: 12, VFar: 5})
	footHBox.SetSpacing(12)
	foot.SetLayout(footHBox)
	if a.sessInfo, err = walk.NewLabel(foot); err != nil {
		return err
	}
	a.sessInfo.SetName("link")
	if a.sessQuality, err = walk.NewLabel(foot); err != nil {
		return err
	}
	if err := a.sessQuality.SetTextAlignment(walk.AlignFar); err != nil {
		return err
	}
	makeLabelClickable(a.sessInfo, func() {
		if s := a.activeSession(); s != nil && !s.detailsSnapshot().Started.IsZero() {
			a.openDetails()
		}
	})
	if err := footHBox.SetStretchFactor(a.sessInfo, 1); err != nil {
		return err
	}
	if a.btnToolbarShow, err = newFlatButtonSized(foot, i18n.T("session.toolbar.show"),
		false, 76, 28, a.toggleSessionBar); err != nil {
		return err
	}
	_ = a.btnToolbarShow.SetToolTipText(i18n.T("session.toolbar.show"))

	if err := grid.SetRange(tabs, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := grid.SetRange(stage, walk.Rectangle{X: 0, Y: 1, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := grid.SetRange(foot, walk.Rectangle{X: 0, Y: 2, Width: 1, Height: 1}); err != nil {
		return err
	}
	for row, factor := range []int{1, 1000, 1} {
		if err := grid.SetRowStretchFactor(row, factor); err != nil {
			return err
		}
	}

	stage.SizeChanged().Attach(func() {
		a.layoutSessionVideo()
	})
	tabs.SizeChanged().Attach(func() {
		a.layoutTabs()
	})

	// 关闭会话窗口即断开全部会话；阻止销毁窗口，下次连接复用。
	sw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if a.closing.Load() {
			return
		}
		*canceled = true
		a.disconnectAll()
	})
	// 会话窗口不经过设置页，创建后立即套用当前主题：
	// 否则深色模式下信息栏等原生控件仍是系统浅色。
	themeAll(sw, activePalette)
	return nil
}

// activeSession 返回当前标签页的会话。
func (a *App) activeSession() *sessionView {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	return a.activeS
}

// sessionOfDevice 返回该设备上尚未结束的会话。
func (a *App) sessionOfDevice(id string) *sessionView {
	if id == "" {
		return nil
	}
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	for _, s := range a.sessions {
		if s.dev.ID == id {
			return s
		}
	}
	return nil
}

// addSession 新建会话并挂到会话窗口，随后切换到该会话。
func (a *App) addSession(dev devmgr.Device) *sessionView {
	s := newSessionView(a, dev)
	if a.stage != nil {
		if err := s.createUI(a.stage); err != nil {
			log.Printf("创建会话画面失败: %v", err)
		}
		if s.video != nil {
			s.video.SetVisible(false)
		}
		if btn, err := newFlatButtonSized(a.tabStrip, s.tabLabel(), false, 150, 28, func() {
			a.activateSession(s)
		}); err == nil {
			s.tabBtn = btn
			_ = btn.SetToolTipText(s.dev.IP)
			btn.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
				switch button {
				case walk.RightButton:
					a.showTabMenu(s)
				case walk.MiddleButton:
					a.closeSession(s)
				case walk.LeftButton:
					var pt win.POINT
					if win.GetCursorPos(&pt) {
						a.tabDragSource = s
						a.tabDragStartX, a.tabDragStartY = pt.X, pt.Y
						a.tabDragMoved = false
					}
				}
			})
			btn.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
				if !s.tabHovered {
					s.tabHovered = true
					a.layoutTabs()
					a.trackTabHover(s)
				}
				if button == walk.LeftButton && a.tabDragSource != nil {
					a.moveDraggedTab(a.tabDragSource)
				}
			})
			btn.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
				if button == walk.LeftButton {
					a.tabDragSource = nil
				}
			})
			_ = btn.Accessibility().SetName(s.tabLabel())
		}
		if btn, err := newFlatButtonSized(a.tabStrip, "×", false, 24, 28, func() {
			a.closeSession(s)
		}); err == nil {
			s.tabClose = btn
			_ = btn.SetToolTipText(i18n.T("session.tab.close"))
			_ = btn.Accessibility().SetName(i18n.T("session.tab.close"))
		}
	}
	a.sessMu.Lock()
	a.sessions = append(a.sessions, s)
	a.sessMu.Unlock()
	a.layoutTabs()
	a.activateSession(s)
	return s
}

// removeSession 移除会话并释放其控件；没有会话时隐藏会话窗口。
func (a *App) removeSession(s *sessionView) {
	if a.tabDragSource == s {
		a.tabDragSource = nil
	}
	a.sessMu.Lock()
	idx := -1
	for i, item := range a.sessions {
		if item == s {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.sessMu.Unlock()
		return
	}
	a.sessions = append(a.sessions[:idx], a.sessions[idx+1:]...)
	wasActive := a.activeS == s
	// 会话结束时先停掉录制，已录内容照常落盘。
	s.stopRecording()
	if wasActive {
		a.activeS = nil
		if len(a.sessions) > 0 {
			next := idx
			if next >= len(a.sessions) {
				next = len(a.sessions) - 1
			}
			a.activeS = a.sessions[next]
		}
	}
	active := a.activeS
	a.sessMu.Unlock()

	if s.files != nil {
		s.files.Close()
	}
	if s.audio != nil {
		s.audio.Close()
	}
	if s.tabBtn != nil {
		s.tabBtn.Dispose()
		s.tabBtn = nil
	}
	if s.tabClose != nil {
		s.tabClose.Dispose()
		s.tabClose = nil
	}
	if s.video != nil {
		s.video.Dispose()
		s.video = nil
	}
	s.remote = nil

	if active != nil {
		if wasActive {
			a.activateSession(active)
		} else {
			a.refreshSessionBar()
			a.refreshTree()
			a.updateActions()
		}
		a.layoutTabs()
		return
	}
	a.hideSessionWindow()
	a.setSessionInfo("")
	a.setSessionQuality("")
	a.refreshTree()
	a.updateActions()
}

// activateSession 切换当前标签页：只显示该会话画面，并同步信息栏与声音归属。
func (a *App) activateSession(s *sessionView) {
	if s == nil {
		return
	}
	a.sessMu.Lock()
	prev := a.activeS
	a.activeS = s
	list := append([]*sessionView(nil), a.sessions...)
	a.sessMu.Unlock()

	for _, item := range list {
		if item.video != nil {
			item.video.SetVisible(item == s)
		}
		if item.tabBtn != nil {
			item.tabBtn.SetPrimary(item == s)
		}
	}
	if prev != nil && prev != s {
		prev.updateAudio(false, prev.audioOn.Load())
	}
	s.updateAudio(true, s.audioOn.Load() && s.hasPerm(proto.PermAudio))
	if a.sessBar != nil {
		_ = a.sessBar.BringToTop()
		a.setSessionBarVisible(!a.barHidden)
	}
	a.layoutSessionVideo()
	a.layoutTabs()
	if a.sessWin != nil {
		a.sessWin.SetTitle(a.sessionTitle())
	}
	a.updateSessionInfo()
	a.refreshSessionBar()
	a.refreshDisplaySelect(s)
	a.refreshTree()
	a.updateActions()
	if s.remote != nil {
		_ = s.remote.SetFocus()
	}
}

// updateSessionInfo 刷新会话信息栏与主窗口底部摘要。
func (a *App) updateSessionInfo() {
	s := a.activeSession()
	if s == nil {
		a.setSessionInfo("")
		a.setSessionQuality("")
		return
	}
	// RDP 外部会话没有 FarDesk 的码率/帧率指标，只显示目标与端口。
	if s.rdp != nil {
		a.setSessionInfo(i18n.T("session.hud.rdp", "ip", s.dev.IP))
		a.setSessionQuality("")
		return
	}
	d := s.detailsSnapshot()
	if d.Started.IsZero() {
		a.setSessionInfo("")
		a.setSessionQuality("")
		return
	}
	a.setSessionInfo(sessionSummary(d))
	a.setSessionQuality(qualityText(d))
}

// sessionSummary 会话信息栏文字。
func sessionSummary(d session.Details) string {
	text := fmt.Sprintf("%s · %dx%d · %.1f fps · %.0f KB/s · RTT %.1f ms · %s",
		strings.ToUpper(d.Protocol), d.Width, d.Height, d.FPS, d.KBps, d.RTTMS,
		i18n.T("session.hud.drops", "n", fmt.Sprintf("%.0f", d.Drops)))
	if d.EncodeMode != "" {
		text += " · " + i18n.T("session.hud.encode", "mode", d.EncodeMode, "q", fmt.Sprint(d.Quality))
	}
	return text
}

func (a *App) setSessionInfo(s string) {
	if a.sessInfo != nil {
		a.sessInfo.SetText(s)
	}
	if a.info != nil {
		a.info.SetText(s)
	}
}

func (a *App) setSessionQuality(s string) {
	if a.sessQuality != nil {
		_ = a.sessQuality.SetText(s)
	}
	if a.quality != nil {
		_ = a.quality.SetText(s)
	}
}

// sessionTitle 会话窗口标题：优先设备名，其次 IP。
func (a *App) sessionTitle() string {
	s := a.activeSession()
	if s == nil {
		return i18n.T("session.window")
	}
	if s.name() == "" {
		return i18n.T("session.window")
	}
	return i18n.T("session.windowTitle", "name", s.name())
}

// showSessionWindow 显示会话窗口并切换到指定会话。
func (a *App) showSessionWindow(s *sessionView) {
	if a.sessWin == nil {
		return
	}
	if s != nil {
		a.activateSession(s)
	}
	a.sessWin.SetTitle(a.sessionTitle())
	a.sessWin.SetVisible(true)
	if win.IsIconic(a.sessWin.Handle()) {
		win.ShowWindow(a.sessWin.Handle(), win.SW_RESTORE)
	}
	win.BringWindowToTop(a.sessWin.Handle())
	win.SetForegroundWindow(a.sessWin.Handle())
	// 全屏时工具条保持隐藏，鼠标移到画面顶部再唤出。
	if !a.fullscreen {
		a.barHidden = false
		if a.sessBar != nil {
			a.sessBar.SetVisible(true)
		}
	}
	a.layoutTabs()
	a.layoutSessionVideo()
	if s := a.activeSession(); s != nil && s.remote != nil {
		_ = s.remote.SetFocus()
	}
}

// layoutTabs 手动排列标签条：每个标签后跟一个关闭按钮，超出部分直接裁掉。
func (a *App) layoutTabs() {
	if a.tabStrip == nil {
		return
	}
	dpi := a.tabStrip.DPI()
	pad := walk.IntFrom96DPI(8, dpi)
	gap := walk.IntFrom96DPI(4, dpi)
	h := walk.IntFrom96DPI(28, dpi)
	y := walk.IntFrom96DPI(4, dpi)
	closeW := walk.IntFrom96DPI(24, dpi)
	a.sessMu.Lock()
	list := append([]*sessionView(nil), a.sessions...)
	active := a.activeS
	a.sessMu.Unlock()
	n := len(list)
	if n == 0 {
		return
	}

	// 标签宽度按可用宽度均分并限制上下限：会话多时不撑破标签条。
	tabW := walk.IntFrom96DPI(180, dpi)
	avail := int(a.tabStrip.ClientBoundsPixels().Width) - pad*2
	if reserved := gap*(n-1) + n*(closeW+gap/2); avail-reserved > 0 {
		tabW = (avail - reserved) / n
	}
	if minW := walk.IntFrom96DPI(96, dpi); tabW < minW {
		tabW = minW
	}
	if maxW := walk.IntFrom96DPI(180, dpi); tabW > maxW {
		tabW = maxW
	}

	x := pad
	for _, s := range list {
		// 关闭按钮仅在多会话时预留位置；非活动标签在悬停时才显示。
		showClose := n > 1 && s.tabClose != nil && (s == active || s.tabHovered)
		if s.tabBtn != nil {
			_ = s.tabBtn.SetBoundsPixels(walk.Rectangle{X: x, Y: y, Width: tabW, Height: h})
		}
		x += tabW
		if n > 1 && s.tabClose != nil {
			_ = s.tabClose.SetBoundsPixels(walk.Rectangle{X: x + gap/2, Y: y, Width: closeW, Height: h})
			s.tabClose.SetVisible(showClose)
			x += gap/2 + closeW
		}
		x += gap
	}
}

// trackTabHover 光标离开标签后收起其关闭按钮；活动标签的关闭按钮常驻。
func (a *App) trackTabHover(s *sessionView) {
	gen := s.tabHoverGen.Add(1)
	inside := func(w walk.Window) bool {
		if w == nil {
			return false
		}
		var pt win.POINT
		if !win.GetCursorPos(&pt) {
			return false
		}
		var r win.RECT
		return win.GetWindowRect(w.Handle(), &r) &&
			int(pt.X) >= int(r.Left) && int(pt.X) < int(r.Right) &&
			int(pt.Y) >= int(r.Top) && int(pt.Y) < int(r.Bottom)
	}
	var check func()
	check = func() {
		if s.tabHoverGen.Load() != gen || a.closing.Load() {
			return
		}
		if inside(s.tabBtn) || (s.tabClose != nil && s.tabClose.Visible() && inside(s.tabClose)) {
			time.AfterFunc(220*time.Millisecond, func() { a.ui(check) })
			return
		}
		s.tabHovered = false
		a.layoutTabs()
	}
	time.AfterFunc(220*time.Millisecond, func() { a.ui(check) })
}

func (a *App) moveDraggedTab(source *sessionView) {
	if source == nil || a.tabDragSource != source {
		return
	}
	var pt win.POINT
	if !win.GetCursorPos(&pt) {
		return
	}
	dx, dy := int(pt.X-a.tabDragStartX), int(pt.Y-a.tabDragStartY)
	if !a.tabDragMoved && dx*dx+dy*dy < 36 {
		return
	}
	a.tabDragMoved = true

	a.sessMu.Lock()
	list := append([]*sessionView(nil), a.sessions...)
	a.sessMu.Unlock()
	from := -1
	target := 0
	for i, item := range list {
		if item == source {
			from = i
			continue
		}
		if item.tabBtn == nil {
			continue
		}
		var r win.RECT
		if win.GetWindowRect(item.tabBtn.Handle(), &r) && pt.X > (r.Left+r.Right)/2 {
			target = i + 1
		}
	}
	if from < 0 {
		return
	}
	if target > from {
		target--
	}
	if target < 0 {
		target = 0
	}
	if target >= len(list) {
		target = len(list) - 1
	}
	if target == from {
		return
	}

	a.sessMu.Lock()
	for i, item := range a.sessions {
		if item == source {
			a.sessions = append(a.sessions[:i], a.sessions[i+1:]...)
			break
		}
	}
	a.sessions = append(a.sessions, nil)
	copy(a.sessions[target+1:], a.sessions[target:])
	a.sessions[target] = source
	a.sessMu.Unlock()
	a.layoutTabs()
}

// showTabMenu 在会话标签上弹出右键菜单：重新连接 / 关闭会话。
func (a *App) showTabMenu(s *sessionView) {
	if a.sessWin == nil || s == nil {
		return
	}
	reachable := s.user != "" || s.pass != ""
	cmd := a.popupMenu([]menuEntry{
		{id: 1, text: i18n.T("session.reconnect"), enabled: reachable && !s.connecting, icon: "refresh"},
		{id: 2, text: i18n.T("session.tab.close"), enabled: true, icon: "close", danger: true},
	})
	switch cmd {
	case 1:
		s.restart()
	case 2:
		a.closeSession(s)
	}
}

// showComboMenu 弹出组合键菜单：CAD/Alt+Tab/Win 等通过 SendInput 或 SendSAS 发送。
func (a *App) showComboMenu() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	if !s.hasPerm(proto.PermControl) {
		a.setStatus(i18n.T("status.noPermission"))
		return
	}
	const (
		cmdSAS = 1 + iota
		cmdAltTab
		cmdAltShiftTab
		cmdWin
		cmdTaskMgr
		cmdAltF4
		cmdLock
		cmdCtrlEsc
	)
	cmd := a.popupMenu([]menuEntry{
		{id: cmdSAS, text: i18n.T("combo.sas"), enabled: true, icon: "keyboard"},
		{id: cmdAltTab, text: i18n.T("combo.altTab"), enabled: true, icon: "keyboard"},
		{id: cmdAltShiftTab, text: i18n.T("combo.altShiftTab"), enabled: true, icon: "keyboard"},
		{id: cmdWin, text: i18n.T("combo.win"), enabled: true, icon: "keyboard"},
		{id: cmdTaskMgr, text: i18n.T("combo.taskMgr"), enabled: true, icon: "settings"},
		{id: cmdAltF4, text: i18n.T("combo.altF4"), enabled: true, icon: "close"},
		{id: cmdLock, text: i18n.T("combo.lock"), enabled: true, icon: "lock"},
		{id: cmdCtrlEsc, text: i18n.T("combo.ctrlEsc"), enabled: true, icon: "keyboard"},
	})
	switch cmd {
	case cmdSAS:
		s.sendSAS()
		a.setStatus(i18n.T("combo.sasSent"))
	case cmdAltTab:
		s.sendCombo(vkMenu, vkTab)
	case cmdAltShiftTab:
		s.sendCombo(vkMenu, vkShift, vkTab)
	case cmdWin:
		s.sendCombo(vkLWin)
	case cmdTaskMgr:
		s.sendCombo(vkControl, vkShift, vkEscape)
	case cmdAltF4:
		s.sendCombo(vkMenu, vkF4)
	case cmdLock:
		s.sendCombo(vkLWin, vkL)
	case cmdCtrlEsc:
		s.sendCombo(vkControl, vkEscape)
	}
}

// layoutSessionVideo 手动布局画面区：当前会话画面铺满容器，悬浮工具条限制在可见范围内。
func (a *App) layoutSessionVideo() {
	if a.stage == nil {
		return
	}
	cb := a.stage.ClientBoundsPixels()
	// stage 尺寸异常（布局尚未应用/被隐藏）时退回窗口客户区，避免画面被裁成 0。
	if (cb.Width <= 0 || cb.Height <= 0) && a.sessWin != nil {
		cb = a.sessWin.ClientBoundsPixels()
	}
	if s := a.activeSession(); s != nil && s.remote != nil && cb.Width > 0 && cb.Height > 0 {
		if s.video != nil {
			_ = s.video.SetBoundsPixels(walk.Rectangle{Width: cb.Width, Height: cb.Height})
		}
		_ = s.remote.SetBoundsPixels(walk.Rectangle{Width: cb.Width, Height: cb.Height})
	}
	if a.sessBar == nil {
		return
	}
	bw, bh := a.sessionBarSize()
	if bw <= 0 || bh <= 0 {
		return
	}
	if !a.barPlaced {
		a.barX = (cb.Width - bw) / 2
		if a.barX < 8 {
			a.barX = 8
		}
		a.barY = 8
	}
	maxX, maxY := cb.Width-bw, cb.Height-bh
	if maxX < 0 {
		maxX = 0
	}
	if maxY < 0 {
		maxY = 0
	}
	if a.barX > maxX {
		a.barX = maxX
	}
	if a.barY > maxY {
		a.barY = maxY
	}
	if a.barX < 0 {
		a.barX = 0
	}
	if a.barY < 0 {
		a.barY = 0
	}
	_ = a.sessBar.SetBoundsPixels(walk.Rectangle{X: a.barX, Y: a.barY, Width: bw, Height: bh})
	a.layoutSessionBarChildren(bh)
}

// sessionBarSize 计算悬浮工具条的像素尺寸：高度固定，宽度按按钮内容自适应。
func (a *App) sessionBarSize() (bw, bh int) {
	if a.sessBar == nil {
		return 0, 0
	}
	dpi := a.sessBar.DPI()
	padX := walk.IntFrom96DPI(6, dpi)
	gap := walk.IntFrom96DPI(6, dpi)
	children := a.sessBar.Children()
	count := 0
	for i := 0; i < children.Len(); i++ {
		w := children.At(i)
		if w == nil || !w.Visible() {
			continue
		}
		bw += w.MinSizePixels().Width
		count++
	}
	if count > 1 {
		bw += gap * (count - 1)
	}
	bw += padX * 2
	bh = walk.IntFrom96DPI(40, dpi)
	return
}

// layoutSessionBarChildren 手动横向排列工具条内的按钮。
// 悬浮工具条不在表单的布局树里（视频容器不参与栅格排版），它自己的 HBox
// 布局永远不会执行，子控件会停在 0×0，表现为一块空白工具条。
func (a *App) layoutSessionBarChildren(barHeight int) {
	if a.sessBar == nil {
		return
	}
	dpi := a.sessBar.DPI()
	padX := walk.IntFrom96DPI(6, dpi)
	padY := walk.IntFrom96DPI(4, dpi)
	gap := walk.IntFrom96DPI(6, dpi)
	h := barHeight - padY*2
	if h <= 0 {
		return
	}
	x := padX
	children := a.sessBar.Children()
	for i := 0; i < children.Len(); i++ {
		w := children.At(i)
		if w == nil || !w.Visible() {
			continue
		}
		ms := w.MinSizePixels()
		_ = w.SetBoundsPixels(walk.Rectangle{X: x, Y: padY, Width: ms.Width, Height: h})
		x += ms.Width + gap
	}
}

// moveSessionBar 把工具条移动到画面区内指定像素位置。
func (a *App) moveSessionBar(x, y int) {
	if a.stage == nil || a.sessBar == nil {
		return
	}
	bb := a.sessBar.BoundsPixels()
	cb := a.stage.ClientBoundsPixels()
	maxX, maxY := cb.Width-bb.Width, cb.Height-bb.Height
	if maxX < 0 {
		maxX = 0
	}
	if maxY < 0 {
		maxY = 0
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if x > maxX {
		x = maxX
	}
	if y > maxY {
		y = maxY
	}
	a.barX, a.barY = x, y
	a.barPlaced = true
	_ = a.sessBar.SetBoundsPixels(walk.Rectangle{X: x, Y: y, Width: bb.Width, Height: bb.Height})
}

// attachBarDrag 让工具条本身或拖动手柄支持鼠标拖动。
func (a *App) attachBarDrag(w walk.Widget) {
	var dragging bool
	var grabX, grabY int
	w.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.LeftButton || a.sessBar == nil || a.stage == nil || !a.sessBar.Visible() {
			return
		}
		var pt win.POINT
		if !win.GetCursorPos(&pt) {
			return
		}
		win.ScreenToClient(a.stage.Handle(), &pt)
		bb := a.sessBar.BoundsPixels()
		grabX = int(pt.X) - bb.X
		grabY = int(pt.Y) - bb.Y
		dragging = true
		win.SetCapture(w.Handle())
	})
	w.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		if !dragging {
			return
		}
		var pt win.POINT
		if !win.GetCursorPos(&pt) {
			return
		}
		win.ScreenToClient(a.stage.Handle(), &pt)
		a.moveSessionBar(int(pt.X)-grabX, int(pt.Y)-grabY)
	})
	w.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if !dragging {
			return
		}
		dragging = false
		win.ReleaseCapture()
	})
}

// setSessionBarVisible 显示/隐藏悬浮工具条。
func (a *App) setSessionBarVisible(visible bool) {
	a.barHidden = !visible
	if a.sessBar != nil {
		a.sessBar.SetVisible(visible)
		// 画面控件创建晚于工具条，重新显示时必须提到最上层，否则会被画面盖住。
		if visible {
			a.sessBar.BringToTop()
		}
	}
	if visible {
		a.layoutSessionVideo()
	}
}

// toggleSessionBar 由底部信息栏按钮切换工具条显隐。
func (a *App) toggleSessionBar() {
	if a.sessBar == nil {
		return
	}
	a.setSessionBarVisible(!a.sessBar.Visible())
}

// hideSessionWindow 隐藏会话窗口（断开后主窗口仍保留）。
func (a *App) hideSessionWindow() {
	if a.fullscreen {
		a.setSessionFullscreen(false)
	}
	a.stopFullscreenSettleTimer()
	if a.sessWin != nil {
		a.sessWin.SetVisible(false)
	}
}

// bindText 记录界面文字与 i18n key 的绑定，供 retranslate 使用。
func (a *App) bindText(key string, set func(string)) {
	a.texts = append(a.texts, textBinding{key: key, set: set})
}

func (a *App) buildMenu() {
	a.actionRuns = make(map[*walk.Action]func())
	newAction := func(key string, fn func()) *walk.Action {
		act := walk.NewAction()
		_ = act.SetText(i18n.T(key))
		a.bindText(key, func(s string) { _ = act.SetText(s) })
		if fn != nil {
			act.Triggered().Attach(fn)
			a.actionRuns[act] = fn
		}
		return act
	}
	var fileEntries []menuEntry
	var deviceEntries []menuEntry
	var viewEntries []menuEntry
	var helpEntries []menuEntry
	add := func(entries *[]menuEntry, act *walk.Action, shortcut, icon string) {
		*entries = append(*entries, menuEntry{
			id: uint32(len(*entries) + 1), enabled: true, shortcut: shortcut, icon: icon,
			action: act, run: a.actionRuns[act],
		})
	}
	separator := func(entries *[]menuEntry) {
		*entries = append(*entries, menuEntry{
			id: uint32(len(*entries) + 1), enabled: true, separator: true,
		})
	}

	a.actAddDevice = newAction("menu.file.addDevice", a.addDevice)
	add(&fileEntries, a.actAddDevice, "Ctrl+N", "plus")
	a.actAddPair = newAction("menu.file.addPair", a.addPairDevice)
	add(&fileEntries, a.actAddPair, "", "link")
	a.actAddGroup = newAction("menu.file.addGroup", a.addGroup)
	add(&fileEntries, a.actAddGroup, "Ctrl+Shift+N", "folder")
	separator(&fileEntries)
	a.actImport = newAction("menu.file.import", a.importDevices)
	add(&fileEntries, a.actImport, "", "folder")
	a.actExport = newAction("menu.file.export", a.exportDevices)
	add(&fileEntries, a.actExport, "", "download")
	add(&fileEntries, newAction("menu.file.download", a.downloadAgent), "", "download")
	add(&fileEntries, newAction("menu.file.playback", a.openPlayback), "", "play")
	separator(&fileEntries)
	a.actSettings = newAction("menu.file.settings", a.openSettings)
	add(&fileEntries, a.actSettings, "", "settings")
	a.actLocal = newAction("menu.file.local", a.openLocal)
	add(&fileEntries, a.actLocal, "", "monitor")
	separator(&fileEntries)
	add(&fileEntries, newAction("menu.file.exit", func() { a.mw.Close() }), "Alt+F4", "close")

	a.actConnect = newAction("menu.device.connect", a.connectSelected)
	add(&deviceEntries, a.actConnect, "Enter", "link")
	a.actDisconnect = newAction("menu.device.disconnect", a.disconnect)
	add(&deviceEntries, a.actDisconnect, "", "close")
	separator(&deviceEntries)
	a.actEditDevice = newAction("menu.device.edit", a.editDevice)
	add(&deviceEntries, a.actEditDevice, "", "edit")
	a.actDelete = newAction("menu.device.delete", a.deleteDevice)
	add(&deviceEntries, a.actDelete, "Delete", "trash")
	a.actRenameGroup = newAction("menu.device.renameGroup", a.renameGroup)
	add(&deviceEntries, a.actRenameGroup, "", "edit")
	a.actDeleteGroup = newAction("menu.device.deleteGroup", a.deleteGroup)
	add(&deviceEntries, a.actDeleteGroup, "", "trash")
	separator(&deviceEntries)
	a.actProbe = newAction("menu.device.probe", func() { go a.probeNow() })
	add(&deviceEntries, a.actProbe, "F5", "refresh")
	separator(&deviceEntries)
	// 首次用 RDP 连接前，可经自研会话让受控端一次性修正远程桌面配置。
	a.actFixRDP = newAction("menu.device.fixRDP", a.fixRDP)
	add(&deviceEntries, a.actFixRDP, "", "settings")

	actSearch := newAction("menu.view.search", a.focusSearch)
	add(&viewEntries, actSearch, "Ctrl+F", "search")
	separator(&viewEntries)
	a.actDetails = newAction("menu.view.details", a.openDetails)
	add(&viewEntries, a.actDetails, "", "info")
	add(&viewEntries, newAction("menu.view.tasks", a.showTaskCenter), "", "history")
	add(&viewEntries, newAction("menu.view.history", a.openHistory), "", "history")
	add(&helpEntries, newAction("menu.help.about", a.about), "", "info")

	a.menus = []commandMenu{
		{key: "menu.file", entries: fileEntries},
		{key: "menu.device", entries: deviceEntries},
		{key: "menu.view", entries: viewEntries},
		{key: "menu.help", entries: helpEntries},
	}

	shortcuts := []struct {
		action   *walk.Action
		shortcut walk.Shortcut
	}{
		{actSearch, walk.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyF}},
		{a.actAddDevice, walk.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyN}},
		{a.actAddGroup, walk.Shortcut{Modifiers: walk.ModControl | walk.ModShift, Key: walk.KeyN}},
		{a.actProbe, walk.Shortcut{Key: walk.KeyF5}},
	}
	for _, item := range shortcuts {
		_ = item.action.SetShortcut(item.shortcut)
		_ = a.mw.ShortcutActions().Add(item.action)
	}
}

// buildTreeMenu 装配设备树右键菜单，并让右键先选中悬停项。
func (a *App) buildTreeMenu() {
	entries := []menuEntry{
		{id: 1, action: a.actConnect, enabled: true, icon: "link", run: a.actionRuns[a.actConnect]},
		{id: 2, action: a.actDisconnect, enabled: true, icon: "close", run: a.actionRuns[a.actDisconnect]},
		{id: 3, separator: true, enabled: true},
		{id: 4, action: a.actEditDevice, enabled: true, icon: "edit", run: a.actionRuns[a.actEditDevice]},
		{id: 5, action: a.actDelete, enabled: true, icon: "trash", danger: true, run: a.actionRuns[a.actDelete]},
		{id: 6, action: a.actRenameGroup, enabled: true, icon: "edit", run: a.actionRuns[a.actRenameGroup]},
		{id: 7, action: a.actDeleteGroup, enabled: true, icon: "trash", danger: true, run: a.actionRuns[a.actDeleteGroup]},
		{id: 8, separator: true, enabled: true},
		{id: 9, action: a.actProbe, enabled: true, icon: "refresh", run: a.actionRuns[a.actProbe]},
	}
	a.treeView.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.RightButton {
			return
		}
		if item := a.treeView.ItemAt(x, y); item != nil {
			_ = a.treeView.SetCurrentItem(item)
		}
		a.updateActions()
		if id := popupMenuAt(a.mw, entries, nil); id != 0 {
			for _, entry := range entries {
				if entry.id == id && entry.run != nil && (entry.action == nil || entry.action.Enabled()) {
					entry.run()
					break
				}
			}
		}
	})
}

// retranslate 切换语言后即时刷新菜单、按钮条、设备树与状态栏文字。
func (a *App) retranslate() {
	if a.mw != nil {
		a.mw.SetTitle(i18n.T("app.title"))
	}
	if a.sessWin != nil {
		a.sessWin.SetTitle(a.sessionTitle())
	}
	for _, b := range a.texts {
		b.set(i18n.T(b.key))
	}
	for _, b := range a.tbButtons {
		b.btn.SetText(i18n.T(b.key))
	}
	if a.search != nil {
		setCueBanner(a.search, i18n.T("home.search"))
	}
	if a.brand != nil {
		a.brand.Invalidate()
	}
	if a.pill != nil {
		_ = a.pill.SetToolTipText(i18n.T("app.listening",
			"port", fmt.Sprint(a.settings.ListenPort),
			"dataPort", fmt.Sprint(a.settings.DataPort)))
		a.pill.Invalidate()
	}
	if a.settingsBtn != nil {
		_ = a.settingsBtn.SetToolTipText(i18n.T("tb.settings"))
	}
	if a.localBtn != nil {
		_ = a.localBtn.SetToolTipText(i18n.T("tb.local"))
	}
	if a.btnSessionSettings != nil {
		a.btnSessionSettings.SetText(i18n.T("session.settings"))
	}
	if a.btnSessionFiles != nil {
		a.btnSessionFiles.SetText(i18n.T("session.files"))
	}
	if a.btnToolbox != nil {
		a.btnToolbox.SetText(i18n.T("session.toolbox"))
		_ = a.btnToolbox.SetToolTipText(i18n.T("session.toolbox.tip"))
	}
	if a.btnPrivacy != nil {
		_ = a.btnPrivacy.SetToolTipText(i18n.T("session.privacy.tip"))
	}
	if a.btnCancelXfer != nil {
		a.btnCancelXfer.SetText(i18n.T("session.cancelXfer"))
	}
	if a.btnSessionDisconnect != nil {
		a.btnSessionDisconnect.SetText(i18n.T("session.disconnect"))
	}
	if a.btnRDPOpen != nil {
		a.btnRDPOpen.SetText(i18n.T("session.rdp.openFile"))
	}
	if a.btnRDPReopen != nil {
		a.btnRDPReopen.SetText(i18n.T("session.rdp.reopen"))
	}
	if a.btnBarHide != nil {
		_ = a.btnBarHide.SetToolTipText(i18n.T("session.toolbar.hide"))
	}
	if a.btnFullscreen != nil {
		if a.fullscreen {
			a.btnFullscreen.SetText(i18n.T("session.fullscreen.exit"))
		} else {
			a.btnFullscreen.SetText(i18n.T("session.fullscreen"))
		}
		_ = a.btnFullscreen.SetToolTipText(i18n.T("session.fullscreen.tip"))
	}
	if a.btnRecord != nil {
		if s := a.activeSession(); s != nil && s.isRecording() {
			a.btnRecord.SetText(i18n.T("session.record.stop"))
		} else {
			a.btnRecord.SetText(i18n.T("session.record"))
		}
		_ = a.btnRecord.SetToolTipText(i18n.T("session.record.tip"))
	}
	if a.btnToolbarShow != nil {
		a.btnToolbarShow.SetText(i18n.T("session.toolbar.show"))
		_ = a.btnToolbarShow.SetToolTipText(i18n.T("session.toolbar.show"))
	}
	if a.tree != nil {
		a.tree.resetText()
	}
	a.refreshTree()
	for _, s := range a.sessionList() {
		s.updateTab()
		s.setPlaceholder(s.placeholderText())
	}
	if len(a.sessionList()) == 0 {
		a.setStatus(i18n.T("app.listening",
			"port", fmt.Sprint(a.settings.ListenPort),
			"dataPort", fmt.Sprint(a.settings.DataPort)))
	}
	a.updateActions()
}

// placeholderText 该会话无画面时的提示文字：连接中显示目标地址，否则显示未连接提示。
func (s *sessionView) placeholderText() string {
	s.connMu.Lock()
	connecting := s.connecting
	s.connMu.Unlock()
	if connecting && !s.viewer.IsActive() {
		return i18n.T("status.connecting", "ip", s.dev.IP)
	}
	return i18n.T("viewer.placeholder")
}

// sessionList 返回会话列表副本（按标签顺序）。
func (a *App) sessionList() []*sessionView {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	return append([]*sessionView(nil), a.sessions...)
}

// buildChrome 在窗口显示后装配按钮条。
func (a *App) buildChrome() {
	a.mw.ToolBar().SetVisible(false)
	a.buildButtonBar()
	a.adaptTopbar()
}

// buildButtonBar 顶部工作台操作区：添加分组、添加设备与设置。
// 连接/断开保留在菜单、右键与双击操作中，避免主界面堆叠动作。
func (a *App) buildButtonBar() {
	ops := []struct {
		key     string
		icon    string
		primary bool
		fn      func()
		act     *walk.Action
	}{
		{"tb.addGroup", "folder", false, a.addGroup, a.actAddGroup},
		{"tb.addDevice", "plus", true, a.addDevice, a.actAddDevice},
		{"tb.addPair", "link", false, a.addPairDevice, a.actAddPair},
	}
	for _, op := range ops {
		btn, err := newFlatButtonIconSized(a.bar, i18n.T(op.key), op.icon, op.primary, 96, 32, op.fn)
		if err != nil {
			continue
		}
		a.tbButtons = append(a.tbButtons, tbButton{btn: btn, act: op.act, key: op.key})
	}
	if btn, err := newFlatIconButton(a.bar, "monitor", 30, 32, i18n.T("tb.local"), a.openLocal); err == nil {
		a.localBtn = btn
	}
	if btn, err := newFlatIconButton(a.bar, "settings", 30, 32, i18n.T("tb.settings"), a.openSettings); err == nil {
		a.settingsBtn = btn
	}
}

// adaptTopbar 按窗口宽度隐藏次要元素：窗口缩窄时先隐藏搜索框，再隐藏在线胶囊，
// 保证品牌与操作按钮始终完整可见（否则布局最小宽度会把窗口撑住，用户无法继续缩窄）。
func (a *App) adaptTopbar() {
	if a.mw == nil || a.topbar == nil || a.pill == nil || a.searchFrame == nil {
		return
	}
	width := walk.IntTo96DPI(int(a.mw.ClientBoundsPixels().Width), a.mw.DPI())
	// 阈值高于当前布局最小宽度：先隐藏搜索框释放宽度，窗口才能继续缩窄；
	// 最小宽度处再隐藏在线胶囊，保证剩下的品牌与操作按钮不被裁切。
	showPill := width >= 700
	showSearch := width >= 850
	changed := false
	if a.pill.Visible() != showPill {
		a.pill.SetVisible(showPill)
		changed = true
	}
	if a.searchFrame.Visible() != showSearch {
		a.searchFrame.SetVisible(showSearch)
		changed = true
	}
	if changed {
		a.topbar.RequestLayout()
	}
}

// initialSize 按屏幕可用空间计算初始窗口大小（96 DPI 单位），避免高缩放下超出屏幕。
func initialSize(dpi int) walk.Size {
	sw := int(win.GetSystemMetrics(win.SM_CXSCREEN))
	sh := int(win.GetSystemMetrics(win.SM_CYSCREEN))
	w := (sw - 40) * 96 / dpi
	h := (sh - 100) * 96 / dpi
	// 默认窗口保持紧凑，优先把屏幕空间留给远程会话窗口。
	if w > 900 {
		w = 900
	}
	if h > 620 {
		h = 620
	}
	return walk.Size{Width: w, Height: h}
}

// startHealth 每秒评估画面与网络质量，刷新标签页延迟与信息栏右侧评价。
func (a *App) startHealth() {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if a.closing.Load() {
				return
			}
			list := a.sessionList()
			if len(list) == 0 {
				continue
			}
			active := a.activeSession()
			text := ""
			for _, s := range list {
				if s != active {
					continue
				}
				if last := s.lastFrame.Load(); last > 0 && time.Since(time.Unix(0, last)) > 3*time.Second {
					text = i18n.T("status.stalled")
				} else {
					text = qualityText(s.detailsSnapshot())
				}
			}
			t := text
			a.ui(func() {
				for _, s := range list {
					s.updateTab()
				}
				a.setSessionQuality(t)
			})
		}
	}()
}

// qualityText 根据 RTT 与实时帧率给出画质评价文字。
func qualityText(d session.Details) string {
	if d.Started.IsZero() {
		return ""
	}
	label := "status.quality.poor"
	switch {
	// 目标机画面静止时按脏块编码不会产生新帧，帧率为 0 属于正常空闲状态，
	// 不能据此判成「画质较差」——否则挂着的桌面永远显示为最差质量。
	case d.FPS < 1 && d.RTTMS > 0 && d.RTTMS < 200:
		label = "status.quality.idle"
	case d.RTTMS > 0 && d.RTTMS < 40 && d.FPS >= 25:
		label = "status.quality.excellent"
	case d.RTTMS < 120 && d.FPS >= 15:
		label = "status.quality.good"
	case d.RTTMS < 300 && d.FPS >= 5:
		label = "status.quality.fair"
	}
	return i18n.T(label)
}

func (a *App) startAccept() {
	accept := func(ln interface {
		Accept() (proto.FrameConn, error)
	}) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go a.acceptConn(c)
		}
	}
	go accept(a.listener)
	if a.quicLn != nil {
		go accept(a.quicLn)
	}
	if a.udpLn != nil {
		go accept(a.udpLn)
	}
}

// acceptConn 完成握手并把连接交给对应的待连会话。
// 连接上没有会话标识，先读 HELLO 才能用来源 IP / 计算机名确定归属。
func (a *App) acceptConn(c proto.FrameConn) {
	ip := hostOnly(c.RemoteAddr().String())
	if a.auth.blocked(ip) {
		log.Printf("来源 %s 认证失败次数过多，暂时拒绝", ip)
		_ = c.Close()
		return
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	hello, err := proto.ReadHello(c)
	if err != nil {
		_ = c.Close()
		return
	}
	sv := a.matchSession(c, hello.Hostname)
	if sv == nil {
		log.Printf("收到未知来源的 agent 连接（%s / %s），已拒绝", c.RemoteAddr(), hello.Hostname)
		_ = c.Close()
		return
	}
	// 常驻 agent 用固定配对密码，推送/下载的 agent 用本会话临时密码。
	password := a.settings.PairKey
	if !hello.Resident {
		password = sv.sessPassword()
	}
	cfg := proto.SessionInfo{
		DataPort: a.dataHub.Port(),
		Perm:     sv.permSnapshot(),
		PermSet:  true,
		RateKBps: a.settings.RateKBps,
	}
	if err := proto.ServerHandshake(c, password, cfg); err != nil {
		a.auth.fail(ip)
		detail := err.Error()
		// 0.9.2 之前的 agent 没有 resident 标记，常驻模式只会用固定密码回连，
		// 这里给出明确升级提示，避免用户误判为密码错误。
		if !hello.Resident && !proto.SupportResident(hello.Agent) {
			detail += "（agent 版本 " + hello.Agent + " 过旧，常驻模式需 0.9.2+）"
			a.notifyAgentTooOld(sv, hello.Agent)
		}
		_ = audit.Append(audit.Event{
			Type: "authFail", IP: ip, Hostname: hello.Hostname, Detail: detail,
		})
		log.Printf("握手失败（%s）: %v", c.RemoteAddr(), err)
		_ = c.Close()
		return
	}
	a.auth.reset(ip)
	_ = c.SetDeadline(time.Time{})
	if !a.hasSession(sv) {
		_ = c.Close()
		return
	}
	go func() {
		if err := sv.viewer.Handle(c, hello); err != nil {
			log.Printf("会话结束（%s）: %v", sv.name(), err)
		}
	}()
}

// notifyAgentTooOld 在会话信息栏提示旧版 agent 无法完成常驻模式认证。
func (a *App) notifyAgentTooOld(sv *sessionView, ver string) {
	a.ui(func() {
		if a.activeSession() == sv {
			a.setStatus(i18n.T("status.agentTooOld", "ver", ver))
		}
	})
}

// hasSession 会话是否仍在标签列表中（握手期间用户可能已关闭标签）。
func (a *App) hasSession(s *sessionView) bool {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	for _, item := range a.sessions {
		if item == s {
			return true
		}
	}
	return false
}

// matchSession 按来源 IP 或目标机名定位待连会话。
// 身份规则：来源 IP 与设备 IP 一致；或 HELLO 里的计算机名与设备已记录的目标机名一致。
// 多网卡目标机的出口 IP 可能与设备 IP 不同，因此计算机名是第二条稳定身份；
// 两者都无法区分且只有一个会话在等待时，直接归属该会话（如首次连接的多网卡机器）。
func (a *App) matchSession(c proto.FrameConn, hostname string) *sessionView {
	ip := hostOnly(c.RemoteAddr().String())
	list := a.sessionList()
	var byIP, byHost *sessionView
	var pending []*sessionView
	for _, s := range list {
		s.connMu.Lock()
		waiting := s.connecting && !s.viewer.IsActive()
		host := s.dev.Hostname
		s.connMu.Unlock()
		if !waiting {
			continue
		}
		pending = append(pending, s)
		if ip != "" && s.dev.IP == ip {
			if byIP != nil {
				return nil
			}
			byIP = s
			continue
		}
		if host != "" && strings.EqualFold(host, hostname) {
			if byHost != nil {
				return nil
			}
			byHost = s
		}
	}
	if byIP != nil {
		return byIP
	}
	if byHost != nil {
		return byHost
	}
	if len(pending) == 1 {
		return pending[0]
	}
	return nil
}

func (a *App) startProbe() {
	stop := make(chan struct{})
	a.stopProbe = stop
	interval := time.Duration(a.settings.ProbeIntervalSec) * time.Second
	a.devices.StartProbe(stop, interval, time.Second, func() {
		a.ui(func() { a.refreshTree() })
	})
}

// restartProbe 按最新探测间隔重启探测协程。
func (a *App) restartProbe() {
	if a.stopProbe != nil {
		close(a.stopProbe)
		a.stopProbe = nil
	}
	a.startProbe()
}

// startClipboard 轮询本机剪贴板，变化时按 文件 > 图片 > 文本 的优先级同步给受控端。
func (a *App) startClipboard() {
	go a.clipLoop()
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if a.closing.Load() {
				return
			}
			if a.clip == nil || !a.clip.Changed() {
				continue
			}
			a.pushLocalClipboard()
		}
	}()
}

// pushLocalClipboard 读取本机剪贴板并发给当前标签页的受控端。
// 命中的格式若已关闭同步则整条跳过，避免把文件名、URL 等次要格式当作用户意图。
func (a *App) pushLocalClipboard() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() || !s.hasPerm(proto.PermClipboard) {
		return
	}
	hasFiles, hasImage, hasText := clipboard.Formats()
	switch {
	case hasFiles:
		if !a.settings.ClipFilesEnabled || !s.fileClipboardSupported() || !s.hasPerm(proto.PermFiles) {
			return
		}
		paths, ok := clipboard.ReadFiles()
		if !ok || len(paths) == 0 {
			return
		}
		if count, total, err := xfer.Measure(paths); err != nil ||
			count > clipboard.MaxFiles || total > clipboard.MaxFileBytes {
			a.statusf("status.clipTooLarge", "limit", filectl.HumanBytes(clipboard.MaxFileBytes))
			return
		}
		a.enqueueClip(func() { s.pushClipboardFiles(paths) })
	case hasImage:
		if !a.settings.ClipImageEnabled {
			return
		}
		png, ok := clipboard.ReadImage()
		if !ok {
			return
		}
		if len(png) > clipboard.MaxImageBytes {
			a.statusf("status.clipTooLarge", "limit", filectl.HumanBytes(clipboard.MaxImageBytes))
			return
		}
		s.viewer.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipImage, Payload: png})
	case hasText:
		if !a.settings.ClipTextEnabled {
			return
		}
		text, ok := clipboard.ReadText()
		if !ok {
			return
		}
		if text == "" {
			s.viewer.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipEmpty})
			return
		}
		s.viewer.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipText, Payload: []byte(text)})
	default:
		// 只有剪贴板确实为空时才同步清空目标机；含不支持格式时保持对端内容不变。
		if clipboard.Empty() {
			s.viewer.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipEmpty})
		}
	}
}

// enqueueClip 把剪贴板任务交给串行协程，队列只保留最新一项。
func (a *App) enqueueClip(fn func()) {
	a.clipMu.Lock()
	a.clipPending = fn
	a.clipMu.Unlock()
	select {
	case a.clipSignal <- struct{}{}:
	default:
	}
}

// clipLoop 串行执行剪贴板任务，长传输期间新内容会覆盖队列里的旧任务。
func (a *App) clipLoop() {
	for range a.clipSignal {
		if a.closing.Load() {
			return
		}
		a.clipMu.Lock()
		fn := a.clipPending
		a.clipPending = nil
		a.clipMu.Unlock()
		if fn != nil {
			fn()
		}
	}
}

// setXferBusy 控制会话工具条上“取消传输”按钮的显示，只跟随当前标签页。
func (a *App) setXferBusy(s *sessionView, busy bool) {
	if s == nil {
		return
	}
	s.xferBusy.Store(busy)
	a.ui(func() {
		if s != a.activeSession() {
			return
		}
		if a.btnCancelXfer == nil {
			return
		}
		a.btnCancelXfer.SetVisible(busy)
		a.layoutSessionVideo()
	})
}

// statusf 在 UI 线程按 i18n key 刷新状态栏。
func (a *App) statusf(key string, kv ...string) {
	text := i18n.T(key, kv...)
	a.ui(func() { a.setStatus(text) })
}

func (a *App) probeNow() {
	snap := a.devices.Snapshot()
	for _, d := range snap.Devices {
		if d.Status == devmgr.StatusConnected {
			continue
		}
		d := d
		go func() {
			status := devmgr.StatusOffline
			if devmgr.Probe(d.IP, time.Second) {
				status = devmgr.StatusOnline
			}
			a.devices.SetStatus(d.ID, status)
			a.ui(func() { a.refreshTree() })
		}()
	}
}

func (a *App) shutdown() {
	a.closing.Store(true)
	a.enqueueClip(nil)
	if a.stopProbe != nil {
		close(a.stopProbe)
	}
	for _, s := range a.sessionList() {
		if s.files != nil {
			s.files.Close()
		}
		if s.audio != nil {
			s.audio.Close()
		}
		s.viewer.Disconnect()
	}
	if a.listener != nil {
		_ = a.listener.Close()
	}
	if a.quicLn != nil {
		_ = a.quicLn.Close()
	}
	if a.udpLn != nil {
		_ = a.udpLn.Close()
	}
	if a.dataLn != nil {
		_ = a.dataLn.Close()
	}
	if a.share != nil {
		a.share.Close()
	}
	devmgr.CloseICMP()
}

// ui 把 fn 投递到 UI 线程执行；主窗口已开始销毁时直接丢弃，避免操作已释放的控件。
func (a *App) ui(fn func()) {
	if a.mw == nil || a.closing.Load() {
		return
	}
	a.mw.Synchronize(fn)
}

func (a *App) setStatus(s string) {
	if a.status != nil {
		a.status.SetText(s)
	}
}

func (a *App) refreshTree() {
	if a.tree == nil {
		return
	}
	selID := ""
	var selGroup string
	if n, ok := a.treeView.CurrentItem().(*treeNode); ok {
		if n.device != nil {
			selID = n.device.ID
		} else if n.group != nil {
			selGroup = n.group.ID
		}
	}
	lib := a.devices.Snapshot()
	// 记录当前展开的分组，过滤切换重建树后恢复，避免清空搜索时全部折叠。
	expanded := make(map[string]bool, len(a.tree.groups))
	if a.treeView != nil {
		for id, n := range a.tree.groups {
			if a.treeView.Expanded(n) {
				expanded[id] = true
			}
		}
	}
	a.tree.SetFilter(a.filter)
	a.tree.Refresh(lib)
	a.updateEmptyState(lib)
	a.updateStatusPill(lib)
	if a.treeView != nil {
		_ = a.treeView.SetExpanded(a.tree.root, true)
		// 搜索结果全部展开，避免命中设备藏在折叠分组里；清空后恢复原展开状态。
		for id, n := range a.tree.groups {
			if a.filter != "" || expanded[id] {
				_ = a.treeView.SetExpanded(n, true)
			}
		}
		if selID != "" {
			if n := a.tree.devices[selID]; n != nil {
				_ = a.treeView.SetCurrentItem(n)
			}
		} else if selGroup != "" {
			if n := a.tree.groups[selGroup]; n != nil {
				_ = a.treeView.SetCurrentItem(n)
			}
		}
	}
}

// setFilter 更新设备搜索关键字并刷新树。
func (a *App) setFilter(s string) {
	f := strings.TrimSpace(s)
	if f == a.filter {
		return
	}
	a.filter = f
	a.refreshTree()
}

// focusSearch 将焦点移到搜索框（Ctrl+F）。
func (a *App) focusSearch() {
	if a.search != nil {
		_ = a.search.SetFocus()
	}
}

// updateEmptyState 在「无设备」与「搜索无结果」之间切换空状态。
func (a *App) updateEmptyState(lib devmgr.Library) {
	if a.emptyView == nil || a.treeView == nil {
		return
	}
	showEmpty := len(lib.Devices) == 0 || (a.filter != "" && a.tree.VisibleDeviceCount() == 0)
	switch {
	case len(lib.Devices) == 0:
		a.emptyView.SetText(i18n.T("device.empty"))
	case showEmpty:
		a.emptyView.SetText(i18n.T("home.noMatch"))
	}
	// 树与空状态共用一个单元格，而 Walk 的网格单元格只能记住一个控件：
	// 把单元格指向当前可见的那个，否则不可见控件会让整块区域塌缩成 0 尺寸。
	var target walk.Widget = a.treeView
	if showEmpty {
		target = a.emptyView
	}
	a.emptyView.SetVisible(showEmpty)
	a.treeView.SetVisible(!showEmpty)
	if a.cardGrid != nil {
		if err := a.cardGrid.SetRange(target, walk.Rectangle{Width: 1, Height: 1}); err == nil && a.card != nil {
			a.card.RequestLayout()
		}
	}
}

// updateStatusPill 汇总在线设备数并更新顶部胶囊。
func (a *App) updateStatusPill(lib devmgr.Library) {
	if a.pill == nil {
		return
	}
	online := 0
	for _, d := range lib.Devices {
		if d.Status == devmgr.StatusOnline || d.Status == devmgr.StatusConnected {
			online++
		}
	}
	a.pill.SetStats(online, len(lib.Devices))
}

func (a *App) currentDevice() *devmgr.Device {
	n, ok := a.treeView.CurrentItem().(*treeNode)
	if !ok || n.device == nil {
		return nil
	}
	return n.device
}

func (a *App) currentGroup() *devmgr.Group {
	n, ok := a.treeView.CurrentItem().(*treeNode)
	if !ok || n.group == nil {
		return nil
	}
	return n.group
}

// qualityModes 与设置页画质模式顺序一致。
var qualityModes = []string{"clear", "balanced", "smooth"}

func qualityModeIndex(mode string) int {
	for i, m := range qualityModes {
		if m == mode {
			return i
		}
	}
	return 1
}

// openSessionSettings 会话内设置：分辨率 / 视频质量 / 采集帧率 / 视频偏好。
// 修改立即下发到当前会话，并保存为后续会话默认值。
func (a *App) openSessionSettings() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	out, ok := showSessionSettings(a.sessWin, a.settings)
	if !ok {
		return
	}
	a.settings = out
	a.qualityIdx = qualityModeIndex(a.settings.QualityMode)
	s.viewer.SetRemoteQuality(a.settings.EffectiveQuality())
	s.viewer.SetRemoteFPS(a.settings.FPS)
	s.viewer.SetRemoteResolution(store.ResolutionSize(a.settings.Resolution))
	s.setPerm(a.settings.PermMask)
	s.viewer.SetRateLimit(a.settings.RateKBps)
	s.viewer.SetRemoteRate(a.settings.RateKBps)
	if s.files != nil {
		s.files.SetConflict(a.settings.Conflict)
	}
	if err := store.SaveSettings(a.settings); err != nil {
		log.Printf("保存会话设置失败: %v", err)
	}
	a.refreshSessionBar()
}

// adjustQuality 一键降质/升质：按步长调整 JPEG 质量（40–95），画质模式置为均衡。
func (a *App) adjustQuality(delta int) {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	q := a.settings.Quality + delta
	if q < 40 {
		q = 40
	}
	if q > 95 {
		q = 95
	}
	if q == a.settings.Quality {
		return
	}
	a.settings.Quality = q
	a.settings.QualityMode = "balanced"
	a.qualityIdx = qualityModeIndex(a.settings.QualityMode)
	s.viewer.SetRemoteQuality(q)
	if err := store.SaveSettings(a.settings); err != nil {
		log.Printf("保存画质设置失败: %v", err)
	}
	a.refreshSessionBar()
}

// toggleAudio 开关受控端声音转发，下一次连接沿用该选择。
func (a *App) toggleAudio() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	if !s.hasPerm(proto.PermAudio) {
		a.setStatus(i18n.T("status.noPermission"))
		return
	}
	// 只在当前会话内切换，不覆盖「新会话默认开启声音」的设置。
	on := !s.audioOn.Load()
	s.audioOn.Store(on)
	s.viewer.SetRemoteAudio(on)
	a.refreshSessionBar()
}

// togglePrivacy 开关目标机隐私屏：受控端本地屏幕显示遮罩，
// 主控端画面不受影响（遮罩窗已从屏幕捕获中排除）。
func (a *App) togglePrivacy() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	if !s.hasPerm(proto.PermControl) {
		a.setStatus(i18n.T("status.noPermission"))
		return
	}
	if !proto.SupportPrivacy(s.detailsSnapshot().Agent) {
		a.setStatus(i18n.T("status.privacyUnsupported"))
		return
	}
	// 先按用户意图切换按钮，目标机执行失败时由结果回调回退。
	s.privacyOn.Store(!s.privacyOn.Load())
	s.viewer.SetRemotePrivacy(s.privacyOn.Load())
	a.refreshSessionBar()
}

// refreshSessionBar 刷新会话工具条文字与可用状态。
func (a *App) refreshSessionBar() {
	if a.btnQualityDown == nil {
		return
	}
	s := a.activeSession()
	active := s != nil && (s.viewer.IsActive() || s.rdp != nil)
	a.btnQualityDown.SetActive(active)
	a.btnQualityUp.SetActive(active)
	if s != nil && s.audioOn.Load() {
		a.btnAudio.SetText(i18n.T("session.audio.on"))
	} else {
		a.btnAudio.SetText(i18n.T("session.audio.off"))
	}
	a.btnAudio.SetActive(active && s != nil && s.hasPerm(proto.PermAudio))
	if a.btnPrivacy != nil {
		if s != nil && s.privacyOn.Load() {
			a.btnPrivacy.SetText(i18n.T("session.privacy.on"))
		} else {
			a.btnPrivacy.SetText(i18n.T("session.privacy.off"))
		}
		a.btnPrivacy.SetActive(active && s != nil && s.hasPerm(proto.PermControl) &&
			proto.SupportPrivacy(s.detailsSnapshot().Agent))
	}
	a.btnSessionSettings.SetActive(active)
	a.btnSessionFiles.SetActive(active && s != nil && s.hasPerm(proto.PermFiles))
	if a.btnToolbox != nil {
		a.btnToolbox.SetActive(active && s != nil && s.hasPerm(proto.PermControl) &&
			proto.SupportTools(s.detailsSnapshot().Agent))
	}
	a.btnSessionDisconnect.SetActive(active)
	if a.btnRecord != nil {
		a.btnRecord.SetActive(active)
		if s != nil && s.isRecording() {
			a.btnRecord.SetText(i18n.T("session.record.stop"))
		} else {
			a.btnRecord.SetText(i18n.T("session.record"))
		}
	}
	if a.btnFullscreen != nil {
		a.btnFullscreen.SetActive(s != nil)
		if a.fullscreen {
			a.btnFullscreen.SetText(i18n.T("session.fullscreen.exit"))
		} else {
			a.btnFullscreen.SetText(i18n.T("session.fullscreen"))
		}
	}
	if a.btnCancelXfer != nil {
		a.btnCancelXfer.SetActive(active)
		a.btnCancelXfer.SetVisible(active && s.xferBusy.Load())
	}
	// 最后统一切换工具条形态：RDP 会话只保留外部窗口相关按钮。
	a.applyRDPBar(s != nil && s.rdp != nil)
}

// applyRDPBar 切换悬浮工具条形态：RDP 外部会话只保留
// 打开 .rdp / 重开 / 断开 / 隐藏，自研会话按钮全部隐藏。
func (a *App) applyRDPBar(on bool) {
	if a.sessBar == nil {
		return
	}
	keep := make(map[walk.Widget]bool, 5)
	if a.sessGrip != nil {
		keep[a.sessGrip] = true
	}
	for _, btn := range []*flatButton{a.btnRDPOpen, a.btnRDPReopen, a.btnSessionDisconnect, a.btnBarHide} {
		if btn != nil {
			keep[btn] = true
		}
	}
	children := a.sessBar.Children()
	for i := 0; i < children.Len(); i++ {
		w := children.At(i)
		if w == nil {
			continue
		}
		if on {
			w.SetVisible(keep[w])
			continue
		}
		// 恢复自研会话形态；显示器下拉与「取消传输」由各自的刷新逻辑控制。
		if w == a.displaySel || w == a.btnCancelXfer {
			continue
		}
		w.SetVisible(w != a.btnRDPOpen && w != a.btnRDPReopen)
	}
	a.layoutSessionVideo()
}

// openRDPFile 打开当前 RDP 会话的 .rdp 文件。
func (a *App) openRDPFile() {
	if s := a.activeSession(); s != nil && s.rdp != nil {
		s.openRDPFile()
	}
}

// reopenRDP 重新打开当前 RDP 会话的外部窗口。
func (a *App) reopenRDP() {
	if s := a.activeSession(); s != nil && s.rdp != nil {
		s.reopenRDP()
	}
}

// fixRDP 经当前自研会话让受控端修正 Windows 远程桌面配置。
func (a *App) fixRDP() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		walk.MsgBox(a.mw, i18n.T("rdp.fixTitle"), i18n.T("rdp.needSession"),
			walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	if !proto.SupportRDPPrep(s.detailsSnapshot().Agent) {
		walk.MsgBox(a.mw, i18n.T("rdp.fixTitle"), i18n.T("rdp.agentOld"),
			walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}
	s.connMu.Lock()
	edition := s.dev.Edition
	s.connMu.Unlock()
	if devmgr.IsHomeEdition(edition) {
		walk.MsgBox(a.mw, i18n.T("rdp.homeTitle"), i18n.T("rdp.homeText"),
			walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}
	// 展示具体改动清单，用户勾选后才下发；不再无条件修改所有配置。
	mask := showRDPFixDialog(a.mw, s.dev)
	if mask == 0 {
		return
	}
	s.viewer.RequestRDPPrep(mask)
	a.setStatus(i18n.T("rdp.fixing"))
}

// openRDPExternal 直接新建一个 RDP 外部会话标签（自动修复成功后调用）。
func (a *App) openRDPExternal(dev devmgr.Device) {
	if n := len(a.sessionList()); n >= a.settings.MaxSessions {
		walk.MsgBox(a.mw, i18n.T("common.info"),
			i18n.T("connect.sessionLimit", "n", fmt.Sprint(a.settings.MaxSessions)),
			walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	dev.ConnMode = devmgr.ModeRDP
	sv := a.addSession(dev)
	user := dev.AdminUser
	pass, _ := a.devices.Credential(dev)
	sv.startRDP(user, pass)
}

// cancelTransfer 中止当前拖拽上传/剪贴板同步。
func (a *App) cancelTransfer() {
	if s := a.activeSession(); s != nil && s.files != nil {
		s.files.CancelTransfer()
	}
}

// selectDisplay 切换当前会话的采集显示器，并记住该设备的选择。
func (a *App) selectDisplay(idx int) {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	s.viewer.SetRemoteDisplay(idx)
	s.connMu.Lock()
	dev := s.dev
	s.dev.DisplayIndex = idx
	s.connMu.Unlock()
	if dev.ID != "" {
		if err := a.devices.SetDisplayIndex(dev.ID, idx); err != nil {
			log.Printf("保存显示器选择失败: %v", err)
		}
	}
}

// refreshDisplaySelect 按当前会话的显示器列表重建下拉框；旧 agent 直接隐藏。
func (a *App) refreshDisplaySelect(s *sessionView) {
	if a.displaySel == nil {
		return
	}
	if s == nil || !proto.SupportMultiDisplay(s.detailsSnapshot().Agent) {
		a.displaySel.SetVisible(false)
		a.displaySel.SetActive(false)
		a.layoutSessionVideo()
		return
	}
	s.displaysMu.Lock()
	d := s.displays
	s.displaysMu.Unlock()
	if len(d.Items) == 0 {
		a.displaySel.SetVisible(false)
		a.layoutSessionVideo()
		return
	}
	items := make([]string, 0, len(d.Items))
	for _, it := range d.Items {
		// 工具条按钮宽度固定，带上「（主）」会被省略号截断，这里只保留序号与分辨率。
		items = append(items, fmt.Sprintf("%s · %dx%d",
			i18n.T("session.display.item", "n", fmt.Sprint(it.Index+1)), it.Width, it.Height))
	}
	a.displaySel.SetVisible(true)
	if strings.Join(items, "\x00") != strings.Join(a.displaySel.Items(), "\x00") {
		a.displaySel.SetItems(items)
	}
	if d.Current >= 0 && d.Current < len(items) && a.displaySel.CurrentIndex() != d.Current {
		a.displaySel.SetCurrentIndex(d.Current)
	}
	a.displaySel.SetActive(s.viewer.IsActive())
	a.layoutSessionVideo()
}

func (a *App) updateActions() {
	s := a.activeSession()
	active := s != nil && (s.viewer.IsActive() || s.rdp != nil)
	dev := a.currentDevice()
	group := a.currentGroup()

	var pending bool
	if dev != nil {
		if item := a.sessionOfDevice(dev.ID); item != nil {
			item.connMu.Lock()
			pending = item.connecting || item.viewer.IsActive()
			item.connMu.Unlock()
		}
	}

	if a.actConnect != nil {
		a.actConnect.SetEnabled(dev != nil && !pending)
	}
	if a.actDisconnect != nil {
		a.actDisconnect.SetEnabled(active || s != nil)
	}
	if a.actEditDevice != nil {
		a.actEditDevice.SetEnabled(dev != nil)
	}
	if a.actDelete != nil {
		a.actDelete.SetEnabled(dev != nil)
	}
	if a.actRenameGroup != nil {
		a.actRenameGroup.SetEnabled(group != nil)
	}
	if a.actDeleteGroup != nil {
		a.actDeleteGroup.SetEnabled(group != nil)
	}
	if a.actDetails != nil {
		a.actDetails.SetEnabled(active)
	}
	if a.actFixRDP != nil {
		a.actFixRDP.SetEnabled(s != nil && s.viewer.IsActive())
	}
	for _, b := range a.tbButtons {
		if b.act != nil {
			b.btn.SetActive(b.act.Enabled())
		}
	}
	// 连接状态变化后重绘设备树，行内按钮文字（连接/断开连接）随之更新。
	if a.treeView != nil {
		a.treeView.Invalidate()
	}
	a.refreshSessionBar()
}

// markConnected 首次收到会话统计时标记设备已连接。
// connectSelected 连接选中设备：已有会话则切换到其标签，否则新建会话。
func (a *App) connectSelected() {
	dev := a.currentDevice()
	if dev == nil {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("connect.noSelection"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	a.connectDevice(*dev)
}

// connectDevice 用设备自身的凭据发起连接；设备已有会话时切到对应标签。
func (a *App) connectDevice(target devmgr.Device) {
	if s := a.sessionOfDevice(target.ID); s != nil {
		a.showSessionWindow(s)
		return
	}
	if n := len(a.sessionList()); n >= a.settings.MaxSessions {
		walk.MsgBox(a.mw, i18n.T("common.info"),
			i18n.T("connect.sessionLimit", "n", fmt.Sprint(a.settings.MaxSessions)),
			walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	if a.sessWin == nil {
		return
	}
	// RDP 设备：独立连接路径，由 mstsc 直连目标 3389，不经受控端转发。
	if target.ConnMode == devmgr.ModeRDP {
		a.connectRDPDevice(target)
		return
	}
	// 无人值守直连不依赖管理员凭据：只有回退推送时才需要，缺失时由 startConnect 里补问。
	// 刚添加的配对码设备调用方已带明文密码，只有空值时才回落到解码后的密文。
	if k := devmgr.DecodeConnectKey(target); k != "" {
		target.ConnectKey = k
	}
	// 连接前自检：直连可用则静默通过；需要注入临时受控端时先展示自检结论并确认。
	if !a.farDeskPreflight(target) {
		a.setStatus(i18n.T("connect.cancel"))
		return
	}
	var user, pass string
	if target.ConnectKey != "" {
		user = target.AdminUser
		if p, err := a.devices.Credential(target); err == nil {
			pass = p
		}
	} else {
		// 这里必须给外层 pass 赋值；用 := 会遮蔽它，导致推送始终拿到空密码。
		if p, cerr := a.devices.Credential(target); cerr == nil {
			pass = p
		}
		user = target.AdminUser
		// 空密码也是有效凭据：设备里标记过 EmptyPassword 就不再重复弹框要密码。
		hasCred := user != "" && (pass != "" || target.EmptyPassword)
		if !hasCred {
			// 先尝试复用本机凭据管理器中 mstsc 保存的凭据，省去重复输入
			if u, p, ok := deploy.SavedCredential(target.IP); ok {
				user, pass = u, p
				hasCred = true
				a.setStatus(i18n.T("connect.savedCred", "user", user))
			}
		}
		if !hasCred {
			u, p, ok := showCredentials(a.mw, target.IP, user)
			if !ok {
				a.setStatus(i18n.T("connect.cancel"))
				return
			}
			user, pass = u, p
			if target.SaveCredential {
				target.AdminUser = user
				if err := a.devices.UpdateDevice(target, pass, true); err != nil {
					walk.MsgBox(a.mw, i18n.T("common.warning"), err.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
				} else {
					a.refreshTree()
				}
			}
		}
	}
	sv := a.addSession(target)
	sv.startConnect(user, pass)
}

// deviceByID 按 ID 从设备库快照中取设备。
func (a *App) deviceByID(id string) *devmgr.Device {
	lib := a.devices.Snapshot()
	for i := range lib.Devices {
		if lib.Devices[i].ID == id {
			d := lib.Devices[i]
			return &d
		}
	}
	return nil
}

// disconnect 断开当前标签页的会话。
func (a *App) disconnect() {
	if s := a.activeSession(); s != nil {
		s.close()
	}
}

// closeSession 关闭指定标签页。
func (a *App) closeSession(s *sessionView) {
	if s != nil {
		s.close()
	}
}

// disconnectAll 断开全部会话（关闭会话窗口/退出程序）。
func (a *App) disconnectAll() {
	for _, s := range a.sessionList() {
		s.close()
	}
}

func (a *App) addDevice() {
	var groupID string
	if g := a.currentGroup(); g != nil {
		groupID = g.ID
	}
	dev := devmgr.Device{GroupID: groupID, SaveCredential: a.settings.SaveCredential, CtrlPort: proto.DefaultControlPort}
	res := showDeviceDialog(a.mw, a.devices.Snapshot(), dev, true, "")
	if !res.Confirmed {
		return
	}
	added, err := a.devices.AddDevice(res.Device, res.Password)
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if res.ConnectKey != "" {
		if err := a.devices.SetConnectKey(added.ID, res.ConnectKey); err != nil {
			walk.MsgBox(a.mw, i18n.T("common.warning"), err.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
		}
	}
	a.refreshTree()
}

// addPairDevice 通过配对码添加设备：目标机只需运行 FarDesk 并开启无人值守，
// 主控端用设备码 + 配对密码直连，不需要管理员凭据。
func (a *App) addPairDevice() {
	res := showPairDialog(a.mw, proto.DefaultControlPort)
	if !res.Confirmed {
		return
	}
	added, err := a.devices.AddDevice(res.Device, "")
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if err := a.devices.SetConnectKey(added.ID, res.PairKey); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.warning"), err.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
	}
	a.refreshTree()
	added.ConnectKey = res.PairKey
	if walk.MsgBox(a.mw, i18n.T("pair.title"), i18n.T("pair.added", "name", added.Name),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) == walk.DlgCmdYes {
		a.connectDevice(added)
	}
}

func (a *App) editDevice() {
	dev := a.currentDevice()
	if dev == nil {
		return
	}
	editing := *dev
	editing.ConnectKey = devmgr.DecodeConnectKey(editing)
	savedPassword, _ := a.devices.Credential(editing)
	res := showDeviceDialog(a.mw, a.devices.Snapshot(), editing, false, savedPassword)
	if !res.Confirmed {
		return
	}
	if err := a.devices.UpdateDevice(res.Device, res.Password, res.PasswordChanged); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if res.ConnectChanged {
		if err := a.devices.SetConnectKey(res.Device.ID, res.ConnectKey); err != nil {
			walk.MsgBox(a.mw, i18n.T("common.warning"), err.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
		}
	}
	a.refreshTree()
}

func (a *App) deleteDevice() {
	dev := a.currentDevice()
	if dev == nil {
		return
	}
	if walk.MsgBox(a.mw, i18n.T("device.delete.title"),
		i18n.T("device.delete.confirm", "name", dev.Name),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	if err := a.devices.DeleteDevice(dev.ID); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
	}
	a.refreshTree()
}

func (a *App) addGroup() {
	parentID := ""
	if g := a.currentGroup(); g != nil {
		parentID = g.ID
	}
	name, pid, ok := showGroupDialog(a.mw, i18n.T("group.add.title"), "", a.devices.Snapshot(), parentID)
	if !ok {
		return
	}
	if _, err := a.devices.AddGroup(name, pid); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	a.refreshTree()
}

// importDevices 从 JSON 设备库或通用地址簿 CSV 导入设备与分组（不含保存的密码）。
func (a *App) importDevices() {
	dlg := &walk.FileDialog{
		Title:       i18n.T("devices.import.title"),
		Filter:      i18n.T("devices.filter"),
		FilterIndex: 1,
	}
	ok, err := dlg.ShowOpen(a.mw)
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if !ok {
		return
	}
	var st devmgr.PortableStats
	switch strings.ToLower(filepath.Ext(dlg.FilePath)) {
	case ".rdp":
		st, err = a.devices.ImportRDP(dlg.FilePath)
	case ".csv":
		st, err = a.devices.ImportCSV(dlg.FilePath)
	default:
		st, err = a.devices.ImportFrom(dlg.FilePath)
	}
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	a.refreshTree()
	walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("devices.import.done",
		"groups", fmt.Sprint(st.Groups),
		"devices", fmt.Sprint(st.Devices),
		"skipped", fmt.Sprint(st.Skipped)), walk.MsgBoxIconInformation|walk.MsgBoxOK)
}

// exportDevices 把设备与分组导出为 JSON 文件，便于换电脑后导入。
func (a *App) exportDevices() {
	dlg := &walk.FileDialog{
		Title:       i18n.T("devices.export.title"),
		Filter:      i18n.T("devices.export.filter"),
		FilterIndex: 1,
		FilePath:    "fardesk-devices.json",
	}
	ok, err := dlg.ShowSave(a.mw)
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if !ok {
		return
	}
	st, err := a.devices.ExportTo(dlg.FilePath)
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("devices.export.done",
		"groups", fmt.Sprint(st.Groups),
		"devices", fmt.Sprint(st.Devices)), walk.MsgBoxIconInformation|walk.MsgBoxOK)
}

func (a *App) renameGroup() {
	g := a.currentGroup()
	if g == nil {
		return
	}
	name, _, ok := showGroupDialog(a.mw, i18n.T("menu.device.renameGroup"), g.Name, a.devices.Snapshot(), g.ParentID)
	if !ok || name == g.Name {
		return
	}
	if err := a.devices.RenameGroup(g.ID, name); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
	}
	a.refreshTree()
}

func (a *App) deleteGroup() {
	g := a.currentGroup()
	if g == nil {
		return
	}
	if walk.MsgBox(a.mw, i18n.T("group.delete.title"),
		i18n.T("group.delete.confirm", "name", g.Name),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	if err := a.devices.DeleteGroup(g.ID); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
	}
	a.refreshTree()
}

func (a *App) openSettings() {
	out, ok := showSettings(a.mw, a.settings)
	if !ok {
		return
	}
	langChanged := out.Language != a.settings.Language
	themeChanged := out.Theme != a.settings.Theme
	portChanged := out.ListenPort != a.settings.ListenPort || out.DataPort != a.settings.DataPort
	shareChanged := out.SharePort != a.settings.SharePort
	probeChanged := out.ProbeIntervalSec != a.settings.ProbeIntervalSec
	audioChanged := out.AudioEnabled != a.settings.AudioEnabled
	a.settings = out
	if err := store.SaveSettings(out); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
	}
	// 下载端口变更后立即重启下载服务，并重新检查防火墙放行。
	if shareChanged && a.share != nil {
		a.share.Close()
		if port, err := a.share.Start(out.SharePort); err != nil {
			walk.MsgBox(a.mw, i18n.T("common.error"), i18n.T("share.startFail", "err", err.Error()),
				walk.MsgBoxIconError|walk.MsgBoxOK)
		} else {
			go a.ensureShareFirewall(port)
		}
	}
	i18n.SetLang(out.Language)
	if langChanged {
		a.retranslate()
	}
	if themeChanged {
		a.applyTheme(out.Theme)
	}
	if probeChanged {
		a.restartProbe()
	}
	if portChanged {
		walk.MsgBox(a.mw, i18n.T("settings.title"), i18n.T("settings.portChanged"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
	}
	// 限速与冲突策略对当前会话即时生效，下次文件传输使用新设置。
	if s := a.activeSession(); s != nil {
		s.viewer.SetRateLimit(out.RateKBps)
		s.viewer.SetRemoteRate(out.RateKBps)
		s.viewer.SetRemoteEncoder(out.EncoderMode)
		if s.files != nil {
			s.files.SetConflict(out.Conflict)
		}
		// 默认声音开关变化时，同步到当前会话，避免设置看起来没生效。
		if audioChanged {
			s.audioOn.Store(out.AudioEnabled)
			s.viewer.SetRemoteAudio(out.AudioEnabled && s.hasPerm(proto.PermAudio))
			a.refreshSessionBar()
		}
	}
}

// startShare 启动内网下载服务：端口取设置里的「下载端口」，随程序启动常驻监听。
func (a *App) startShare() {
	if a.share == nil {
		return
	}
	port, err := a.share.Start(a.settings.SharePort)
	if err != nil {
		log.Printf("下载服务启动失败（端口 %d）: %v", a.settings.SharePort, err)
		a.setStatus(i18n.T("share.startFail", "err", err.Error()))
		return
	}
	log.Printf("下载服务已启动：端口 %d", port)
	go a.ensureShareFirewall(port)
}

// ensureShareFirewall 首次为下载端口放行入站访问（含公用网络）。
// 规则缺失时弹一次 UAC，成功后不再提示；用户拒绝则本次运行不再重复打扰。
func (a *App) ensureShareFirewall(port int) {
	if port <= 0 || deploy.FirewallAllowed(port) {
		return
	}
	if a.settings.FirewallPort == port {
		return
	}
	a.settings.FirewallPort = port
	if err := store.SaveSettings(a.settings); err != nil {
		log.Printf("保存防火墙提示状态失败: %v", err)
	}
	// 提权进程只做一件事：netsh 添加放行规则，随后立即退出。
	if err := agent.RunElevated([]string{fmt.Sprintf("-firewall=%d", port)}, 2*time.Minute); err != nil {
		log.Printf("下载端口 %d 防火墙放行失败: %v", port, err)
		a.ui(func() { a.setStatus(i18n.T("share.firewallFail", "port", fmt.Sprint(port))) })
		return
	}
	a.ui(func() { a.setStatus(i18n.T("share.firewallOk", "port", fmt.Sprint(port))) })
}

// downloadAgent 显示受控端下载地址与目标机可直接执行的命令。
func (a *App) downloadAgent() {
	if a.share == nil || !a.share.Started() {
		walk.MsgBox(a.mw, i18n.T("share.title"), i18n.T("share.notRunning"),
			walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}
	showDownloadDialog(a.mw, a.share.URLs(), a.share.Port())
}

// openLocal 本机无人值守设置：配对密码、控制端口与开机自启开关。
// 开启/关闭会写系统计划任务与 ProgramData，需要提权，因此交给提权子进程完成。
func (a *App) openLocal() {
	st := agent.UnattendedStatusOf()
	enabled, key, port, ok := showLocalDialog(a.mw, st)
	if !ok {
		return
	}
	if !enabled {
		if !st.Enabled {
			return
		}
		a.setStatus(i18n.T("local.installing"))
		go func() {
			err := agent.RunElevated([]string{"-unattended=uninstall"}, 2*time.Minute)
			a.ui(func() {
				if err != nil {
					walk.MsgBox(a.mw, i18n.T("common.error"),
						i18n.T("local.failed", "err", err.Error()), walk.MsgBoxIconError|walk.MsgBoxOK)
					return
				}
				a.setStatus(i18n.T("local.uninstallOk"))
				walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("local.uninstallOk"),
					walk.MsgBoxIconInformation|walk.MsgBoxOK)
			})
		}()
		return
	}
	args := []string{"-unattended=install", "-pairkey=" + key, "-port=" + fmt.Sprint(port)}
	a.setStatus(i18n.T("local.installing"))
	go func() {
		err := agent.RunElevated(args, 2*time.Minute)
		running := false
		if err == nil {
			// 任务刚启动时监听进程可能还没就绪，短暂轮询后再给出结论。
			for i := 0; i < 12; i++ {
				if agent.UnattendedStatusOf().Running {
					running = true
					break
				}
				time.Sleep(300 * time.Millisecond)
			}
		}
		a.ui(func() {
			if err != nil {
				walk.MsgBox(a.mw, i18n.T("common.error"),
					i18n.T("local.failed", "err", err.Error()), walk.MsgBoxIconError|walk.MsgBoxOK)
				return
			}
			msg := i18n.T("local.installOk", "key", key, "port", fmt.Sprint(port))
			if !running {
				msg = i18n.T("local.installPending", "key", key, "port", fmt.Sprint(port))
			}
			a.setStatus(msg)
			walk.MsgBox(a.mw, i18n.T("common.info"), msg, walk.MsgBoxIconInformation|walk.MsgBoxOK)
		})
	}()
}

func (a *App) openFiles() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("files.notConnected"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	if !s.hasPerm(proto.PermFiles) {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("status.noPermission"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	name := s.detailsSnapshot().Hostname
	if name == "" {
		name = s.name()
	}
	// 文件面板挂在会话窗口上，避免被远程画面窗口遮挡。
	var owner walk.Form = a.mw
	if a.sessWin != nil && a.sessWin.Visible() {
		owner = a.sessWin
	}
	showFiles(owner, s, name, a.settings.FPS)
}

func (a *App) openDetails() {
	s := a.activeSession()
	if s == nil {
		return
	}
	if s.detailsSnapshot().Started.IsZero() {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("connect.noSelection"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	showDetails(a.mw, func() session.Details {
		return s.detailsSnapshot()
	})
}

func (a *App) openHistory() {
	showHistory(a.mw)
}

func (a *App) about() {
	walk.MsgBox(a.mw, i18n.T("about.title"), i18n.T("about.text", "version", Version), walk.MsgBoxIconInformation|walk.MsgBoxOK)
}

func randomPassword() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func reasonOf(err error) string {
	switch {
	case err == nil:
		return "正常断开"
	case errors.Is(err, io.EOF):
		return "对端关闭"
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return "网络错误: " + err.Error()
	}
	return err.Error()
}

func hostOnly(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// extendedKey 判断是否为扩展键（方向键、Insert/Delete/Home/End/PageUp/PageDown、
// 右 Ctrl/Alt、小键盘 / 和 Enter）。
func extendedKey(vk uint32) bool {
	switch vk {
	case 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28,
		0x2D, 0x2E, 0xA3, 0xA5, 0x6F:
		return true
	}
	return false
}
