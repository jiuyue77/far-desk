//go:build windows

// Package ui FarDesk 主控端 Walk 图形界面（M4）。
//
// 结构：主窗口 = 菜单 + 工具栏 + 左侧设备树 + 右侧远程画面 + 状态栏。
// 连接流程：选择设备 → 校验/输入管理员凭据 → 生成会话密码 → 推送并启动 agent
// → 等待反向回连 → 建立会话；断开后按设置清理远端 agent。
package ui

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"fardesk/internal/audio"
	"fardesk/internal/clipboard"
	"fardesk/internal/deploy"
	"fardesk/internal/devmgr"
	"fardesk/internal/filectl"
	"fardesk/internal/history"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/session"
	"fardesk/internal/store"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

// Version 主控端版本
const Version = "0.9.0"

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
	mw        *walk.MainWindow
	topbar    *walk.Composite
	bar       *walk.Composite
	icon      *walk.Icon
	brand     *brandWidget
	pill      *statusPill
	search    *walk.LineEdit
	emptyView *emptyStateView
	card      *walk.Composite
	cardGrid  *walk.GridLayout
	filter    string

	settings    store.Settings
	devices     *devmgr.Manager
	tree        *deviceTree
	treeView    *walk.TreeView
	remote      *remoteView
	status      *walk.Label
	info        *walk.LinkLabel
	quality     *walk.Label
	settingsBtn *flatButton

	actAddDevice   *walk.Action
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
	actProbe       *walk.Action

	tbButtons []tbButton
	texts     []textBinding

	sess     *session.Viewer
	files    *filectl.Client
	clip     *clipboard.Watcher
	audio    *audio.Player
	listener *transport.TCPListener
	quicLn   *transport.QUICListener
	udpLn    *transport.UDPListener
	dataLn   *transport.TCPListener
	share    *deploy.Share

	// 远程会话独立窗口：仅在有会话时显示，主窗口只保留设备列表
	sessWin              *walk.MainWindow
	sessVideo            *walk.Composite
	sessBar              *walk.Composite
	sessGrip             *walk.Label
	sessInfo             *walk.LinkLabel
	sessQuality          *walk.Label
	btnQuality           *flatButton
	btnAudio             *flatButton
	btnSessionSettings   *flatButton
	btnSessionFiles      *flatButton
	btnCancelXfer        *flatButton
	btnSessionDisconnect *flatButton
	btnBarHide           *flatButton
	btnToolbarShow       *flatButton
	qualityIdx           int
	audioOn              bool
	barX, barY           int  // 悬浮工具条在视频容器内的像素坐标
	barPlaced            bool // 用户是否手动拖动过工具条
	barHidden            bool // 本次会话是否隐藏了工具条

	connMu     sync.Mutex
	connecting bool
	curDev     devmgr.Device
	curUser    string
	curPass    string
	curAgents  []string
	connMarked bool
	sessSynced bool

	detailMu  sync.Mutex
	details   session.Details
	manualDlg *walk.Dialog // 推送失败兜底对话框（连接成功后自动关闭）

	// 画面保活与质量评估
	lastFrame  atomic.Int64 // UnixNano
	userEnded  atomic.Bool  // 用户主动断开（不自动重连）
	manualConn atomic.Bool  // 本次连接走了下载兜底（受控端由目标机本机启动）
	reconnect  atomic.Int32 // 自动重连次数

	stopProbe chan struct{}
	closing   atomic.Bool

	// 剪贴板同步任务队列：只保留最新一项，避免长传输期间积压过期内容。
	clipSignal  chan struct{}
	clipMu      sync.Mutex
	clipPending func()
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
	// 清理上次运行遗留的剪贴板暂存文件。
	xfer.CleanupStaging(24 * time.Hour)

	app := &App{settings: settings}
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
	app.applyTheme(settings.Theme)
	app.updateActions()

	app.mw.Run()
	app.shutdown()
	return nil
}

