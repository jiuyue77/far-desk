//go:build windows

package ui

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/agent"
	"fardesk/internal/audio"
	"fardesk/internal/audit"
	"fardesk/internal/clipboard"
	"fardesk/internal/deploy"
	"fardesk/internal/devmgr"
	"fardesk/internal/filectl"
	"fardesk/internal/history"
	"fardesk/internal/i18n"
	"fardesk/internal/proto"
	"fardesk/internal/session"
	"fardesk/internal/store"
	"fardesk/internal/xfer"
)

// sessionView 一个远程会话：连接参数、协议会话、文件面板、音频与该会话的画面控件。
// 多会话并行时每个会话各持一份，App 只保留全局面板与当前会话指针。
type sessionView struct {
	app *App

	dev        devmgr.Device
	user, pass string
	// sessPass 本次会话的临时连接密码：推送/下载的 agent 使用，常驻 agent 仍用固定配对密码
	sessPass string
	// shareKey 会话下载参数标识：多会话并行时下载地址用它区分各自的配置
	shareKey string
	agents   []string
	// remoteDir 本次推送实际使用的目标机目录（安装目录可配置/回退后以推送结果为准）
	remoteDir string

	permMu sync.Mutex
	perm   uint32

	viewer *session.Viewer
	files  *filectl.Client
	audio  *audio.Player

	// reservations 会话级目标路径预留：2 路并发下载同名文件时后一路自动改名。
	reservations *xfer.Reservations

	// fileSinks 文件通道消息的多个接收者：文件面板的两个并发通道各用一个客户端。
	sinkMu    sync.Mutex
	fileSinks []*filectl.Client

	video  *walk.Composite
	remote *remoteView

	tabBtn   *flatButton
	tabClose *flatButton
	// tabHovered 光标位于标签范围内；非活动标签据此临时显示关闭按钮。
	tabHovered bool
	// tabHoverGen 失效旧的悬停检测链，避免多次进入标签时叠加定时器。
	tabHoverGen atomic.Uint64

	manualDlg *walk.Dialog
	// promptShown 本次连接是否已弹过下载提示；只在 UI 线程读写
	promptShown bool

	detailsMu sync.Mutex
	details   session.Details

	displaysMu sync.Mutex
	displays   proto.Displays

	connMu     sync.Mutex
	connecting bool
	connMarked bool
	synced     bool

	lastFrame  atomic.Int64
	userEnded  atomic.Bool
	restarting atomic.Bool
	reconnect  atomic.Int32
	xferBusy   atomic.Bool

	// 录制：recActive 供 UI 查询，recFrame 保存最新一帧供采样协程编码。
	recMu     sync.Mutex
	recStop   chan struct{}
	recDone   chan struct{}
	recActive atomic.Bool
	recFrame  atomic.Pointer[image.RGBA]

	// privacyOn 目标机隐私屏是否开启（目标机本地屏幕已遮罩）
	privacyOn atomic.Bool
	// audioOn 本会话是否转发受控端声音；初值取自设置里的默认开关，会话内切换互不影响
	audioOn atomic.Bool
}

func (s *sessionView) sessionPasswordLocked() string {
	if s.sessPass == "" {
		s.sessPass = randomPassword()
	}
	return s.sessPass
}

// newSessionView 创建会话对象与协议会话，画面控件在 createUI 时挂到会话窗口。
func newSessionView(app *App, dev devmgr.Device) *sessionView {
	s := &sessionView{app: app, dev: dev, perm: app.settings.PermMask & proto.PermAll}
	s.audioOn.Store(app.settings.AudioEnabled)
	s.viewer = &session.Viewer{
		Hub:   app.dataHub,
		Inbox: make(chan *proto.Frame, 256),
		OnStatus: func(text string) {
			if s.isActive() {
				app.ui(func() { app.setStatus(text) })
			}
		},
		OnFrame: func(img *image.RGBA) {
			s.lastFrame.Store(time.Now().UnixNano())
			if s.remote != nil {
				s.remote.setImage(img)
			}
			if s.recActive.Load() {
				s.recFrame.Store(img)
			}
		},
		OnCursor: func(x, y int, visible bool) {
			if s.remote != nil {
				s.remote.setCursor(x, y, visible)
			}
		},
		OnClipboard: func(text string) {
			if !s.isActive() || !s.hasPerm(proto.PermClipboard) || !app.settings.ClipTextEnabled {
				return
			}
			var err error
			if text == "" {
				err = clipboard.Clear()
			} else {
				err = clipboard.WriteText(text)
			}
			if err == nil {
				app.clip.Mark()
			}
		},
		OnClipImage: func(png []byte) {
			if !s.isActive() || !s.hasPerm(proto.PermClipboard) ||
				!app.settings.ClipImageEnabled || len(png) > clipboard.MaxImageBytes {
				return
			}
			if err := clipboard.WriteImage(png); err == nil {
				app.clip.Mark()
			}
		},
		OnClipFiles: func(offer proto.ClipFiles) {
			if !s.isActive() || !s.hasPerm(proto.PermFiles) || !app.settings.ClipFilesEnabled {
				return
			}
			app.enqueueClip(func() { s.pullClipboardFiles(offer) })
		},
		OnClipEmpty: func() {
			if !s.isActive() || !s.hasPerm(proto.PermClipboard) {
				return
			}
			if err := clipboard.Clear(); err == nil {
				app.clip.Mark()
			}
		},
		OnDetails: func(d session.Details) {
			s.detailsMu.Lock()
			wasIdle := s.details.Started.IsZero()
			s.details = d
			s.detailsMu.Unlock()
			s.markConnected()
			if wasIdle && !d.Started.IsZero() {
				app.notifyT(notifySuccess, "toast.title.session", "session.connectedToast", "name", s.name())
			}
			app.ui(func() {
				s.updateTab()
				if s.isActive() {
					app.updateSessionInfo()
					app.refreshDisplaySelect(s)
				}
			})
		},
		OnAudioFormat: func(rate, channels, bits int) {
			if s.audio == nil {
				return
			}
			if err := s.audio.Start(audio.Format{Rate: rate, Channels: channels, Bits: bits}); err != nil {
				log.Printf("音频播放初始化失败: %v", err)
				s.viewer.SetRemoteAudio(false)
				msg := i18n.T("status.audioError", "err", err.Error())
				app.ui(func() {
					if !s.isActive() {
						return
					}
					s.audioOn.Store(false)
					app.refreshSessionBar()
					app.setStatus(msg)
				})
			}
		},
		OnAudioPCM: func(pcm []byte) {
			if s.audio != nil && s.isActive() {
				s.audio.Write(pcm)
			}
		},
		OnEnd: func(d session.Details, err error) {
			s.onEnd(d, err)
		},
		OnSysPrep: func(r proto.SysPrepResult) {
			s.onSysPrep(r)
		},
		OnDisplays: func(d proto.Displays) {
			s.displaysMu.Lock()
			s.displays = d
			s.displaysMu.Unlock()
			app.ui(func() {
				if s.isActive() {
					app.refreshDisplaySelect(s)
				}
			})
		},
		OnPrivacyResult: func(r proto.PrivacyResult) {
			// 成功时以目标机实际状态为准；失败时回退按钮，避免显示「已开启」的假象。
			s.privacyOn.Store(r.OK && r.On)
			if r.OK {
				if r.On {
					s.audit("privacy", "开启隐私屏")
				} else {
					s.audit("privacy", "关闭隐私屏")
				}
			} else {
				s.audit("privacy", "隐私屏开启失败: "+r.Message)
			}
			app.ui(func() {
				app.refreshSessionBar()
				if !s.isActive() {
					return
				}
				switch {
				case !r.OK:
					app.setStatus(i18n.T("status.privacyFail", "err", r.Message))
				case r.On:
					app.setStatus(i18n.T("status.privacyOn"))
				default:
					app.setStatus(i18n.T("status.privacyOff"))
				}
			})
		},
		OnToolResult: func(r proto.ToolResponse) {
			app.ui(func() {
				if tb := app.toolbox; tb != nil && tb.s == s {
					tb.onResult(r)
				}
			})
		},
		OnEncoderInfo: func(info proto.EncoderInfo) {
			// 只在自动模式下提示回退：用户主动选 JPEG 时受控端也会回报 jpeg，属正常结果。
			if info.Codec != "jpeg" || info.Reason == "" || app.settings.EncoderMode != "auto" {
				return
			}
			msg := i18n.T("status.encoderFallback", "reason", info.Reason)
			app.ui(func() {
				if s.isActive() {
					app.setStatus(msg)
				}
			})
		},
	}
	s.files = filectl.New(s.viewer)
	s.reservations = xfer.NewReservations()
	s.files.SetReservations(s.reservations)
	s.viewer.OnFile = s.onFileFrame
	s.fileSinks = append(s.fileSinks, s.files)
	s.audio = audio.NewPlayer()
	return s
}

// onFileFrame 把文件通道消息分发给所有文件客户端；各客户端按传输 ID 过滤自己的响应。
func (s *sessionView) onFileFrame(typ uint8, payload []byte) {
	s.sinkMu.Lock()
	sinks := append([]*filectl.Client(nil), s.fileSinks...)
	s.sinkMu.Unlock()
	for _, c := range sinks {
		c.OnFrame(typ, payload)
	}
}

// addFileSink 注册一个文件客户端（文件面板并发传输用）。
func (s *sessionView) addFileSink(c *filectl.Client) {
	s.sinkMu.Lock()
	s.fileSinks = append(s.fileSinks, c)
	s.sinkMu.Unlock()
}

// removeFileSink 注销并关闭文件客户端。
func (s *sessionView) removeFileSink(c *filectl.Client) {
	s.sinkMu.Lock()
	for i, item := range s.fileSinks {
		if item == c {
			s.fileSinks = append(s.fileSinks[:i], s.fileSinks[i+1:]...)
			break
		}
	}
	s.sinkMu.Unlock()
	c.Close()
}

// createUI 在会话窗口的视频区创建属于该会话的画面控件。
func (s *sessionView) createUI(stage *walk.Composite) error {
	video, err := walk.NewComposite(stage)
	if err != nil {
		return err
	}
	// Walk 会把没有布局的 Composite 当成 nil 布局项交给排版线程，必须给一个空网格。
	if err := video.SetLayout(walk.NewGridLayout()); err != nil {
		return err
	}
	video.SetVisible(false)
	s.video = video
	rv, err := newRemoteView(video, s)
	if err != nil {
		return err
	}
	s.remote = rv
	rv.setPlaceholder(i18n.T("viewer.placeholder"))
	return nil
}