func (a *App) initSession() error {
	clipW := &clipboard.Watcher{}
	clipW.Mark()
	a.clip = clipW
	a.clipSignal = make(chan struct{}, 1)

	a.qualityIdx = qualityModeIndex(a.settings.QualityMode)
	a.audioOn = a.settings.AudioEnabled
	a.audio = audio.NewPlayer()

	a.sess = &session.Viewer{
		Inbox: make(chan *proto.Frame, 256),
		OnStatus: func(s string) {
			a.ui(func() { a.setStatus(s) })
		},
		OnFrame: func(img *image.RGBA) {
			a.lastFrame.Store(time.Now().UnixNano())
			if a.remote != nil {
				a.remote.setImage(img)
			}
		},
		OnCursor: func(x, y int, visible bool) {
			if a.remote != nil {
				a.remote.setCursor(x, y, visible)
			}
		},
		OnClipboard: func(text string) {
			if !a.settings.ClipTextEnabled {
				return
			}
			var err error
			if text == "" {
				err = clipboard.Clear()
			} else {
				err = clipboard.WriteText(text)
			}
			if err == nil {
				a.clip.Mark()
			}
		},
		OnClipImage: func(png []byte) {
			if !a.settings.ClipImageEnabled || len(png) > clipboard.MaxImageBytes {
				return
			}
			if err := clipboard.WriteImage(png); err == nil {
				a.clip.Mark()
			}
		},
		OnClipFiles: func(offer proto.ClipFiles) {
			if !a.settings.ClipFilesEnabled {
				return
			}
			a.enqueueClip(func() { a.pullClipboardFiles(offer) })
		},
		OnClipEmpty: func() {
			if err := clipboard.Clear(); err == nil {
				a.clip.Mark()
			}
		},
		OnDetails: func(d session.Details) {
			a.detailMu.Lock()
			a.details = d
			a.detailMu.Unlock()
			a.markConnected()
			a.ui(func() {
				a.syncSessionControls()
				text := fmt.Sprintf("%s · %dx%d · %.1f fps · %.0f KB/s · RTT %.1f ms",
					strings.ToUpper(d.Protocol), d.Width, d.Height, d.FPS, d.KBps, d.RTTMS)
				a.info.SetText(infoLink(text))
				if a.sessInfo != nil {
					a.sessInfo.SetText(infoLink(text))
				}
			})
		},
		OnAudioFormat: func(rate, channels, bits int) {
			if a.audio == nil {
				return
			}
			if err := a.audio.Start(audio.Format{Rate: rate, Channels: channels, Bits: bits}); err != nil {
				log.Printf("音频播放初始化失败: %v", err)
				a.sess.SetRemoteAudio(false)
				msg := i18n.T("status.audioError", "err", err.Error())
				a.ui(func() {
					a.audioOn = false
					a.refreshSessionBar()
					a.setStatus(msg)
				})
			}
		},
		OnAudioPCM: func(pcm []byte) {
			if a.audio != nil {
				a.audio.Write(pcm)
			}
		},
		OnEnd: func(d session.Details, err error) {
			a.onSessionEnd(d, err)
		},
		OnSysPrep: func(r proto.SysPrepResult) {
			a.onSysPrep(r)
		},
	}
	a.files = filectl.New(a.sess)
	a.sess.OnFile = a.files.OnFrame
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
	a.sess.SetDataListener(dl, port)
	go a.sess.AcceptData()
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
	mw.SetLayout(walk.NewVBoxLayout())

	// 底部信息栏用自绘 Composite 实现，便于跟随主题配色（原生状态栏在深色下仍是亮色）。
	a.mw.StatusBar().SetVisible(false)
	a.buildMenu()

	content, err := walk.NewComposite(mw)
	if err != nil {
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
	topHBox.SetMargins(walk.Margins{HNear: 16, VNear: 10, HFar: 12, VFar: 10})
	topHBox.SetSpacing(10)
	top.SetLayout(topHBox)
	if err := top.SetMinMaxSize(walk.Size{Height: 52}, walk.Size{Height: 52}); err != nil {
		return err
	}
	a.topbar = top

	if a.brand, err = newBrandWidget(top); err != nil {
		return err
	}
	_ = a.brand.SetMinMaxSize(walk.Size{Width: 140, Height: 32}, walk.Size{Width: 140, Height: 32})

	if a.pill, err = newStatusPill(top); err != nil {
		return err
	}
	_ = a.pill.SetMinMaxSize(walk.Size{Width: 128, Height: 32}, walk.Size{Width: 128, Height: 32})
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
	if err := searchFrame.SetMinMaxSize(walk.Size{Width: 240, Height: 32}, walk.Size{Width: 240, Height: 32}); err != nil {
		return err
	}
	if _, err = newSearchIconWidget(searchFrame); err != nil {
		return err
	}
	edit, err := walk.NewLineEdit(searchFrame)
	if err != nil {
		return err
	}
	removeEditEdges(edit.Handle())
	_ = edit.SetMinMaxSize(walk.Size{Width: 206, Height: 22}, walk.Size{Width: 206, Height: 22})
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
	actionBox.SetSpacing(8)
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
	cardGrid.SetMargins(walk.Margins{})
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
	if a.status, err = walk.NewLabel(footer); err != nil {
		return err
	}
	if a.info, err = walk.NewLinkLabel(footer); err != nil {
		return err
	}
	if a.quality, err = walk.NewLabel(footer); err != nil {
		return err
	}
	// 状态文字可能很长（如策略修复结果），允许省略，否则会把窗口最小宽度
	// 撑到文本宽度，导致窗口无法缩小。
	_ = a.status.SetEllipsisMode(walk.EllipsisEnd)
	// 中间段只展示关键指标，且整段做成链接：点击后弹出完整连接详情。
	_ = a.info.SetToolTipText(i18n.T("status.infoTooltip"))
	a.info.LinkActivated().Attach(func(*walk.LinkLabelLink) {
		a.detailMu.Lock()
		started := !a.details.Started.IsZero()
		a.detailMu.Unlock()
		if started {
			a.openDetails()
		}
	})
	if err := a.quality.SetTextAlignment(walk.AlignFar); err != nil {
		return err
	}
	// 状态文字占主要宽度，指标与质量靠右。
	for _, sf := range []struct {
		w     walk.Widget
		ratio int
	}{{a.status, 3}, {a.info, 2}, {a.quality, 1}} {
		if err := footHBox.SetStretchFactor(sf.w, sf.ratio); err != nil {
			return err
		}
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

	mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		a.closing.Store(true)
		if a.sess.IsActive() {
			a.sess.Disconnect()
		}
	})
	if err := a.buildSessionWindow(); err != nil {
		return err
	}
	content.RequestLayout()
	return nil
}

// buildSessionWindow 创建远程会话窗口，启动时隐藏，连接后显示。
// 主窗口只负责设备列表，画面与操作工具条独立成窗，贴近常见远控软件。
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
	// 两行网格：视频容器吃掉全部富余空间 / 会话信息栏。
	grid := walk.NewGridLayout()
	grid.SetMargins(walk.Margins{})
	grid.SetSpacing(0)
	sw.SetLayout(grid)
	sw.StatusBar().SetVisible(false)

	// 视频容器：画面铺满，悬浮工具条作为其子控件手动定位（拖动/隐藏）。
	video, err := walk.NewComposite(sw)
	if err != nil {
		return err
	}
	// 这里必须给 video 一个布局：Walk 在构建父级布局项时，会把「没有布局的
	// Composite」当成 nil 布局项塞进 children，随后后台排版线程解引用 nil
	// （layout.minSizeEffective）导致进程直接退出——点击连接、会话窗首次显示时必现。
	// 空网格布局不含任何单元格，不会改动画面和悬浮工具条，二者仍由
	// layoutSessionVideo 手动定位。
	if err := video.SetLayout(walk.NewGridLayout()); err != nil {
		return err
	}
	a.sessVideo = video

	// 悬浮工具条：拖动手柄 / 画质 / 声音 / 设置 / 文件 / 断开 / 隐藏。
	sessBar, err := walk.NewComposite(video)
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
	sessBar.SetBackground(themeBrush(activePalette.BarBg))

	grip, gerr := walk.NewLabel(sessBar)
	if gerr == nil {
		grip.SetText("≡")
		grip.SetTextAlignment(walk.AlignCenter)
		grip.SetToolTipText(i18n.T("session.toolbar.drag"))
		_ = grip.SetMinMaxSize(walk.Size{Width: 20}, walk.Size{Width: 20})
		grip.SetBackground(themeBrush(activePalette.BarBg))
		grip.SetTextColor(activePalette.BarText)
		a.sessGrip = grip
		a.attachBarDrag(grip)
	}
	a.attachBarDrag(sessBar)

	audioLabel := i18n.T("session.audio.off")
	if a.audioOn {
		audioLabel = i18n.T("session.audio.on")
	}
	if a.btnQuality, err = newOverlayButtonSized(sessBar,
		i18n.T("session.quality", "mode", i18n.T("settings.quality."+qualityModes[a.qualityIdx])),
		128, 32, a.cycleQuality); err != nil {
		return err
	}
	if a.btnAudio, err = newOverlayButtonSized(sessBar, audioLabel, 92, 32, a.toggleAudio); err != nil {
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
	if a.btnBarHide, err = newOverlayButtonSized(sessBar, "×", 30, 32, func() {
		a.setSessionBarVisible(false)
	}); err != nil {
		return err
	}
	_ = a.btnBarHide.SetToolTipText(i18n.T("session.toolbar.hide"))

	rv, err := newRemoteView(video, a)
	if err != nil {
		return err
	}
	a.remote = rv
	// 远程画面后创建会覆盖同层控件，重新把工具条提到最上层保持悬浮。
	_ = a.sessBar.BringToTop()
	rv.setPlaceholder(i18n.T("viewer.placeholder"))

	// 会话信息栏：与主窗口一样显示协议/分辨率/帧率/码率/RTT 与画质评价，
	// 会话期间无需切回主窗口查看。
	foot, err := walk.NewComposite(sw)
	if err != nil {
		return err
	}
	footHBox := walk.NewHBoxLayout()
	footHBox.SetMargins(walk.Margins{HNear: 12, VNear: 5, HFar: 12, VFar: 5})
	footHBox.SetSpacing(12)
	foot.SetLayout(footHBox)
	if a.sessInfo, err = walk.NewLinkLabel(foot); err != nil {
		return err
	}
	if a.sessQuality, err = walk.NewLabel(foot); err != nil {
		return err
	}
	if err := a.sessQuality.SetTextAlignment(walk.AlignFar); err != nil {
		return err
	}
	a.sessInfo.LinkActivated().Attach(func(*walk.LinkLabelLink) {
		a.detailMu.Lock()
		started := !a.details.Started.IsZero()
		a.detailMu.Unlock()
		if started {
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

	if err := grid.SetRange(video, walk.Rectangle{X: 0, Y: 0, Width: 1, Height: 1}); err != nil {
		return err
	}
	if err := grid.SetRange(foot, walk.Rectangle{X: 0, Y: 1, Width: 1, Height: 1}); err != nil {
		return err
	}
	for row, factor := range []int{1000, 1} {
		if err := grid.SetRowStretchFactor(row, factor); err != nil {
			return err
		}
	}

	video.SizeChanged().Attach(func() {
		a.layoutSessionVideo()
	})

	// 关闭会话窗口即断开连接；阻止销毁窗口，下次连接复用。
	sw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if a.closing.Load() {
			return
		}
		*canceled = true
		a.disconnect()
	})
	return nil
}

// sessionTitle 会话窗口标题：优先设备名，其次 IP。
func (a *App) sessionTitle() string {
	a.connMu.Lock()
	dev := a.curDev
	a.connMu.Unlock()
	name := dev.Name
	if name == "" {
		name = dev.IP
	}
	if name == "" {
		return i18n.T("session.window")
	}
	return i18n.T("session.windowTitle", "name", name)
}

// showSessionWindow 显示并前置会话窗口。
func (a *App) showSessionWindow() {
	if a.sessWin == nil {
		return
	}
	a.sessWin.SetTitle(a.sessionTitle())
	a.sessWin.SetVisible(true)
	if win.IsIconic(a.sessWin.Handle()) {
		win.ShowWindow(a.sessWin.Handle(), win.SW_RESTORE)
	}
	win.BringWindowToTop(a.sessWin.Handle())
	win.SetForegroundWindow(a.sessWin.Handle())
	a.barHidden = false
	if a.sessBar != nil {
		a.sessBar.SetVisible(true)
	}
	a.layoutSessionVideo()
	if a.remote != nil {
		_ = a.remote.SetFocus()
	}
}

// layoutSessionVideo 手动布局视频区域：画面铺满容器，悬浮工具条限制在可见范围内。
func (a *App) layoutSessionVideo() {
	if a.sessVideo == nil {
		return
	}
	cb := a.sessVideo.ClientBoundsPixels()
	if a.remote != nil && cb.Width > 0 && cb.Height > 0 {
		_ = a.remote.SetBoundsPixels(walk.Rectangle{Width: cb.Width, Height: cb.Height})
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

// moveSessionBar 把工具条移动到视频容器内指定像素位置。
func (a *App) moveSessionBar(x, y int) {
	if a.sessVideo == nil || a.sessBar == nil {
		return
	}
	bb := a.sessBar.BoundsPixels()
	cb := a.sessVideo.ClientBoundsPixels()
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
		if button != walk.LeftButton || a.sessBar == nil || a.sessVideo == nil || !a.sessBar.Visible() {
			return
		}
		var pt win.POINT
		if !win.GetCursorPos(&pt) {
			return
		}
		win.ScreenToClient(a.sessVideo.Handle(), &pt)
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
		win.ScreenToClient(a.sessVideo.Handle(), &pt)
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
	if a.sessWin != nil {
		a.sessWin.SetVisible(false)
	}
}

// bindText 记录界面文字与 i18n key 的绑定，供 retranslate 使用。
func (a *App) bindText(key string, set func(string)) {
	a.texts = append(a.texts, textBinding{key: key, set: set})
}

func (a *App) buildMenu() {
	newAction := func(key string, fn func()) *walk.Action {
		act := walk.NewAction()
		_ = act.SetText(i18n.T(key))
		a.bindText(key, func(s string) { _ = act.SetText(s) })
		if fn != nil {
			act.Triggered().Attach(fn)
		}
		return act
	}
	menu := a.mw.Menu()
	add := func(parent *walk.Menu, act *walk.Action) { _ = parent.Actions().Add(act) }
	sub := func(parent *walk.Menu, key string) *walk.Menu {
		m, err := walk.NewMenu()
		if err != nil {
			return parent
		}
		if act, err := parent.Actions().AddMenu(m); err == nil {
			_ = act.SetText(i18n.T(key))
			a.bindText(key, func(s string) { _ = act.SetText(s) })
		}
		return m
	}

	fileMenu := sub(menu, "menu.file")
	a.actAddDevice = newAction("menu.file.addDevice", a.addDevice)
	add(fileMenu, a.actAddDevice)
	a.actAddGroup = newAction("menu.file.addGroup", a.addGroup)
	add(fileMenu, a.actAddGroup)
	add(fileMenu, walk.NewSeparatorAction())
	a.actImport = newAction("menu.file.import", a.importDevices)
	add(fileMenu, a.actImport)
	a.actExport = newAction("menu.file.export", a.exportDevices)
	add(fileMenu, a.actExport)
	add(fileMenu, walk.NewSeparatorAction())
	a.actSettings = newAction("menu.file.settings", a.openSettings)
	add(fileMenu, a.actSettings)
	add(fileMenu, walk.NewSeparatorAction())
	add(fileMenu, newAction("menu.file.exit", func() { a.mw.Close() }))

	devMenu := sub(menu, "menu.device")
	a.actConnect = newAction("menu.device.connect", a.connectSelected)
	add(devMenu, a.actConnect)
	a.actDisconnect = newAction("menu.device.disconnect", a.disconnect)
	add(devMenu, a.actDisconnect)
	add(devMenu, walk.NewSeparatorAction())
	a.actEditDevice = newAction("menu.device.edit", a.editDevice)
	add(devMenu, a.actEditDevice)
	a.actDelete = newAction("menu.device.delete", a.deleteDevice)
	add(devMenu, a.actDelete)
	a.actRenameGroup = newAction("menu.device.renameGroup", a.renameGroup)
	add(devMenu, a.actRenameGroup)
	a.actDeleteGroup = newAction("menu.device.deleteGroup", a.deleteGroup)
	add(devMenu, a.actDeleteGroup)
	add(devMenu, walk.NewSeparatorAction())
	a.actProbe = newAction("menu.device.probe", func() { go a.probeNow() })
	add(devMenu, a.actProbe)

	viewMenu := sub(menu, "menu.view")
	actSearch := newAction("menu.view.search", a.focusSearch)
	add(viewMenu, actSearch)
	add(viewMenu, walk.NewSeparatorAction())
	a.actDetails = newAction("menu.view.details", a.openDetails)
	add(viewMenu, a.actDetails)
	add(viewMenu, newAction("menu.view.history", a.openHistory))

	helpMenu := sub(menu, "menu.help")
	add(helpMenu, newAction("menu.help.about", a.about))

	// 快捷键：Ctrl+F 搜索设备、Ctrl+N 添加设备、Ctrl+Shift+N 添加分组、F5 刷新探测
	_ = actSearch.SetShortcut(walk.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyF})
	_ = a.actAddDevice.SetShortcut(walk.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyN})
	_ = a.actAddGroup.SetShortcut(walk.Shortcut{Modifiers: walk.ModControl | walk.ModShift, Key: walk.KeyN})
	_ = a.actProbe.SetShortcut(walk.Shortcut{Key: walk.KeyF5})
}

// buildTreeMenu 装配设备树右键菜单，并让右键先选中悬停项。
func (a *App) buildTreeMenu() {
	menu, err := walk.NewMenu()
	if err != nil {
		return
	}
	add := func(act *walk.Action) { _ = menu.Actions().Add(act) }
	add(a.actConnect)
	add(a.actDisconnect)
	add(walk.NewSeparatorAction())
	add(a.actEditDevice)
	add(a.actDelete)
	add(walk.NewSeparatorAction())
	add(a.actProbe)
	a.treeView.SetContextMenu(menu)

	a.treeView.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button != walk.RightButton {
			return
		}
		if item := a.treeView.ItemAt(x, y); item != nil {
			_ = a.treeView.SetCurrentItem(item)
		}
		a.updateActions()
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
	if a.btnSessionSettings != nil {
		a.btnSessionSettings.SetText(i18n.T("session.settings"))
	}
	if a.btnSessionFiles != nil {
		a.btnSessionFiles.SetText(i18n.T("session.files"))
	}
	if a.btnCancelXfer != nil {
		a.btnCancelXfer.SetText(i18n.T("session.cancelXfer"))
	}
	if a.btnSessionDisconnect != nil {
		a.btnSessionDisconnect.SetText(i18n.T("session.disconnect"))
	}
	if a.btnBarHide != nil {
		_ = a.btnBarHide.SetToolTipText(i18n.T("session.toolbar.hide"))
	}
	if a.btnToolbarShow != nil {
		a.btnToolbarShow.SetText(i18n.T("session.toolbar.show"))
		_ = a.btnToolbarShow.SetToolTipText(i18n.T("session.toolbar.show"))
	}
	if a.tree != nil {
		a.tree.resetText()
	}
	a.refreshTree()
	if a.remote != nil {
		a.remote.setPlaceholder(a.placeholderText())
	}
	if !a.sess.IsActive() {
		a.setStatus(i18n.T("app.listening",
			"port", fmt.Sprint(a.settings.ListenPort),
			"dataPort", fmt.Sprint(a.settings.DataPort)))
	}
	a.updateActions()
}

// placeholderText 无画面时的提示文字：连接中显示目标地址，否则显示未连接提示。
func (a *App) placeholderText() string {
	a.connMu.Lock()
	connecting := a.connecting
	ip := a.curDev.IP
	a.connMu.Unlock()
	if connecting {
		return i18n.T("status.connecting", "ip", ip)
	}
	return i18n.T("viewer.placeholder")
}

// buildChrome 在窗口显示后装配按钮条。
func (a *App) buildChrome() {
	a.mw.ToolBar().SetVisible(false)
	a.buildButtonBar()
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
	}
	for _, op := range ops {
		btn, err := newFlatButtonIconSized(a.bar, i18n.T(op.key), op.icon, op.primary, 108, 32, op.fn)
		if err != nil {
			continue
		}
		a.tbButtons = append(a.tbButtons, tbButton{btn: btn, act: op.act, key: op.key})
	}
	if btn, err := newFlatIconButton(a.bar, "settings", 32, 32, i18n.T("tb.settings"), a.openSettings); err == nil {
		a.settingsBtn = btn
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

// startHealth 每秒评估画面与网络质量，显示在状态栏右侧。
func (a *App) startHealth() {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if a.closing.Load() {
				return
			}
			if !a.sess.IsActive() {
				continue
			}
			text := ""
			if last := a.lastFrame.Load(); last > 0 && time.Since(time.Unix(0, last)) > 3*time.Second {
				text = i18n.T("status.stalled")
			} else {
				a.detailMu.Lock()
				d := a.details
				a.detailMu.Unlock()
				text = qualityText(d)
			}
			t := text
			a.ui(func() {
				if a.quality != nil {
					_ = a.quality.SetText(t)
				}
				if a.sessQuality != nil {
					_ = a.sessQuality.SetText(t)
				}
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
			if a.sess.IsActive() {
				_ = c.Close()
				continue
			}
			// 常驻 agent 会持续重试；主控端未发起连接时直接拒绝，避免误建会话。
			a.connMu.Lock()
			connecting := a.connecting
			a.connMu.Unlock()
			if !connecting {
				_ = c.Close()
				continue
			}
			go func(conn proto.FrameConn) {
				_ = a.sess.Handle(conn)
			}(c)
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

// pushLocalClipboard 读取本机剪贴板并发给受控端。
// 命中的格式若已关闭同步则整条跳过，避免把文件名、URL 等次要格式当作用户意图。
func (a *App) pushLocalClipboard() {
	hasFiles, hasImage, hasText := clipboard.Formats()
	switch {
	case hasFiles:
		if !a.settings.ClipFilesEnabled || !a.fileClipboardSupported() {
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
		a.enqueueClip(func() { a.pushClipboardFiles(paths) })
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
		if a.sess.IsActive() {
			a.sess.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipImage, Payload: png})
		}
	case hasText:
		if !a.settings.ClipTextEnabled {
			return
		}
		text, ok := clipboard.ReadText()
		if !ok || !a.sess.IsActive() {
			return
		}
		if text == "" {
			a.sess.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipEmpty})
			return
		}
		a.sess.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipText, Payload: []byte(text)})
	default:
		// 只有剪贴板确实为空时才同步清空目标机；含不支持格式时保持对端内容不变。
		if clipboard.Empty() && a.sess.IsActive() {
			a.sess.Send(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipEmpty})
		}
	}
}