// sessPassword 返回本会话临时连接密码（推送/下载的 agent 使用）。
func (s *sessionView) sessPassword() string {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.sessPass
}

// shareKeyValue 返回本会话的下载参数标识（多会话并行时隔离下载配置）。
func (s *sessionView) shareKeyValue() string {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.shareKey
}

// audit 记录一条本会话的审计事件。
func (s *sessionView) audit(typ, detail string) {
	s.connMu.Lock()
	dev := s.dev
	s.connMu.Unlock()
	_ = audit.Append(audit.Event{
		Type: typ, Device: dev.Name, Hostname: dev.Hostname, IP: dev.IP, Detail: detail,
	})
}

// isActive 该会话是否为当前标签页。
func (s *sessionView) isActive() bool { return s.app.activeSession() == s }

// permSnapshot 返回本会话当前权限位。
func (s *sessionView) permSnapshot() uint32 {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	return s.perm
}

// hasPerm 判断本会话是否具备某项权限。
func (s *sessionView) hasPerm(bit uint32) bool { return s.permSnapshot()&bit != 0 }

// setPerm 运行时调整权限并下发受控端；收回声音权限时同时停止音频转发。
func (s *sessionView) setPerm(bits uint32) {
	bits &= proto.PermAll
	s.permMu.Lock()
	s.perm = bits
	s.permMu.Unlock()
	s.viewer.SetRemotePerms(bits)
	if bits&proto.PermAudio == 0 {
		s.viewer.SetRemoteAudio(false)
	}
	s.audit("permission", fmt.Sprintf("权限更新为 0x%x", bits))
	s.app.ui(func() {
		if s.isActive() {
			s.app.refreshSessionBar()
			s.app.updateSessionInfo()
		}
	})
}

// name 会话显示名：优先设备名称，其次 IP。
func (s *sessionView) name() string {
	if s.dev.Name != "" {
		return s.dev.Name
	}
	return s.dev.IP
}

// detailsSnapshot 返回最近一次连接详情。
func (s *sessionView) detailsSnapshot() session.Details {
	s.detailsMu.Lock()
	defer s.detailsMu.Unlock()
	return s.details
}

// tabLabel 标签页文字：设备名 + 当前延迟或连接状态。
func (s *sessionView) tabLabel() string {
	name := s.name()
	s.connMu.Lock()
	connecting := s.connecting
	s.connMu.Unlock()
	if connecting && !s.viewer.IsActive() {
		return name + " · " + i18n.T("session.tab.connecting")
	}
	d := s.detailsSnapshot()
	if d.Started.IsZero() {
		return name + " · " + i18n.T("session.tab.offline")
	}
	if d.RTTMS > 0 {
		return fmt.Sprintf("%s · %.0f ms", name, d.RTTMS)
	}
	return name + " · " + i18n.T("session.tab.online")
}

// updateTab 刷新标签页文字（UI 线程调用）。
func (s *sessionView) updateTab() {
	if s.tabBtn != nil {
		s.tabBtn.SetText(s.tabLabel())
	}
}

// setPlaceholder 设置画面占位文字。
func (s *sessionView) setPlaceholder(text string) {
	if s.remote != nil {
		s.remote.setPlaceholder(text)
	}
}

// connectPromptDelay 进入「等待回连」阶段后多久仍未回连就弹出下载提示。
// 注意：不计入受控端下发耗时（SMB 拷贝 + 服务创建可能超过 20 秒），
// 否则会在仍在部署时误报连接失败，诱导用户取消后产生陈旧 agent 反复回连。
const connectPromptDelay = 25 * time.Second