// pushClipboardFiles 把本机复制的文件传到目标机剪贴板暂存目录，由 agent 写入剪贴板。
func (a *App) pushClipboardFiles(paths []string) {
	if !a.sess.IsActive() {
		return
	}
	a.setXferBusy(true)
	defer a.setXferBusy(false)
	a.statusf("status.clipSyncing", "n", fmt.Sprint(len(paths)))
	if _, err := a.files.PushClipboard(paths, nil); err != nil {
		a.statusf("status.clipFailed", "err", err.Error())
		return
	}
	a.statusf("status.clipDone")
}

// pullClipboardFiles 把目标机复制的文件拉到本地暂存目录，并写入本机剪贴板。
func (a *App) pullClipboardFiles(offer proto.ClipFiles) {
	if !a.sess.IsActive() || len(offer.Files) == 0 {
		return
	}
	if offer.Total > clipboard.MaxFileBytes || len(offer.Files) > clipboard.MaxFiles {
		a.statusf("status.clipTooLarge", "limit", filectl.HumanBytes(clipboard.MaxFileBytes))
		return
	}
	a.setXferBusy(true)
	defer a.setXferBusy(false)
	a.statusf("status.clipSyncing", "n", fmt.Sprint(len(offer.Files)))
	paths, err := a.files.PullClipboard(offer, nil)
	if err != nil {
		a.statusf("status.clipFailed", "err", err.Error())
		return
	}
	if err := clipboard.WriteFiles(paths); err != nil {
		a.statusf("status.clipFailed", "err", err.Error())
		return
	}
	a.clip.Mark()
	a.statusf("status.clipDoneLocal")
}

// dropUpload 把拖入会话窗口的文件/目录上传到目标机桌面。
func (a *App) dropUpload(paths []string) {
	if len(paths) == 0 {
		return
	}
	if !a.sess.IsActive() {
		a.statusf("connect.noSelection")
		return
	}
	if !a.fileClipboardSupported() {
		a.statusf("status.agentOld")
		return
	}
	go func() {
		a.setXferBusy(true)
		defer a.setXferBusy(false)
		n := fmt.Sprint(len(paths))
		a.statusf("status.dropUploading", "n", n, "percent", "0")
		_, err := a.files.DropUpload(paths, func(p filectl.Progress) {
			a.statusf("status.dropUploading", "n", n, "percent", fmt.Sprintf("%.0f", p.Percent))
		})
		if err != nil {
			a.statusf("status.dropFailed", "err", err.Error())
			return
		}
		a.statusf("status.dropDone")
	}()
}

// fileClipboardSupported 目标机 agent 是否支持文件剪贴板与拖拽上传。
func (a *App) fileClipboardSupported() bool {
	a.detailMu.Lock()
	agent := a.details.Agent
	a.detailMu.Unlock()
	return proto.SupportFileClipboard(agent)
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

// setXferBusy 控制会话工具条上“取消传输”按钮的显示。
func (a *App) setXferBusy(busy bool) {
	a.xferBusy.Store(busy)
	a.ui(func() {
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
	if a.files != nil {
		a.files.Close()
	}
	if a.sess != nil {
		a.sess.Disconnect()
	}
	if a.audio != nil {
		a.audio.Close()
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

// ui 把 fn 投递到 UI 线程执行。
func (a *App) ui(fn func()) {
	if a.mw == nil {
		fn()
		return
	}
	a.mw.Synchronize(fn)
}

func (a *App) setStatus(s string) {
	if a.status != nil {
		_ = a.status.SetText(s)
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

// syncSessionControls 会话建立后下发一次画质与声音设置（仅执行一次）。
func (a *App) syncSessionControls() {
	a.connMu.Lock()
	if a.sessSynced {
		a.connMu.Unlock()
		return
	}
	a.sessSynced = true
	a.connMu.Unlock()

	a.qualityIdx = qualityModeIndex(a.settings.QualityMode)
	a.audioOn = a.settings.AudioEnabled
	a.sess.SetRemoteQuality(a.settings.EffectiveQuality())
	a.sess.SetRemoteAudio(a.audioOn)
	a.sess.SetRemoteFPS(a.settings.FPS)
	a.sess.SetRemoteResolution(store.ResolutionSize(a.settings.Resolution))
	a.refreshSessionBar()
}

// openSessionSettings 会话内设置：分辨率 / 视频质量 / 采集帧率 / 视频偏好。
// 修改立即下发到当前会话，并保存为后续会话默认值。
func (a *App) openSessionSettings() {
	if !a.sess.IsActive() {
		return
	}
	out, ok := showSessionSettings(a.sessWin, a.settings)
	if !ok {
		return
	}
	a.settings = out
	a.qualityIdx = qualityModeIndex(a.settings.QualityMode)
	a.sess.SetRemoteQuality(a.settings.EffectiveQuality())
	a.sess.SetRemoteFPS(a.settings.FPS)
	a.sess.SetRemoteResolution(store.ResolutionSize(a.settings.Resolution))
	if err := store.SaveSettings(a.settings); err != nil {
		log.Printf("保存会话设置失败: %v", err)
	}
	a.refreshSessionBar()
}

// cycleQuality 在清晰优先/均衡/流畅之间循环，立即通知受控端并持久化。
func (a *App) cycleQuality() {
	if !a.sess.IsActive() {
		return
	}
	a.qualityIdx = (a.qualityIdx + 1) % len(qualityModes)
	a.settings.QualityMode = qualityModes[a.qualityIdx]
	a.sess.SetRemoteQuality(a.settings.EffectiveQuality())
	if err := store.SaveSettings(a.settings); err != nil {
		log.Printf("保存画质设置失败: %v", err)
	}
	a.refreshSessionBar()
}

// toggleAudio 开关受控端声音转发，下一次连接沿用该选择。
func (a *App) toggleAudio() {
	if !a.sess.IsActive() {
		return
	}
	a.audioOn = !a.audioOn
	a.settings.AudioEnabled = a.audioOn
	a.sess.SetRemoteAudio(a.audioOn)
	if err := store.SaveSettings(a.settings); err != nil {
		log.Printf("保存声音设置失败: %v", err)
	}
	a.refreshSessionBar()
}

// refreshSessionBar 刷新会话工具条文字与可用状态。
func (a *App) refreshSessionBar() {
	if a.btnQuality == nil {
		return
	}
	idx := a.qualityIdx
	if idx < 0 || idx >= len(qualityModes) {
		idx = 1
	}
	a.btnQuality.SetText(i18n.T("session.quality",
		"mode", i18n.T("settings.quality."+qualityModes[idx])))
	if a.audioOn {
		a.btnAudio.SetText(i18n.T("session.audio.on"))
	} else {
		a.btnAudio.SetText(i18n.T("session.audio.off"))
	}
	active := a.sess.IsActive()
	a.btnQuality.SetActive(active)
	a.btnAudio.SetActive(active)
	a.btnSessionSettings.SetActive(active)
	a.btnSessionFiles.SetActive(active)
	if a.btnCancelXfer != nil {
		a.btnCancelXfer.SetActive(active)
	}
	a.btnSessionDisconnect.SetActive(active)
}

// cancelTransfer 中止当前拖拽上传/剪贴板同步。
func (a *App) cancelTransfer() {
	if a.files != nil {
		a.files.CancelTransfer()
	}
}

func (a *App) updateActions() {
	active := a.sess.IsActive()
	dev := a.currentDevice()
	group := a.currentGroup()

	a.connMu.Lock()
	connecting := a.connecting
	a.connMu.Unlock()

	if a.actConnect != nil {
		a.actConnect.SetEnabled(dev != nil && !active && !connecting)
	}
	if a.actDisconnect != nil {
		a.actDisconnect.SetEnabled(active || connecting)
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
	for _, b := range a.tbButtons {
		if b.act != nil {
			b.btn.SetActive(b.act.Enabled())
		}
	}
	a.refreshSessionBar()
}

// markConnected 首次收到会话统计时标记设备已连接。
func (a *App) markConnected() {
	a.reconnect.Store(0)
	a.connMu.Lock()
	if a.connMarked || a.curDev.ID == "" {
		a.connMu.Unlock()
		return
	}
	a.connMarked = true
	dev := a.curDev
	a.connMu.Unlock()

	a.devices.MarkConnected(dev.ID)
	a.ui(func() {
		a.refreshTree()
		a.updateActions()
		a.showSessionWindow()
		a.closeManualDialog()
	})
	// 每次连上都让受控端确认一次远程登录策略（幂等）：
	// 空密码网络登录、远程 UAC 令牌过滤、管理共享与文件共享防火墙。
	a.ui(func() { a.setStatus(i18n.T("status.prepareRunning")) })
	a.sess.RequestSysPrep()
}

// onSysPrep 受控端完成远程登录设置后回调（会话读取线程）。
// 成功后记录目标机账号并置 Prepared，下次连接直接走自动推送。
func (a *App) onSysPrep(r proto.SysPrepResult) {
	log.Printf("目标机设置结果: %s\\%s 管理员=%v 空密码=%v 成功=%v 失败=%v",
		r.Computer, r.User, r.Admin, r.EmptyPassword, r.Applied, r.Errors)

	a.connMu.Lock()
	dev := a.curDev
	pass := a.curPass
	a.connMu.Unlock()
	if dev.ID == "" {
		return
	}

	updated := dev
	passwordChanged := false
	changed := false
	recorded := false
	if len(r.Errors) == 0 {
		updated.Prepared = true
		changed = true
	}
	// 受控端报告的交互登录账号可直接用于下次自动推送：
	// 未记录账号、账号一致，或该账号为空密码时写入设备记录。
	if r.User != "" && r.Admin {
		name := r.User
		if r.Computer != "" {
			name = r.Computer + `\` + r.User
		}
		if dev.AdminUser == "" || strings.EqualFold(dev.AdminUser, name) || r.EmptyPassword {
			updated.AdminUser = name
			updated.SaveCredential = true
			changed = true
			recorded = true
			if r.EmptyPassword {
				updated.EmptyPassword = true
				updated.PasswordEnc = ""
				passwordChanged = true
				pass = ""
			}
		}
	}
	if changed {
		if err := a.devices.UpdateDevice(updated, pass, passwordChanged); err != nil {
			log.Printf("保存目标机远程登录信息失败: %v", err)
		} else {
			a.connMu.Lock()
			if a.curDev.ID == updated.ID {
				a.curDev = updated
				if passwordChanged {
					a.curPass = pass
				}
			}
			a.connMu.Unlock()
			a.ui(func() { a.refreshTree() })
		}
	}

	userLabel := r.User
	if r.Computer != "" && r.User != "" {
		userLabel = r.Computer + `\` + r.User
	}
	a.ui(func() {
		switch {
		case len(r.Errors) > 0:
			a.setStatus(i18n.T("status.prepareFail", "err", strings.Join(r.Errors, "；")))
		case !r.Admin:
			a.setStatus(i18n.T("status.prepareNoAdmin", "user", userLabel))
		case recorded:
			a.setStatus(i18n.T("status.prepared",
				"items", strings.Join(r.Applied, "、"), "user", userLabel))
		default:
			a.setStatus(i18n.T("status.preparedPlain",
				"items", strings.Join(r.Applied, "、")))
		}
	})
}

func (a *App) onSessionEnd(d session.Details, err error) {
	userEnded := a.userEnded.Load()
	a.connMu.Lock()
	dev := a.curDev
	user, pass := a.curUser, a.curPass
	agents := a.curAgents
	a.curAgents = nil
	a.curDev = devmgr.Device{}
	a.curUser, a.curPass = "", ""
	a.connecting = false
	a.connMarked = false
	a.sessSynced = false
	a.connMu.Unlock()

	if a.audio != nil {
		a.audio.Close()
	}
	// 会话结束删除本机剪贴板暂存文件，避免长期残留。
	xfer.CleanupStaging(0)

	if dev.ID != "" {
		a.devices.SetStatus(dev.ID, devmgr.StatusUnknown)
	}

	reason := reasonOf(err)
	log.Printf("会话结束（%s）：%v", reason, err)
	rec := history.Record{
		DeviceID:    dev.ID,
		Name:        d.Hostname,
		Hostname:    d.Hostname,
		IP:          hostOnly(d.RemoteAddr),
		Protocol:    d.Protocol,
		OS:          d.OS,
		Agent:       d.Agent,
		StartedAt:   d.Started,
		EndedAt:     time.Now(),
		DurationSec: d.Duration.Seconds(),
		AvgFPS:      d.AvgFPS,
		AvgKBps:     d.AvgKBps,
		TotalBytes:  d.Bytes,
		Reason:      reason,
	}
	_ = history.Append(rec, 500)

	// 异常断开且已保存密码时自动重连，最多两次；用户主动断开不重连。
	retry := !userEnded && !a.closing.Load() && err != nil && pass != "" && dev.ID != "" &&
		!a.sess.IsActive() && a.reconnect.Load() < 2

	a.ui(func() {
		a.setStatus(i18n.T("status.sessionEnd", "reason", reason))
		a.xferBusy.Store(false)
		if a.btnCancelXfer != nil {
			a.btnCancelXfer.SetVisible(false)
		}
		a.info.SetText("")
		if a.quality != nil {
			_ = a.quality.SetText("")
		}
		if a.sessInfo != nil {
			a.sessInfo.SetText("")
		}
		if a.sessQuality != nil {
			_ = a.sessQuality.SetText("")
		}
		if a.remote != nil {
			a.remote.reset()
			if retry {
				a.remote.setPlaceholder(i18n.T("status.connecting", "ip", dev.IP))
			} else {
				a.remote.setPlaceholder(a.placeholderText())
			}
		}
		if !retry {
			a.hideSessionWindow()
		}
		a.refreshTree()
		a.updateActions()
	})

	if retry {
		attempt := a.reconnect.Add(1)
		a.ui(func() {
			a.setStatus(i18n.T("status.reconnecting", "sec", "3", "n", fmt.Sprint(attempt)))
		})
		time.AfterFunc(3*time.Second, func() {
			if a.closing.Load() || a.userEnded.Load() || a.sess.IsActive() {
				return
			}
			a.startConnect(dev, user, pass)
		})
		return
	}

	if a.settings.AutoCleanup && len(agents) > 0 && dev.ID != "" {
		go deploy.Cleanup(deploy.Target{IP: dev.IP, User: user, Password: pass}, agents)
	}
}

func (a *App) connectSelected() {
	if a.sess.IsActive() {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("connect.busy"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	a.connMu.Lock()
	connecting := a.connecting
	a.connMu.Unlock()
	if connecting {
		return
	}

	dev := a.currentDevice()
	if dev == nil {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("connect.noSelection"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	target := *dev

	pass, err := a.devices.Credential(target)
	if err != nil {
		pass = ""
	}
	user := target.AdminUser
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
	a.userEnded.Store(false)
	a.reconnect.Store(0)
	a.startConnect(target, user, pass)
}

func (a *App) startConnect(dev devmgr.Device, user, pass string) {
	agentDir, err := exeDir()
	if err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	if _, err := deploy.FindAgents(agentDir); err != nil {
		walk.MsgBox(a.mw, i18n.T("connect.manual.title"), i18n.T("connect.noAgent"), walk.MsgBoxIconWarning|walk.MsgBoxOK)
		return
	}

	sessPass := a.settings.PairKey
	if sessPass == "" {
		sessPass = randomPassword()
	}
	a.sess.Password = sessPass

	a.connMu.Lock()
	a.curDev = dev
	a.curUser = user
	a.curPass = pass
	a.connecting = true
	a.connMarked = false
	a.sessSynced = false
	a.curAgents = nil
	a.connMu.Unlock()
	a.manualConn.Store(false)

	a.setStatus(i18n.T("status.deploying", "ip", dev.IP))
	if a.remote != nil {
		a.remote.setPlaceholder(a.placeholderText())
	}
	a.showSessionWindow()
	a.updateActions()

	localIP := deploy.LocalIPFor(dev.IP)
	if localIP == "" {
		localIP = deploy.LocalIPv4()
	}
	viewerAddr := net.JoinHostPort(localIP, fmt.Sprint(a.settings.ListenPort))
	if a.share != nil {
		a.share.SetSession(viewerAddr, sessPass, a.settings.Transport, a.settings.FPS, a.settings.EffectiveQuality())
	}

	opts := deploy.Options{
		LocalIP:  localIP,
		Port:     a.settings.ListenPort,
		Password: sessPass,
		FPS:      a.settings.FPS,
		Quality:  a.settings.EffectiveQuality(),
		Mode:     a.settings.Transport,
		AgentDir: agentDir,
	}

	go func() {
		manual := false
		var res deploy.Result
		var pushErr error
		for attempt := 0; ; attempt++ {
			res, pushErr = deploy.Push(deploy.Target{IP: dev.IP, User: user, Password: pass}, opts)
			if pushErr == nil {
				break
			}
			// 凭据/账户策略问题先让用户改凭据重试，不要直接掉到“手动运行 agent”。
			var ae *deploy.AuthError
			if !errors.As(pushErr, &ae) || (ae.Code != 1326 && ae.Code != 1327) ||
				attempt >= 2 || a.closing.Load() {
				break
			}
			var u, p string
			var ok bool
			a.mw.Synchronize(func() {
				walk.MsgBox(a.mw, i18n.T("connect.credentials.title", "ip", dev.IP),
					pushErr.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
				u, p, ok = showCredentials(a.mw, dev.IP, user)
			})
			if !ok {
				break
			}
			user, pass = u, p
			a.connMu.Lock()
			a.curUser = user
			a.curPass = pass
			a.connMu.Unlock()
			if dev.SaveCredential {
				saved := dev
				saved.AdminUser = user
				if serr := a.devices.UpdateDevice(saved, pass, true); serr != nil {
					log.Printf("保存目标机凭据失败: %v", serr)
				} else {
					a.ui(func() { a.refreshTree() })
				}
			}
		}
		if pushErr != nil {
			manual = true
			a.manualConn.Store(true)
			a.ui(func() {
				a.showManual(dev, pushErr)
			})
		} else {
			a.connMu.Lock()
			a.curAgents = res.Agents
			a.connMu.Unlock()
			if len(res.Notes) > 0 {
				notes := strings.Join(res.Notes, "；")
				a.ui(func() { a.setStatus(i18n.T("status.policyFixed", "items", notes)) })
			}
		}

		if manual {
			// 手动运行需要目标机先下载/拷贝 agent，不设固定超时，由“断开”取消。
			for !a.sess.IsActive() && !a.closing.Load() {
				a.connMu.Lock()
				still := a.connecting
				a.connMu.Unlock()
				if !still {
					return
				}
				time.Sleep(300 * time.Millisecond)
			}
			return
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if a.sess.IsActive() {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		if !a.sess.IsActive() {
			a.ui(func() {
				a.setStatus(i18n.T("connect.timeout"))
				a.connMu.Lock()
				a.connecting = false
				a.connMu.Unlock()
				a.updateActions()
			})
		}
	}()
}

// showManual 自动推送失败时的兜底：只给出内网下载地址（agent.exe 已内置
// 本次会话参数，目标机下载后双击即自动连接），不再要求用户输入命令行。
func (a *App) showManual(dev devmgr.Device, cause error) {
	url := ""
	if a.share != nil {
		if _, err := a.share.Ensure(); err == nil {
			ip := deploy.LocalIPFor(dev.IP)
			if ip == "" {
				ip = deploy.LocalIPv4()
			}
			if ip != "" {
				url = a.share.URL(ip)
			}
		}
	}
	if url == "" {
		text := i18n.T("connect.manual.text", "err", cause.Error())
		walk.MsgBox(a.mw, i18n.T("connect.manual.title"), text, walk.MsgBoxIconWarning|walk.MsgBoxOK)
	} else {
		var owner walk.Form = a.mw
		if a.sessWin != nil && a.sessWin.Visible() {
			owner = a.sessWin
		}
		showManualDialog(a, owner, cause.Error(), url)
	}
	a.setStatus(i18n.T("status.waitingAgentManual", "ip", dev.IP))
}

func (a *App) disconnect() {
	a.userEnded.Store(true)
	a.connMu.Lock()
	connecting := a.connecting
	a.connMu.Unlock()
	if connecting {
		a.connMu.Lock()
		a.connecting = false
		a.connMu.Unlock()
	}
	a.sess.Disconnect()
	a.hideSessionWindow()
	a.updateActions()
}

func (a *App) addDevice() {
	var groupID string
	if g := a.currentGroup(); g != nil {
		groupID = g.ID
	}
	dev := devmgr.Device{GroupID: groupID, SaveCredential: a.settings.SaveCredential}
	out, pass, _, ok := showDeviceDialog(a.mw, a.devices.Snapshot(), dev, true)
	if !ok {
		return
	}
	if _, err := a.devices.AddDevice(out, pass); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	a.refreshTree()
}

func (a *App) editDevice() {
	dev := a.currentDevice()
	if dev == nil {
		return
	}
	out, pass, changed, ok := showDeviceDialog(a.mw, a.devices.Snapshot(), *dev, false)
	if !ok {
		return
	}
	if err := a.devices.UpdateDevice(out, pass, changed); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
		return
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

// importDevices 从 JSON 文件导入设备与分组（不含保存的密码）。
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
	st, err := a.devices.ImportFrom(dlg.FilePath)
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
		Filter:      i18n.T("devices.filter"),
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
	probeChanged := out.ProbeIntervalSec != a.settings.ProbeIntervalSec
	a.settings = out
	if err := store.SaveSettings(out); err != nil {
		walk.MsgBox(a.mw, i18n.T("common.error"), err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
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
}

func (a *App) openFiles() {
	if !a.sess.IsActive() {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("files.notConnected"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	a.detailMu.Lock()
	name := a.details.Hostname
	a.detailMu.Unlock()
	if name == "" {
		if dev := a.currentDevice(); dev != nil {
			name = dev.Name
		}
	}
	// 文件面板挂在会话窗口上，避免被远程画面窗口遮挡。
	var owner walk.Form = a.mw
	if a.sessWin != nil && a.sessWin.Visible() {
		owner = a.sessWin
	}
	showFiles(owner, a.sess, a.files, name, a.settings.FPS)
}

func (a *App) openDetails() {
	a.detailMu.Lock()
	d := a.details
	a.detailMu.Unlock()
	if d.Started.IsZero() {
		walk.MsgBox(a.mw, i18n.T("common.info"), i18n.T("connect.noSelection"), walk.MsgBoxIconInformation|walk.MsgBoxOK)
		return
	}
	showDetails(a.mw, func() session.Details {
		a.detailMu.Lock()
		defer a.detailMu.Unlock()
		return a.details
	})
}

func (a *App) openHistory() {
	showHistory(a.mw)
}

func (a *App) about() {
	walk.MsgBox(a.mw, i18n.T("about.title"), i18n.T("about.text", "version", Version), walk.MsgBoxIconInformation|walk.MsgBoxOK)
}

func exeDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}

func randomPassword() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// infoLink 把底部摘要包成 SysLink 链接；SysLink 文本是标记，需转义元字符。
func infoLink(text string) string {
	if text == "" {
		return ""
	}
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return `<a href="details">` + r.Replace(text) + `</a>`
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

// ---- 输入转发 ----

const (
	btnLeft   = 0
	btnRight  = 1
	btnMiddle = 2
)

func (a *App) sendMouseMove(x, y int) {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint16(buf[0:2], uint16(x))
	binary.BigEndian.PutUint16(buf[2:4], uint16(y))
	a.sess.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseMove, Payload: buf})
}

func (a *App) sendMouseButton(x, y, button int, down bool) {
	buf := make([]byte, 6)
	buf[0] = byte(button)
	if down {
		buf[1] = 1
	}
	binary.BigEndian.PutUint16(buf[2:4], uint16(x))
	binary.BigEndian.PutUint16(buf[4:6], uint16(y))
	a.sess.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseButton, Payload: buf})
}

func (a *App) sendMouseWheel(x, y, delta int) {
	buf := make([]byte, 6)
	binary.BigEndian.PutUint16(buf[0:2], uint16(int16(delta)))
	binary.BigEndian.PutUint16(buf[2:4], uint16(x))
	binary.BigEndian.PutUint16(buf[4:6], uint16(y))
	a.sess.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseWheel, Payload: buf})
}

func (a *App) sendKey(vk uint32, down bool) {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint16(buf[0:2], uint16(vk))
	if down {
		buf[2] = 1
	}
	if extendedKey(vk) {
		buf[3] = 1
	}
	a.sess.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputKey, Payload: buf})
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