// startConnect 发起会话：登记连接参数、下发部署并等待 agent 回连。
func (s *sessionView) startConnect(user, pass string) {
	app := s.app
	s.connMu.Lock()
	if s.connecting || s.viewer.IsActive() {
		s.connMu.Unlock()
		return
	}
	s.connMu.Unlock()
	// 单 exe 分发：推送的就是当前程序（或内嵌的另一架构版本），无需预检本地 agent 文件。

	s.connMu.Lock()
	s.user, s.pass = user, pass
	s.sessionPasswordLocked()
	// shareKey 仅用于区分并行会话的下载参数，不承担认证作用。
	s.shareKey = xfer.NewToken()[:12]
	sessPass := s.sessPass
	shareKey := s.shareKey
	s.connecting = true
	s.connMarked = false
	s.synced = false
	s.agents = nil
	s.remoteDir = ""
	s.promptShown = false
	dev := s.dev
	s.connMu.Unlock()
	s.userEnded.Store(false)

	app.setStatus(i18n.T("status.deploying", "ip", s.dev.IP))
	s.setPlaceholder(i18n.T("status.connecting", "ip", s.dev.IP))
	app.showSessionWindow(s)
	app.updateActions()
	log.Printf("开始连接 %s（下发受控端）", s.dev.IP)

	localIP := deploy.LocalIPFor(s.dev.IP)
	if localIP == "" {
		localIP = deploy.LocalIPv4()
	}
	viewerAddr := net.JoinHostPort(localIP, fmt.Sprint(app.settings.ListenPort))
	if app.share != nil {
		app.share.SetSession(s.dev.IP, shareKey, viewerAddr, sessPass, app.settings.Transport,
			app.settings.FPS, app.settings.EffectiveQuality())
	}

	opts := deploy.Options{
		LocalIP:   localIP,
		Port:      app.settings.ListenPort,
		Password:  sessPass,
		FPS:       app.settings.FPS,
		Quality:   app.settings.EffectiveQuality(),
		Mode:      app.settings.Transport,
		RemoteDir: app.settings.InstallDir,
		Approval:  "ask",
	}
	opts.OnStage = func(stage string) {
		app.ui(func() {
			s.connMu.Lock()
			on := s.connecting
			s.connMu.Unlock()
			if on {
				app.setStatus(i18n.T("status.push."+stage, "ip", s.dev.IP))
			}
		})
	}
	if !app.settings.ApprovalRequired {
		opts.Approval = "always"
	}

	go func() {
		// 目标机已开启无人值守时优先直连：固定配对密码鉴权，无需登录、无需人工确认。
		if key := dev.ConnectKey; key != "" {
			port := dev.CtrlPort
			if port <= 0 || port > 65535 {
				port = proto.DefaultControlPort
			}
			app.ui(func() {
				s.connMu.Lock()
				still := s.connecting
				s.connMu.Unlock()
				if still {
					app.setStatus(i18n.T("status.direct", "ip", dev.IP))
				}
			})
			log.Printf("尝试直连 %s:%d（无人值守）", dev.IP, port)
			derr := agent.DirectConnect(dev.IP, port, key, viewerAddr, sessPass,
				app.settings.Transport, app.settings.FPS, app.settings.EffectiveQuality())
			if derr == nil {
				log.Printf("直连 %s 成功，等待目标机会话回连", dev.IP)
				s.waitConnectedFor(app)
				return
			}
			if app.closing.Load() {
				return
			}
			log.Printf("直连 %s 失败: %v", dev.IP, derr)
			// 配对码方式只用配对密码鉴权：没有管理员凭据时不提示输入账号，
			// 直接给出引导版下载/配对提示；有凭据才降级为「自动安装」的 SMB 推送。
			if user == "" && pass == "" {
				app.ui(func() {
					s.showDownloadPrompt(i18n.T("connect.pairFailedTitle"),
						i18n.T("connect.pairFailedText", "err", derr.Error()))
				})
				s.waitConnectedFor(app)
				return
			}
			log.Printf("直连 %s 失败，改用自动安装（SMB 推送）: %v", dev.IP, derr)
		}

		// 推送需要管理员凭据；只有配对密码（未保存管理员密码）时在这里补一次输入。
		if user == "" {
			var u, p string
			var ok bool
			app.mw.Synchronize(func() {
				u, p, ok = showCredentials(app.mw, dev.IP, user)
			})
			if !ok {
				app.ui(func() {
					if !app.closing.Load() {
						s.showManual(errors.New(i18n.T("connect.needCredential")))
					}
				})
				return
			}
			user, pass = u, p
			s.connMu.Lock()
			s.user, s.pass = user, pass
			s.connMu.Unlock()
			if dev.SaveCredential {
				saved := dev
				saved.AdminUser = user
				if serr := app.devices.UpdateDevice(saved, pass, true); serr != nil {
					log.Printf("保存目标机凭据失败: %v", serr)
				} else {
					app.ui(func() { app.refreshTree() })
				}
			}
		}

		var res deploy.Result
		var pushErr error
		for attempt := 0; ; attempt++ {
			log.Printf("下发受控端到 %s（第 %d 次）", dev.IP, attempt+1)
			res, pushErr = deploy.Push(deploy.Target{IP: dev.IP, User: user, Password: pass}, opts)
			if pushErr == nil {
				log.Printf("受控端已下发到 %s：%s", dev.IP, res.RemoteDir)
				break
			}
			log.Printf("下发受控端到 %s 失败: %v", dev.IP, pushErr)
			// 凭据/账户策略问题先让用户改凭据重试，不要直接掉到“手动运行 agent”。
			var ae *deploy.AuthError
			if !errors.As(pushErr, &ae) || (ae.Code != 1326 && ae.Code != 1327) ||
				attempt >= 2 || app.closing.Load() {
				break
			}
			var u, p string
			var ok bool
			app.mw.Synchronize(func() {
				walk.MsgBox(app.mw, i18n.T("connect.credentials.title", "ip", dev.IP),
					pushErr.Error(), walk.MsgBoxIconWarning|walk.MsgBoxOK)
				u, p, ok = showCredentials(app.mw, dev.IP, user)
			})
			if !ok {
				break
			}
			user, pass = u, p
			s.connMu.Lock()
			s.user, s.pass = user, pass
			s.connMu.Unlock()
			if dev.SaveCredential {
				saved := dev
				saved.AdminUser = user
				if serr := app.devices.UpdateDevice(saved, pass, true); serr != nil {
					log.Printf("保存目标机凭据失败: %v", serr)
				} else {
					app.ui(func() { app.refreshTree() })
				}
			}
		}
		if pushErr != nil {
			app.ui(func() {
				s.connMu.Lock()
				still := s.connecting
				s.connMu.Unlock()
				if !still {
					return
				}
				s.showManual(pushErr)
			})
		} else {
			s.connMu.Lock()
			s.agents = res.Agents
			s.remoteDir = res.RemoteDir
			s.connMu.Unlock()
			if len(res.Notes) > 0 {
				notes := strings.Join(res.Notes, "；")
				app.ui(func() { app.setStatus(i18n.T("status.policyFixed", "items", notes)) })
			}
		}

		s.waitConnectedFor(app)
	}()
}

// waitConnectedFor 等待目标机回连或用户取消。
// 期间不能把 connecting 置 false，否则迟到的 agent 会被 matchSession 当成「未知来源」拒绝。
// 兜底提示从进入本阶段开始计时：此前的下发耗时不应算作等待超时。
func (s *sessionView) waitConnectedFor(app *App) {
	deadline := time.Now().Add(connectPromptDelay)
	prompted := false
	lastSec := -1
	for !s.viewer.IsActive() && !app.closing.Load() {
		s.connMu.Lock()
		still := s.connecting
		s.connMu.Unlock()
		if !still {
			return
		}
		remaining := int(time.Until(deadline).Seconds() + 0.999)
		if remaining < 0 {
			remaining = 0
		}
		if !prompted && remaining != lastSec {
			lastSec = remaining
			sec := fmt.Sprint(remaining)
			app.ui(func() {
				if s.isActive() {
					app.setStatus(i18n.T("status.waitingAgent", "ip", s.dev.IP, "sec", sec))
				}
			})
		}
		if !prompted && remaining == 0 {
			prompted = true
			app.ui(func() {
				s.showDownloadPrompt(i18n.T("connect.manual.timeoutTitle"),
					i18n.T("connect.manual.timeoutText"))
			})
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// showManual 推送失败时的兜底提示（UI 线程调用）。
func (s *sessionView) showManual(cause error) {
	s.showDownloadPrompt(i18n.T("connect.manual.title"),
		i18n.T("connect.manual.text", "err", cause.Error()))
}

// showDownloadPrompt 显示内网下载兜底窗口；已连接、已取消或本次已提示过时跳过。
// 只在 UI 线程调用。
func (s *sessionView) showDownloadPrompt(title, message string) {
	app := s.app
	s.connMu.Lock()
	connecting := s.connecting
	s.connMu.Unlock()
	if !connecting || s.userEnded.Load() || s.viewer.IsActive() || s.promptShown {
		return
	}
	s.promptShown = true
	url := s.manualURL()
	if url == "" {
		walk.MsgBox(app.mw, title, message, walk.MsgBoxIconWarning|walk.MsgBoxOK)
	} else {
		var owner walk.Form = app.mw
		if app.sessWin != nil && app.sessWin.Visible() {
			owner = app.sessWin
		}
		showManualDialog(s, owner, title, message, url)
	}
	if s.isActive() {
		app.setStatus(i18n.T("status.waitingAgentManual", "ip", s.dev.IP))
	}
}

// manualURL 生成目标机可直接输入的短下载地址（http://IP:端口/d）。
// 会话参数按下载方 IP 匹配，地址里不再附带随机 key，方便手工输入。
func (s *sessionView) manualURL() string {
	app := s.app
	if app.share == nil {
		return ""
	}
	localIP := deploy.LocalIPFor(s.dev.IP)
	if localIP == "" {
		localIP = deploy.LocalIPv4()
	}
	if localIP == "" {
		return ""
	}
	viewerAddr := net.JoinHostPort(localIP, fmt.Sprint(app.settings.ListenPort))
	key := s.shareKeyValue()
	app.share.SetSession(s.dev.IP, key, viewerAddr, s.sessPassword(), app.settings.Transport,
		app.settings.FPS, app.settings.EffectiveQuality())
	if !app.share.Started() {
		if _, err := app.share.Start(app.settings.SharePort); err != nil {
			return ""
		}
	}
	return app.share.URL(localIP)
}

// markConnected 首次收到会话统计时标记设备已连接，并补发一次会话设置。
func (s *sessionView) markConnected() {
	app := s.app
	s.connMu.Lock()
	if s.connMarked || s.dev.ID == "" {
		s.connMu.Unlock()
		return
	}
	s.connMarked = true
	dev := s.dev
	s.connMu.Unlock()
	s.reconnect.Store(0)

	d := s.detailsSnapshot()
	if d.Hostname != "" && !strings.EqualFold(d.Hostname, dev.Hostname) {
		if err := app.devices.SetHostname(dev.ID, d.Hostname); err == nil {
			s.connMu.Lock()
			s.dev.Hostname = d.Hostname
			s.connMu.Unlock()
		}
	}
	if d.DeviceCode != "" && !strings.EqualFold(d.DeviceCode, dev.DeviceCode) {
		if err := app.devices.SetDeviceCode(dev.ID, d.DeviceCode); err == nil {
			s.connMu.Lock()
			s.dev.DeviceCode = d.DeviceCode
			s.connMu.Unlock()
		}
	}

	app.devices.MarkConnected(dev.ID)
	s.audit("connect", fmt.Sprintf("协议 %s，权限 0x%x", s.detailsSnapshot().Protocol, s.permSnapshot()))
	app.ui(func() {
		app.refreshTree()
		app.updateActions()
		// 会话一旦连上就关闭下载兜底窗口，即使当前标签已切到别的设备。
		app.closeManualDialog(s)
		if s.isActive() {
			app.showSessionWindow(s)
		}
	})
	if s.isActive() {
		app.ui(func() {
			app.setStatus(i18n.T("status.prepareRunning"))
			s.syncControls()
		})
	} else {
		s.syncControls()
	}
	// 每次连上都让受控端确认一次远程登录策略（幂等）：
	// 空密码网络登录、远程 UAC 令牌过滤、管理共享与文件共享防火墙。
	s.viewer.RequestSysPrep()
}

// syncControls 会话建立后下发一次画质、声音、帧率与分辨率设置（仅执行一次）。
func (s *sessionView) syncControls() {
	s.connMu.Lock()
	if s.synced {
		s.connMu.Unlock()
		return
	}
	s.synced = true
	s.connMu.Unlock()

	app := s.app
	s.viewer.SetRemoteQuality(app.settings.EffectiveQuality())
	if s.audioSupported() {
		s.viewer.SetRemoteAudio(s.audioOn.Load() && s.isActive() && s.hasPerm(proto.PermAudio))
	}
	s.viewer.SetRemoteFPS(app.settings.FPS)
	s.viewer.SetRemoteResolution(store.ResolutionSize(app.settings.Resolution))
	s.viewer.SetRemoteEncoder(app.settings.EncoderMode)
	s.files.SetConflict(app.settings.Conflict)
	s.viewer.SetRateLimit(app.settings.RateKBps)
	s.viewer.SetRemoteRate(app.settings.RateKBps)
	s.connMu.Lock()
	displayIndex := s.dev.DisplayIndex
	s.connMu.Unlock()
	if s.detailsSnapshot().Supports(proto.CapsMultiDisplay, proto.SupportMultiDisplay) {
		s.viewer.SetRemoteDisplay(displayIndex)
	}
}

// onSysPrep 受控端完成远程登录设置后回调（会话读取线程）。
func (s *sessionView) onSysPrep(r proto.SysPrepResult) {
	log.Printf("目标机设置结果: %s\\%s 管理员=%v 空密码=%v 成功=%v 失败=%v",
		r.Computer, r.User, r.Admin, r.EmptyPassword, r.Applied, r.Errors)

	app := s.app
	s.connMu.Lock()
	dev := s.dev
	pass := s.pass
	s.connMu.Unlock()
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
		if err := app.devices.UpdateDevice(updated, pass, passwordChanged); err != nil {
			log.Printf("保存目标机远程登录信息失败: %v", err)
		} else {
			s.connMu.Lock()
			s.dev = updated
			if passwordChanged {
				s.pass = pass
			}
			s.connMu.Unlock()
			app.ui(func() { app.refreshTree() })
		}
	}

	userLabel := r.User
	if r.Computer != "" && r.User != "" {
		userLabel = r.Computer + `\` + r.User
	}
	app.ui(func() {
		if !s.isActive() {
			return
		}
		switch {
		case len(r.Errors) > 0:
			app.setStatus(i18n.T("status.prepareFail", "err", strings.Join(r.Errors, "；")))
		case !r.Admin:
			app.setStatus(i18n.T("status.prepareNoAdmin", "user", userLabel))
		case recorded:
			app.setStatus(i18n.T("status.prepared",
				"items", strings.Join(r.Applied, "、"), "user", userLabel))
		default:
			app.setStatus(i18n.T("status.preparedPlain",
				"items", strings.Join(r.Applied, "、")))
		}
	})
}

// onEnd 会话结束：记录历史、清理资源，异常断开时自动重连（最多两次）。
func (s *sessionView) onEnd(d session.Details, err error) {
	app := s.app
	userEnded := s.userEnded.Load()
	s.connMu.Lock()
	dev, user, pass, agents, remoteDir := s.dev, s.user, s.pass, s.agents, s.remoteDir
	s.agents = nil
	s.remoteDir = ""
	s.connecting = false
	s.connMarked = false
	s.synced = false
	s.connMu.Unlock()

	if s.audio != nil {
		s.audio.Close()
	}
	// 受控端断开时会自行撤掉隐私屏，这里同步本地状态。
	s.privacyOn.Store(false)
	// 会话结束删除本机剪贴板暂存文件，避免长期残留。
	xfer.CleanupStaging(0)

	if dev.ID != "" {
		app.devices.SetStatus(dev.ID, devmgr.StatusUnknown)
	}

	reason := reasonOf(err)
	log.Printf("会话结束（%s）：%v", reason, err)
	s.audit("disconnect", fmt.Sprintf("%s，时长 %s", reason, d.Duration.Truncate(time.Second)))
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

	retry := !userEnded && !app.closing.Load() && err != nil && (pass != "" || dev.ConnectKey != "") &&
		dev.ID != "" && !s.viewer.IsActive() && s.reconnect.Load() < 2
	restart := s.restarting.Swap(false)

	app.ui(func() {
		if s.isActive() {
			app.setStatus(i18n.T("status.sessionEnd", "reason", reason))
			app.setSessionInfo("")
			app.setSessionQuality("")
		}
		if !retry && !restart {
			app.notifyT(notifyWarning, "toast.title.session", "status.sessionEnd", "reason", reason)
		}
		app.setXferBusy(s, false)
		if s.remote != nil {
			s.remote.reset()
			if retry || restart {
				s.remote.setPlaceholder(i18n.T("status.connecting", "ip", dev.IP))
			} else {
				s.remote.setPlaceholder(i18n.T("viewer.placeholder"))
			}
		}
		s.updateTab()
		app.refreshTree()
		app.updateActions()
		if !retry && !restart {
			app.removeSession(s)
		}
	})

	if restart {
		app.ui(func() {
			if app.closing.Load() {
				return
			}
			s.startConnect(user, pass)
		})
		return
	}

	if retry {
		attempt := s.reconnect.Add(1)
		app.ui(func() {
			if s.isActive() {
				app.setStatus(i18n.T("status.reconnecting", "sec", "3", "n", fmt.Sprint(attempt)))
			}
		})
		time.AfterFunc(3*time.Second, func() {
			if app.closing.Load() || s.userEnded.Load() {
				return
			}
			app.ui(func() {
				if app.closing.Load() || s.userEnded.Load() {
					return
				}
				s.startConnect(user, pass)
			})
		})
		return
	}

	if app.settings.AutoCleanup && len(agents) > 0 && dev.ID != "" {
		go deploy.Cleanup(deploy.Target{IP: dev.IP, User: user, Password: pass}, remoteDir, agents)
	}
}

// restart 用相同凭据重建会话：已连接时先断开，断开回调里再重新发起。
func (s *sessionView) restart() {
	s.connMu.Lock()
	user, pass, connecting := s.user, s.pass, s.connecting
	connectKey := s.dev.ConnectKey
	s.connMu.Unlock()
	if user == "" && pass == "" && connectKey == "" {
		return
	}
	s.reconnect.Store(0)
	if s.viewer.IsActive() {
		s.userEnded.Store(true)
		s.restarting.Store(true)
		s.viewer.Disconnect()
		return
	}
	if connecting {
		return
	}
	s.startConnect(user, pass)
}

// close 主动结束会话（用户断开或关闭标签）。
func (s *sessionView) close() {
	s.userEnded.Store(true)
	s.restarting.Store(false)
	if s.manualDlg != nil {
		s.manualDlg.Accept()
		s.manualDlg = nil
	}
	s.connMu.Lock()
	s.connecting = false
	s.connMu.Unlock()
	if !s.viewer.IsActive() {
		s.app.removeSession(s)
		return
	}
	s.viewer.Disconnect()
}

// setRemoteAudio 按当前是否为活动会话开关受控端声音采集。
func (s *sessionView) setRemoteAudio(on bool) {
	s.viewer.SetRemoteAudio(on)
}

// updateAudio 切换标签时只让当前会话采集并播放声音。
func (s *sessionView) updateAudio(active bool, on bool) {
	s.viewer.SetRemoteAudio(active && on && s.audioSupported())
}

// ---- 文件/剪贴板 ----

// audioSupported 目标机 agent 是否支持声音转发。
func (s *sessionView) audioSupported() bool {
	return s.detailsSnapshot().Supports(proto.CapsAudio, proto.SupportAudio)
}

// fileChannelSupported 目标机 agent 是否支持文件通道。
func (s *sessionView) fileChannelSupported() bool {
	return s.detailsSnapshot().Supports(proto.CapsFile, proto.SupportFileChannel)
}

// clipTextSupported 目标机 agent 是否支持文本剪贴板。
func (s *sessionView) clipTextSupported() bool {
	return s.detailsSnapshot().Supports(proto.CapsClipboardText, proto.SupportClipboardText)
}

// clipImageSupported 目标机 agent 是否支持图片剪贴板。
func (s *sessionView) clipImageSupported() bool {
	return s.detailsSnapshot().Supports(proto.CapsClipboardImage, proto.SupportClipboardImage)
}

// fileClipboardSupported 目标机 agent 是否支持文件剪贴板与拖拽上传。
func (s *sessionView) fileClipboardSupported() bool {
	return s.detailsSnapshot().Supports(proto.CapsClipboardFiles, proto.SupportFileClipboard)
}

// pushClipboardFiles 把本机复制的文件传到目标机剪贴板暂存目录。
func (s *sessionView) pushClipboardFiles(paths []string) {
	if !s.viewer.IsActive() || !s.isActive() || !s.hasPerm(proto.PermFiles) {
		return
	}
	app := s.app
	app.setXferBusy(s, true)
	defer app.setXferBusy(s, false)
	app.statusf("status.clipSyncing", "n", fmt.Sprint(len(paths)))
	if _, err := s.files.PushClipboard(paths, nil); err != nil {
		app.statusf("status.clipFailed", "err", err.Error())
		app.notifyT(notifyError, "toast.title.clipboard", "status.clipFailed", "err", err.Error())
		s.audit("clipboard", "上传失败: "+err.Error())
		return
	}
	s.audit("clipboard", fmt.Sprintf("上传 %d 个文件到目标机剪贴板", len(paths)))
	app.statusf("status.clipDone")
	app.notifyT(notifySuccess, "toast.title.clipboard", "status.clipDone")
}

// pullClipboardFiles 把目标机复制的文件拉到本地暂存目录并写入剪贴板。
func (s *sessionView) pullClipboardFiles(offer proto.ClipFiles) {
	if !s.viewer.IsActive() || !s.isActive() || !s.hasPerm(proto.PermFiles) || len(offer.Files) == 0 {
		return
	}
	app := s.app
	if offer.Total > clipboard.MaxFileBytes || len(offer.Files) > clipboard.MaxFiles {
		app.statusf("status.clipTooLarge", "limit", filectl.HumanBytes(clipboard.MaxFileBytes))
		return
	}
	app.setXferBusy(s, true)
	defer app.setXferBusy(s, false)
	app.statusf("status.clipSyncing", "n", fmt.Sprint(len(offer.Files)))
	paths, err := s.files.PullClipboard(offer, nil)
	if err != nil {
		app.statusf("status.clipFailed", "err", err.Error())
		app.notifyT(notifyError, "toast.title.clipboard", "status.clipFailed", "err", err.Error())
		return
	}
	if err := clipboard.WriteFiles(paths); err != nil {
		app.statusf("status.clipFailed", "err", err.Error())
		app.notifyT(notifyError, "toast.title.clipboard", "status.clipFailed", "err", err.Error())
		return
	}
	app.clip.Mark()
	s.audit("clipboard", fmt.Sprintf("从目标机取回 %d 个文件", len(paths)))
	app.statusf("status.clipDoneLocal")
	app.notifyT(notifySuccess, "toast.title.clipboard", "status.clipDoneLocal")
}

// dropUpload 把拖入会话窗口的文件/目录上传到目标机桌面。
func (s *sessionView) dropUpload(paths []string) {
	if len(paths) == 0 {
		return
	}
	app := s.app
	if !s.viewer.IsActive() {
		app.statusf("connect.noSelection")
		return
	}
	if !s.fileClipboardSupported() {
		app.statusf("status.agentOld")
		return
	}
	if !s.hasPerm(proto.PermFiles) {
		app.statusf("status.noPermission")
		return
	}
	go func() {
		app.setXferBusy(s, true)
		defer app.setXferBusy(s, false)
		n := fmt.Sprint(len(paths))
		app.statusf("status.dropUploading", "n", n, "percent", "0")
		_, err := s.files.DropUpload(paths, func(p filectl.Progress) {
			app.statusf("status.dropUploading", "n", n, "percent", fmt.Sprintf("%.0f", p.Percent))
		})
		if err != nil {
			app.statusf("status.dropFailed", "err", err.Error())
			app.notifyT(notifyError, "toast.title.transfer", "status.dropFailed", "err", err.Error())
			s.audit("file", "拖拽上传失败: "+err.Error())
			return
		}
		s.audit("file", fmt.Sprintf("拖拽上传 %d 项完成", len(paths)))
		app.statusf("status.dropDone")
		app.notifyT(notifySuccess, "toast.title.transfer", "status.dropDone")
	}()
}

// cancelTransfer 中止当前会话的拖拽上传/剪贴板同步。
func (s *sessionView) cancelTransfer() {
	if s.files != nil {
		s.files.CancelTransfer()
	}
}

// ---- 输入转发 ----

const (
	btnLeft   = 0
	btnRight  = 1
	btnMiddle = 2
)

func (s *sessionView) sendMouseMove(x, y int) {
	if !s.hasPerm(proto.PermControl) {
		return
	}
	buf := make([]byte, 4)
	binary.BigEndian.PutUint16(buf[0:2], uint16(x))
	binary.BigEndian.PutUint16(buf[2:4], uint16(y))
	s.viewer.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseMove, Payload: buf})
}

func (s *sessionView) sendMouseButton(x, y, button int, down bool) {
	if !s.hasPerm(proto.PermControl) {
		return
	}
	buf := make([]byte, 6)
	buf[0] = byte(button)
	if down {
		buf[1] = 1
	}
	binary.BigEndian.PutUint16(buf[2:4], uint16(x))
	binary.BigEndian.PutUint16(buf[4:6], uint16(y))
	s.viewer.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseButton, Payload: buf})
}

func (s *sessionView) sendMouseWheel(x, y, delta int) {
	if !s.hasPerm(proto.PermControl) {
		return
	}
	buf := make([]byte, 6)
	binary.BigEndian.PutUint16(buf[0:2], uint16(int16(delta)))
	binary.BigEndian.PutUint16(buf[2:4], uint16(x))
	binary.BigEndian.PutUint16(buf[4:6], uint16(y))
	s.viewer.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseWheel, Payload: buf})
}

func (s *sessionView) sendKey(vk uint32, down bool) {
	if !s.hasPerm(proto.PermControl) {
		return
	}
	buf := make([]byte, 4)
	binary.BigEndian.PutUint16(buf[0:2], uint16(vk))
	if down {
		buf[2] = 1
	}
	if extendedKey(vk) {
		buf[3] = 1
	}
	s.viewer.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputKey, Payload: buf})
}

func (s *sessionView) sendReleaseAll() {
	if s.viewer == nil || !s.viewer.IsActive() {
		return
	}
	s.viewer.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputReleaseAll})
}

// 组合键使用的虚拟键码
const (
	vkShift   = 0x10
	vkControl = 0x11
	vkMenu    = 0x12 // Alt
	vkTab     = 0x09
	vkEscape  = 0x1B
	vkLWin    = 0x5B
	vkF4      = 0x73
	vkL       = 0x4C
)

// sendCombo 依次按下组合键再逆序释放；Ctrl+Alt+Del 走 SendSAS。
func (s *sessionView) sendCombo(keys ...uint32) {
	if !s.hasPerm(proto.PermControl) {
		return
	}
	for _, k := range keys {
		s.sendKey(k, true)
	}
	for i := len(keys) - 1; i >= 0; i-- {
		s.sendKey(keys[i], false)
	}
}

// sendSAS 请求目标机触发 Ctrl+Alt+Del。
func (s *sessionView) sendSAS() {
	if !s.hasPerm(proto.PermControl) {
		return
	}
	s.viewer.Send(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputSAS})
}
