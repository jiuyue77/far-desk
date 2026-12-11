// FarDesk 受控端 agent：采集屏幕 → 分块编码 → 反向连接主控端推流，
// 并通过 SendInput 注入主控端下发的键鼠事件、同步文本剪贴板。
package agent

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fardesk/internal/adapt"
	"fardesk/internal/agentcfg"
	"fardesk/internal/audio"
	"fardesk/internal/capture"
	"fardesk/internal/clipboard"
	"fardesk/internal/dvc"
	"fardesk/internal/encode"
	"fardesk/internal/input"
	"fardesk/internal/mf"
	"fardesk/internal/proto"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

const agentVersion = "1.1.0"

// 当前推流画面尺寸（可能已按主控端要求缩放），输入与光标坐标都以此为基准。
var (
	streamW atomic.Int32
	streamH atomic.Int32
	// currentDisplay 当前采集的显示器，输入坐标与光标位置都相对它换算。
	currentDisplay atomic.Value // capture.Display
	// sessionPerms 会话权限位，握手时下发、可运行时收回；未携带时按全部允许。
	sessionPerms atomic.Uint32
	// sessionRate 文件传输限速（KB/s），0 表示不限速。
	sessionRate atomic.Int64
	// sessionLimiter 会话级共享限速器：所有传输通道共用，避免多路并发突破总限速。
	sessionLimiter = xfer.NewLimiter(0)
)

// allowed 判断当前会话是否具备某项权限。
func allowed(perm uint32) bool { return sessionPerms.Load()&perm != 0 }

// displaySnapshot 返回当前采集的显示器；尚未初始化时取主显示器。
func displaySnapshot() capture.Display {
	if v := currentDisplay.Load(); v != nil {
		return v.(capture.Display)
	}
	return capture.PrimaryDisplay()
}

// streamSize 返回当前推流尺寸，尚未采集到画面时回退到显示器原始分辨率。
func streamSize() (int, int) {
	w, h := int(streamW.Load()), int(streamH.Load())
	if w <= 0 || h <= 0 {
		d := displaySnapshot()
		return d.Width, d.Height
	}
	return w, h
}

// initLog 把日志写到 agent 所在目录（部署后即 %ProgramData%\FarDesk\agent.log），
// 该目录对服务/会话进程都可写，也不依赖 LOCALAPPDATA 等环境变量（服务启动时可能缺失）。
func initLog() {
	dirs := make([]string, 0, 3)
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	if base, err := os.UserCacheDir(); err == nil {
		dirs = append(dirs, filepath.Join(base, "FarDesk"))
	}
	dirs = append(dirs, os.TempDir())
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			continue
		}
		f, err := os.OpenFile(filepath.Join(dir, "agent.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			continue
		}
		log.SetOutput(f)
		log.SetFlags(log.LstdFlags)
		// GUI 子系统没有控制台：把 stderr 也接到日志文件，
		// 否则 panic / runtime fatal 会静默消失，只剩「日志停在某一行」。
		os.Stderr = f
		return
	}
}

// agentStats 推流统计，每秒采样后上报主控端
type agentStats struct {
	mu          sync.Mutex
	frames      int64
	bytes       int64
	encodeNanos int64
	captureNs   int64
	tiles       int64
	drops       int64
	last        time.Time
	fps         float64
	kbps        float64
	encodeMS    float64
	captureMS   float64
	tilesAvg    float64
	dropsPS     float64
}

// statsSample 一秒推流统计快照。
type statsSample struct {
	fps, kbps, encodeMS, captureMS, tilesAvg, drops float64
}

func (s *agentStats) frame(size, tileCount int, enc, capDur time.Duration) {
	s.mu.Lock()
	s.frames++
	s.bytes += int64(size)
	s.tiles += int64(tileCount)
	s.encodeNanos += int64(enc)
	s.captureNs += int64(capDur)
	s.mu.Unlock()
}

// dropped 记录因采集/编码超时被跳过的采集节拍。
func (s *agentStats) dropped(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.drops += int64(n)
	s.mu.Unlock()
}

func (s *agentStats) sample() statsSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if elapsed := now.Sub(s.last).Seconds(); elapsed > 0 {
		s.fps = float64(s.frames) / elapsed
		s.kbps = float64(s.bytes) / elapsed / 1024
		s.dropsPS = float64(s.drops) / elapsed
	}
	if s.frames > 0 {
		s.encodeMS = float64(s.encodeNanos) / float64(s.frames) / float64(time.Millisecond)
		s.captureMS = float64(s.captureNs) / float64(s.frames) / float64(time.Millisecond)
		s.tilesAvg = float64(s.tiles) / float64(s.frames)
	}
	s.frames, s.bytes, s.encodeNanos, s.captureNs, s.tiles, s.drops = 0, 0, 0, 0, 0, 0
	s.last = now
	return statsSample{
		fps: s.fps, kbps: s.kbps, encodeMS: s.encodeMS,
		captureMS: s.captureMS, tilesAvg: s.tilesAvg, drops: s.dropsPS,
	}
}

// IsAgentMode 判断本次启动是否应以受控端身份运行。
// 单 exe 分发后由主控端入口在创建界面前调用：带部署参数，或下载版尾部
// 带有会话配置时都按受控端处理；否则打开主控端界面。
func IsAgentMode(args []string) bool {
	for _, a := range args {
		name := strings.ToLower(strings.TrimLeft(a, "-/"))
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		switch name {
		case "c", "pass", "key", "headless", "resident", "install", "uninstall", "ui", "noelevate", "listen", "unattended":
			return true
		}
	}
	if len(args) == 0 {
		// 引导版（仅带 bootstrap 标记、无会话参数）按主控端界面启动，
		// 由界面在启动后自动打开「本机无人值守」，让目标机设置配对密码。
		cfg, ok := agentcfg.FromSelf()
		return ok && cfg.Server != ""
	}
	return false
}

// Run 受控端入口：需要管理员权限时先提权重启，再进入主流程。
func Run() {
	if elevateSelf() {
		return
	}
	run()
}

func run() {
	// 由受控端界面拉起的子进程会把日志同时写到 stderr（管道），界面实时显示。
	origStderr := os.Stderr
	initLog()
	xfer.CleanupStaging(24 * time.Hour)
	if os.Getenv("FARDESK_UI_STREAM") == "1" {
		log.SetOutput(io.MultiWriter(origStderr, log.Writer()))
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("agent panic: %v\n%s", r, debug.Stack())
		}
	}()
	if sid, err := currentSession(); err == nil {
		log.Printf("agent %s 启动于会话 %d（%s，窗口站 %s）", agentVersion, sid,
			sessionStateText(wtsConnectState(sid)), windowStation())
	}
	logSessions()
	primary := capture.PrimaryDisplay()
	currentDisplay.Store(primary)
	if primary.Width > 0 && primary.Height > 0 {
		streamW.Store(int32(primary.Width))
		streamH.Store(int32(primary.Height))
		log.Printf("主显示器 %dx%d（%d,%d），旋转 %d°", primary.Width, primary.Height,
			primary.Left, primary.Top, capture.DisplayOrientation())
	}

	var (
		server    = flag.String("c", "127.0.0.1:48731", "主控端地址 host:port")
		pass      = flag.String("pass", "", "连接密码（默认取 FARDESK_PASS 环境变量）")
		mode      = flag.String("mode", "auto", "传输协议：auto / tcp / udp / quic（auto 依次尝试 QUIC → UDP → TCP）")
		fps       = flag.Int("fps", 30, "采集帧率 (30/60)")
		quality   = flag.Int("quality", 90, "JPEG 质量 (50-95)")
		tile      = flag.Int("tile", 32, "脏块尺寸")
		keyFile   = flag.String("key", "", "连接密码文件（由主控端下发，读取后立即删除）")
		install   = flag.Bool("install", false, "安装为登录自启动（复制到安装目录并写入启动项）")
		uninstall = flag.Bool("uninstall", false, "移除登录自启动")
		installD  = flag.String("dir", "", "安装目录（默认 D:\\app\\FarDesk，不可用时回退用户目录）")
		ui        = flag.Bool("ui", false, "显示受控端界面")
		headless  = flag.Bool("headless", false, "无界面运行（由界面或主控端拉起）")
		resident  = flag.Bool("resident", false, "常驻模式：使用固定配对密码校验（登录自启动安装时写入）")
		approve   = flag.String("approve", "ask", "连接审批：ask 每次询问 / always 始终允许 / deny 拒绝")
		_         = flag.Bool("noelevate", false, "不再请求管理员权限（由服务/计划任务拉起时使用）")
		listen    = flag.Bool("listen", false, "无人值守监听模式：校验固定配对密码并接受主控端直连")
		unatt     = flag.String("unattended", "", "无人值守配置操作：install / uninstall")
		pairKeyF  = flag.String("pairkey", "", "无人值守配对密码（install 时写入）")
		ctlPort   = flag.Int("port", 0, "无人值守控制端口（install 时写入，默认 48733）")
		retryMax  = flag.Int("retry", 0, "连接主控端失败的最大尝试次数，0 表示一直重试")
	)
	flag.Parse()

	// 界面通过 UAC 拉起的配置进程：只做安装/卸载，随后立即退出。
	if strings.TrimSpace(*unatt) != "" {
		code := 0
		switch strings.ToLower(strings.TrimSpace(*unatt)) {
		case "install", "on":
			if err := InstallUnattended(*pairKeyF, *ctlPort); err != nil {
				log.Printf("开启无人值守失败: %v", err)
				code = 1
			}
		case "uninstall", "off":
			if err := UninstallUnattended(); err != nil {
				log.Printf("关闭无人值守失败: %v", err)
				code = 1
			}
		default:
			log.Printf("未知的无人值守操作 %q", *unatt)
			code = 1
		}
		os.Exit(code)
	}
	// 无人值守监听由开机任务的 SYSTEM 进程常驻运行，不需要进入控制台会话。
	if *listen {
		serveUnattended(*pass)
		return
	}

	// 双击下载到的 agent.exe（无命令行参数）或显式 -ui 时显示受控端界面；
	// 主控端推送/服务启动都带参数，仍按无界面模式运行。
	if *ui || (len(os.Args) == 1 && !*headless) {
		cfg, ok := agentcfg.FromSelf()
		if *pass != "" && *server != "127.0.0.1:48731" {
			cfg = agentcfg.Config{Server: *server, Password: *pass, Mode: *mode, FPS: *fps, Quality: *quality}
			ok = true
		}
		runAgentUI(cfg, ok)
		return
	}

	if *pass == "" {
		*pass = os.Getenv("FARDESK_PASS")
	}
	if *pass == "" && *keyFile != "" {
		if b, err := os.ReadFile(*keyFile); err == nil {
			*pass = strings.TrimRight(string(b), "\r\n")
			_ = os.Remove(*keyFile)
		}
	}
	if *pass == "" {
		log.Fatalf("缺少连接密码：请通过 -pass、-key 或 FARDESK_PASS 提供")
	}

	if *uninstall {
		if err := uninstallAutostart(); err != nil {
			log.Fatalf("移除登录自启动失败: %v", err)
		}
		log.Printf("已移除登录自启动")
		return
	}
	if *install {
		vbs, err := installAutostart(*server, *pass, *mode, *fps, *quality, *installD)
		if err != nil {
			log.Fatalf("安装登录自启动失败: %v", err)
		}
		log.Printf("已安装登录自启动：%s", vbs)
		return
	}
	// 由临时服务（SYSTEM / Session 0）启动时，先把断开的会话接回控制台，
	// 再提升到已登录用户的交互式会话。
	reconnectDisconnectedSessions()
	if promoteToActiveSession(*pass) {
		return
	}
	// 已在交互式会话中运行（双击下载版或界面拉起）：启动时先自行完成一次
	// 远程登录修复（幂等），不依赖主控端是否发起请求。
	if sid, err := currentSession(); err == nil && sid != 0 {
		go applySysPrep()
	}
	lastDesktopName = inputDesktopName()
	log.Printf("当前输入桌面: %s（Winlogon 表示锁屏）", lastDesktopName)

	// 连接审批在交互式会话内进行：无人应答 30 秒自动拒绝。
	// 放在握手成功之后，避免未通过密码校验的连接也能触发目标机弹窗。
	sessionPerms.Store(proto.PermAll)

	tpMode := strings.ToLower(strings.TrimSpace(*mode))
	if tpMode != "tcp" && tpMode != "udp" && tpMode != "quic" && tpMode != "auto" {
		log.Printf("未知传输协议 %q，改用 auto", *mode)
		tpMode = "auto"
	}
	if *fps < 1 {
		*fps = 30
	}
	if *quality < 1 || *quality > 100 {
		*quality = 90
	}

	capture.InitDPI()

	// 连接主控端并完成握手。自启动安装后主控端可能尚未进入连接状态，
	// 失败时持续退避重试，直到用户在主控端点“连接”。
	var conn proto.FrameConn
	var info *proto.SessionInfo
	hostname, _ := os.Hostname()
	code := deviceCode()
	if code != "" {
		log.Printf("设备码 %s（主控端连接后可在设备详情核对）", code)
	}
	hello := proto.Hello{
		OS:         fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		Hostname:   hostname,
		Agent:      agentVersion,
		Transport:  tpMode,
		Resident:   *resident,
		DeviceCode: code,
		Caps:       proto.AgentCaps(),
	}
	// 点对点直连（P2P 组网模型）：auto 依次尝试 QUIC → UDP → TCP。
	order := []string{tpMode}
	if tpMode == "auto" {
		order = []string{"quic", "udp", "tcp"}
	}
	backoff := 2 * time.Second
	for attempt := 1; ; attempt++ {
		var err error
		for _, m := range order {
			var c proto.FrameConn
			switch m {
			case "quic":
				c, err = transport.DialQUIC(*server, 5*time.Second)
			case "udp":
				ua, uerr := transport.UDPAddr(*server)
				if uerr != nil {
					err = uerr
					continue
				}
				c, err = transport.DialUDP(ua, *pass, 5*time.Second)
			default:
				c, err = transport.DialTCP(*server, 5*time.Second)
			}
			if err != nil {
				continue
			}
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			info, err = proto.ClientHandshake(c, hello, *pass)
			if err == nil {
				_ = c.SetDeadline(time.Time{})
				conn = c
				break
			}
			_ = c.Close()
		}
		if conn != nil {
			break
		}
		if attempt <= 3 || attempt%10 == 0 {
			log.Printf("连接主控端失败（第 %d 次）: %v", attempt, err)
		}
		if *retryMax > 0 && attempt >= *retryMax {
			log.Printf("连接主控端失败 %d 次，放弃本次会话", attempt)
			return
		}
		time.Sleep(backoff)
		if backoff < 10*time.Second {
			backoff += 2 * time.Second
		}
	}
	log.Printf("已连接主控端 %s [%s]", conn.RemoteAddr(), conn.Method())
	defer conn.Close()
	// 会话权限与传输限速由主控端下发；旧主控端未携带权限时按全部允许处理。
	if info.PermSet {
		sessionPerms.Store(info.Perm & proto.PermAll)
	}
	sessionRate.Store(int64(info.RateKBps))
	sessionLimiter.SetRate(info.RateKBps)
	log.Printf("会话权限: 0x%x，传输限速: %d KB/s", sessionPerms.Load(), sessionRate.Load())
	// 动态通道框架：双方能力位图都置位时才允许打开，具体通道类型后续接入。
	dyn := dvc.New(conn.WriteFrame, info.Caps.Has(proto.CapsDynamicChannel), dvc.SideAgent)
	defer dyn.Close()
	// 密码校验通过后再由目标机确认本次连接，避免未认证连接触发弹窗。
	if !approveConnection(*approve, *server) {
		log.Printf("本次连接未获目标机批准，已断开")
		return
	}
	defer func() {
		if err := input.ReleaseAll(); err != nil {
			log.Printf("会话结束时释放远程输入失败: %v", err)
		}
	}()
	// 会话结束（进程退出）时删除本机剪贴板暂存文件。
	defer xfer.CleanupStaging(0)
	// 会话结束（进程退出/连接断开）时务必关闭隐私屏，避免黑窗残留在目标机。
	defer SetPrivacyScreen(false)

	// 文件传输旁路连接同样由 agent 反向拨号到主控端数据端口
	dataAddr := ""
	if info.DataPort > 0 {
		if host, _, e := net.SplitHostPort(*server); e == nil {
			dataAddr = net.JoinHostPort(host, strconv.Itoa(info.DataPort))
		}
	}
	if dataAddr == "" {
		log.Printf("主控端未提供数据端口，文件传输不可用")
	} else {
		log.Printf("文件传输数据端口: %s", dataAddr)
	}

	// 媒体旁路：视频与音频各自一条独立连接，大视频帧不再挤占音频与控制消息。
	// 任一路建立失败时该路继续走控制连接，功能不受影响。
	var videoSink, audioSink *mediaSink
	if info.Caps.Has(proto.CapsMediaStream) && info.MediaPort > 0 &&
		info.VideoToken != "" && info.AudioToken != "" {
		if host, _, e := net.SplitHostPort(*server); e == nil {
			mediaAddr := net.JoinHostPort(host, strconv.Itoa(info.MediaPort))
			var wg sync.WaitGroup
			var verr, aerr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				videoSink, verr = dialMediaSink(mediaAddr, proto.MediaMagicVideo, info.VideoToken)
			}()
			go func() {
				defer wg.Done()
				audioSink, aerr = dialMediaSink(mediaAddr, proto.MediaMagicAudio, info.AudioToken)
			}()
			wg.Wait()
			if verr != nil {
				log.Printf("视频媒体连接建立失败（视频走控制连接）: %v", verr)
			}
			if aerr != nil {
				log.Printf("音频媒体连接建立失败（音频走控制连接）: %v", aerr)
			}
			if videoSink != nil {
				log.Printf("视频媒体连接: %s", mediaAddr)
				defer videoSink.close()
			}
			if audioSink != nil {
				defer audioSink.close()
			}
		}
	}
	var videoResync <-chan struct{}
	if videoSink != nil {
		videoResync = videoSink.resync
	}
	var audioResync <-chan struct{}
	if audioSink != nil {
		audioResync = audioSink.resync
	}
	// 音频媒体连接重建后需要重发格式帧，否则主控端不知道 PCM 参数。
	var audioNeedFormat atomic.Bool
	// sendVideo / sendAudio 统一媒体出口：媒体连接断线重连期间丢帧，不切回控制连接。
	sendVideo := func(f *proto.Frame) error {
		if videoSink != nil {
			videoSink.write(f)
			return nil
		}
		return conn.WriteFrame(f)
	}
	sendAudio := func(f *proto.Frame) error {
		if audioSink != nil {
			audioSink.write(f)
			return nil
		}
		return conn.WriteFrame(f)
	}

	cap, err := capture.NewBest(displaySnapshot())
	if err != nil {
		log.Fatalf("初始化屏幕采集失败: %v", err)
	}
	defer cap.Close()
	// 启动时若已处于锁屏，直接走 GDI，避免 DXGI 空转。
	cap.SetLocked(lastDesktopName != "" && lastDesktopName != "Default")
	log.Printf("可切换显示器: %s", displayListText(capture.Displays()))
	sendDisplays(conn, cap.Display())

	enc := encode.New(*tile)
	// hw 为 H.264/H.265 编码器；plan 是按主控端解码能力排好的候选，planIdx<0 表示用 JPEG。
	hw := &hwStream{}
	var plan []encoderChoice
	planIdx := -1
	// 自适应调节：随采集/编码/发送耗时在画质与帧率之间动态取舍。
	adaptCtl := adapt.New(*quality, *fps)
	st := &agentStats{last: time.Now()}
	clipW := &clipboard.Watcher{}
	clipW.Mark()

	done := make(chan error, 1)
	// fpsCh 接收主控端下发的采集帧率调整（文件传输期间降帧），0 表示暂停采集。
	fpsCh := make(chan int, 1)
	// audioCh 接收声音转发开关，qualityCh 接收运行时画质调整。
	audioCh := make(chan bool, 1)
	qualityCh := make(chan int, 1)
	// resizeCh 接收输出分辨率调整，[0,0] 表示恢复原始分辨率。
	resizeCh := make(chan [2]int, 1)
	// displayCh 接收采集显示器切换（多显示器目标机）。
	displayCh := make(chan int, 1)
	// encoderCh 接收主控端的编码方式选择：[mode, 解码能力掩码]。
	encoderCh := make(chan [2]byte, 1)
	defer hw.close()
	// sendEncoderInfo 把最终采用的编码方式回报主控端（同时用于通知回退到 JPEG）。
	sendEncoderInfo := func(codec, reason string, hardware bool, w, h, bitrate int) {
		payload, _ := json.Marshal(proto.EncoderInfo{
			Codec: codec, Hardware: hardware, Width: w, Height: h, Bitrate: bitrate, Reason: reason,
		})
		if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlEncoderInfo, Payload: payload}); err != nil {
			log.Printf("发送编码器信息失败: %v", err)
		}
	}
	// sendStreamConfig 告知主控端接下来是 Annex-B 码流而不是 JPEG 瓦片。
	sendStreamConfig := func(codec string, w, h int) {
		payload := make([]byte, 5)
		payload[0] = mf.CodecID(codec)
		binary.BigEndian.PutUint16(payload[1:3], uint16(w))
		binary.BigEndian.PutUint16(payload[3:5], uint16(h))
		if err := sendVideo(&proto.Frame{Chan: proto.ChanVideo, Type: proto.VideoStreamConfig, Payload: payload}); err != nil {
			log.Printf("发送码流配置失败: %v", err)
		}
	}
	go func() {
		// 该协程里的 panic 不会经过 main 的 recover，必须自己兜住，
		// 否则进程会带着一条看不到的 stderr 直接退出（表现为「连上就断」）。
		defer func() {
			if r := recover(); r != nil {
				log.Printf("控制通道 panic: %v\n%s", r, debug.Stack())
				select {
				case done <- fmt.Errorf("控制通道异常: %v", r):
				default:
				}
			}
		}()
		readCtrl(conn, done, clipW, dataAddr, dyn, fpsCh, qualityCh, audioCh, resizeCh, displayCh, encoderCh)
	}()

	// 光标位置独立上报：16ms（约 60Hz）采样、变化即发，不经过采集/编码主循环。
	// 之前放在主循环里，一次大帧的编码+写入会把光标更新整体推迟，
	// 主控端看到的目标机指针就会明显滞后。
	cursorDone := make(chan struct{})
	defer close(cursorDone)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("光标上报 panic: %v\n%s", r, debug.Stack())
			}
		}()
		tk := time.NewTicker(16 * time.Millisecond)
		defer tk.Stop()
		lx, ly, lv := -1, -1, false
		for {
			select {
			case <-cursorDone:
				return
			case <-tk.C:
			}
			x, y, visible := capture.Cursor(displaySnapshot())
			if x == lx && y == ly && visible == lv {
				continue
			}
			lx, ly, lv = x, y, visible
			// 推流画面被缩放时，把光标位置换算到缩放后的图像坐标。
			d := displaySnapshot()
			if sw, sh := streamSize(); sw > 0 && sh > 0 && d.Width > 0 && d.Height > 0 &&
				(sw != d.Width || sh != d.Height) {
				x = x * sw / d.Width
				y = y * sh / d.Height
			}
			if x < 0 {
				x = 0
			}
			if y < 0 {
				y = 0
			}
			payload := make([]byte, 5)
			binary.BigEndian.PutUint16(payload[0:2], uint16(x))
			binary.BigEndian.PutUint16(payload[2:4], uint16(y))
			if visible {
				payload[4] = 1
			}
			if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanCursor, Type: proto.CursorPos, Payload: payload}); err != nil {
				log.Printf("发送光标失败: %v", err)
				select {
				case done <- err:
				default:
				}
				return
			}
		}
	}()

	// 声音环回采集只在主控端请求时开启，每次会话结束时释放设备。
	var audioCap *audio.Capture
	stopAudio := func() {
		if audioCap != nil {
			audioCap.Stop()
			audioCap = nil
			log.Printf("音频转发已停止")
		}
	}
	defer stopAudio()
	startAudio := func() {
		if audioCap != nil {
			return
		}
		audioNeedFormat.Store(true)
		c, err := audio.StartCapture(func(f audio.Format, pcm []byte) error {
			if audioNeedFormat.CompareAndSwap(true, false) {
				hdr := make([]byte, 8)
				binary.BigEndian.PutUint32(hdr[0:4], uint32(f.Rate))
				binary.BigEndian.PutUint16(hdr[4:6], uint16(f.Channels))
				binary.BigEndian.PutUint16(hdr[6:8], uint16(f.Bits))
				if err := sendAudio(&proto.Frame{Chan: proto.ChanAudio, Type: proto.AudioFormat, Payload: hdr}); err != nil {
					return err
				}
				log.Printf("音频转发已开启：%d Hz / %d 声道 / 16 bit PCM", f.Rate, f.Channels)
			}
			return sendAudio(&proto.Frame{Chan: proto.ChanAudio, Type: proto.AudioPCM, Payload: pcm})
		})
		if err != nil {
			log.Printf("开启音频转发失败: %v", err)
			return
		}
		audioCap = c
	}

	curFPS := *fps
	paused := false
	frameTicker := time.NewTicker(time.Second / time.Duration(*fps))
	defer frameTicker.Stop()
	// lastTick 用于统计采集节拍被跳过的次数（丢帧）：编码/发送超时会挤掉后续节拍。
	var lastTick time.Time
	applyFPS := func(v int) {
		lastTick = time.Time{}
		if v <= 0 {
			paused = true
			frameTicker.Stop()
			return
		}
		paused = false
		curFPS = v
		frameTicker.Reset(time.Second / time.Duration(v))
	}

	statsTicker := time.NewTicker(time.Second)
	defer statsTicker.Stop()
	clipTicker := time.NewTicker(500 * time.Millisecond)
	defer clipTicker.Stop()
	lockTicker := time.NewTicker(5 * time.Second)
	defer lockTicker.Stop()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	var captureErrOnce bool
	var fpsLogged bool
	log.Printf("开始采集推流（目标 %d fps，质量 %d）", curFPS, adaptCtl.Quality())
	var tickCount int
	// 输出分辨率上限，0,0 表示原始分辨率；实际按原始比例等比缩放，不放大。
	var targetW, targetH int
	var scaled *image.RGBA
	// forceFull 在分辨率/画质/显示器切换后强制取一帧并完整编码，静止桌面也能立即看到效果。
	forceFull := false
	lastSig := displaySignature(capture.Displays())

	// applyDisplay 切换采集显示器并立即回报列表；目标显示器已不存在时回退主显示器。
	applyDisplay := func(target capture.Display) {
		if capture.SameRect(target, cap.Display()) {
			sendDisplays(conn, target)
			return
		}
		if err := cap.SetDisplay(target); err != nil {
			log.Printf("切换显示器 %d 失败，回退主显示器: %v", target.Index, err)
			target = capture.PrimaryDisplay()
			if err := cap.SetDisplay(target); err != nil {
				log.Printf("回退主显示器仍失败: %v", err)
				return
			}
		}
		currentDisplay.Store(target)
		streamW.Store(int32(target.Width))
		streamH.Store(int32(target.Height))
		forceFull = true
		lastSig = displaySignature(capture.Displays())
		sendDisplays(conn, target)
		log.Printf("采集显示器切换为 %d：%dx%d（%d,%d）", target.Index, target.Width, target.Height, target.Left, target.Top)
	}

	for {
		select {
		case err := <-done:
			log.Printf("连接结束: %v", err)
			return
		case <-videoResync:
			// 媒体连接重建后主控端需要重新收到码流配置与关键帧，否则会一直黑屏。
			forceFull = true
			if hw.opened() {
				hw.close()
			}
			log.Printf("视频媒体连接已重建，重建编码器并重发码流配置")
		case <-audioResync:
			audioNeedFormat.Store(true)
		case <-sig:
			log.Printf("收到退出信号，断开连接")
			return

		case v := <-fpsCh:
			if v <= 0 {
				applyFPS(0)
				log.Printf("主控端请求暂停采集")
				continue
			}
			if v > 120 {
				v = 120
			}
			adaptCtl.SetMaxFPS(v)
			applyFPS(adaptCtl.FPS())
			log.Printf("采集帧率调整为 %d fps", curFPS)

		case on := <-audioCh:
			if on {
				startAudio()
			} else {
				stopAudio()
			}

		case q := <-qualityCh:
			adaptCtl.SetBaseQuality(q)
			forceFull = true
			log.Printf("基础画质调整为 %d", adaptCtl.Quality())

		case rs := <-resizeCh:
			targetW, targetH = rs[0], rs[1]
			forceFull = true
			if targetW <= 0 || targetH <= 0 {
				targetW, targetH = 0, 0
				log.Printf("输出分辨率恢复为原始分辨率")
			} else {
				log.Printf("输出分辨率上限调整为 %dx%d（等比缩放，不放大）", targetW, targetH)
			}

		case idx := <-displayCh:
			applyDisplay(capture.FindDisplay(idx))

		case req := <-encoderCh:
			if req[0] == 0 {
				plan, planIdx = nil, -1
				hw.close()
				forceFull = true
				log.Printf("主控端选择 JPEG 编码，已关闭 H.264/H.265 码流")
				sendEncoderInfo("jpeg", "主控端选择 JPEG", false, 0, 0, 0)
				continue
			}
			plan, planIdx = encoderPlan(req[1]), 0
			hw.close()
			forceFull = true
			if len(plan) == 0 {
				plan, planIdx = nil, -1
				log.Printf("主控端解码能力掩码 0x%x 与可用编码器不匹配，继续 JPEG", req[1])
				sendEncoderInfo("jpeg", "没有可用的编码器", false, 0, 0, 0)
			} else {
				log.Printf("主控端请求自动编码（解码掩码 0x%x），候选 %d 档", req[1], len(plan))
			}

		case <-frameTicker.C:
			tick := time.Now()
			if !lastTick.IsZero() && curFPS > 0 {
				if missed := int(tick.Sub(lastTick)/(time.Second/time.Duration(curFPS))) - 1; missed > 0 {
					st.dropped(missed)
				}
			}
			lastTick = tick
			frameStart := time.Now()
			frame, err := cap.Capture()
			if err == nil && frame == nil && forceFull {
				frame, err = cap.CaptureFull()
			}
			capDur := time.Since(frameStart)
			if err != nil {
				tryUnlockLockedSession()
				if !captureErrOnce {
					log.Printf("屏幕采集失败（若目标机锁屏且账户有密码，需要手动解锁）: %v", err)
					captureErrOnce = true
				}
				continue
			}
			captureErrOnce = false
			// 桌面无变化（DXGI 返回空帧）时跳过编码，保持零带宽。
			if frame == nil {
				continue
			}
			if forceFull {
				// 尺寸/质量变化后丢弃脏块历史，下一帧必须完整发送；
				// 码流模式下重建编码器可同时应用新尺寸并产出关键帧。
				enc = encode.New(*tile)
				if hw.opened() {
					hw.close()
				}
				forceFull = false
			}
			if targetW > 0 && targetH > 0 {
				frame, scaled = scaleFrame(frame, targetW, targetH, scaled)
			}
			streamW.Store(int32(frame.Width))
			streamH.Store(int32(frame.Height))

			// 按候选顺序启用 H.264/H.265 编码；尺寸变化时重建。
			if planIdx >= 0 && planIdx < len(plan) {
				c := plan[planIdx]
				w2, h2 := frame.Width&^1, frame.Height&^1
				switch {
				case w2 < 16 || h2 < 16:
					log.Printf("画面尺寸 %dx%d 过小，放弃码流编码", frame.Width, frame.Height)
					plan, planIdx = nil, -1
					sendEncoderInfo("jpeg", "画面尺寸过小", false, 0, 0, 0)
				case !hw.opened() || hw.choice != c || hw.w != w2 || hw.h != h2:
					if err := hw.open(c, w2, h2, curFPS, adaptCtl.Quality()); err != nil {
						log.Printf("打开 %s 编码器失败: %v", c.codec, err)
						planIdx++
						if planIdx >= len(plan) {
							plan, planIdx = nil, -1
							sendEncoderInfo("jpeg", "编码器不可用: "+err.Error(), false, 0, 0, 0)
						}
					} else {
						sendStreamConfig(c.codec, w2, h2)
						sendEncoderInfo(c.codec, "", c.hardware, w2, h2, hw.enc.Bitrate())
						log.Printf("启用 %s 编码（硬件=%v）：%dx%d，目标码率 %d kbps",
							c.codec, c.hardware, w2, h2, hw.enc.Bitrate()/1024)
					}
				}
			}
			if hw.opened() {
				start := time.Now()
				chunks, key, err := hw.encode(frame)
				encDur := time.Since(start)
				if err != nil {
					log.Printf("%s 编码失败，切换到下一档: %v", hw.choice.codec, err)
					hw.close()
					planIdx++
					forceFull = true
					if planIdx >= len(plan) {
						plan, planIdx = nil, -1
						sendEncoderInfo("jpeg", "编码失败: "+err.Error(), false, 0, 0, 0)
					}
					continue
				}
				if len(chunks) == 0 {
					continue // 编码器还在缓冲，下一拍再取
				}
				writeStart := time.Now()
				size := 0
				for _, c := range chunks {
					payload := make([]byte, 1+len(c))
					if key {
						payload[0] = 1
					}
					copy(payload[1:], c)
					if err := sendVideo(&proto.Frame{Chan: proto.ChanVideo, Type: proto.VideoStreamChunk, Payload: payload}); err != nil {
						log.Printf("发送码流失败: %v", err)
						return
					}
					size += len(payload)
				}
				writeDur := time.Since(writeStart)
				st.frame(size, len(chunks), encDur, capDur)
				if !fpsLogged {
					fpsLogged = true
					log.Printf("首帧码流已发送 %dx%d，%d 块，采集 %.1f ms，编码 %.1f ms",
						hw.w, hw.h, len(chunks),
						float64(capDur)/float64(time.Millisecond), float64(encDur)/float64(time.Millisecond))
				}
				if !paused {
					adaptCtl.Observe(encDur+writeDur, time.Second/time.Duration(curFPS))
					if adaptCtl.FPS() != curFPS {
						applyFPS(adaptCtl.FPS())
						log.Printf("自适应调整采集帧率 -> %d fps", curFPS)
					}
				}
				continue
			}

			start := time.Now()
			begin, tiles, err := enc.Encode(frame, adaptCtl.Quality())
			encDur := time.Since(start)
			if err != nil {
				log.Printf("编码失败: %v", err)
				continue
			}
			if begin == nil {
				continue
			}
			writeStart := time.Now()
			if err := sendVideo(&proto.Frame{Chan: proto.ChanVideo, Type: proto.VideoFrameBegin, Payload: begin}); err != nil {
				log.Printf("发送帧头失败: %v", err)
				return
			}
			size := len(begin)
			for _, t := range tiles {
				if err := sendVideo(&proto.Frame{Chan: proto.ChanVideo, Type: proto.VideoFrameTile, Payload: t}); err != nil {
					log.Printf("发送画面失败: %v", err)
					return
				}
				size += len(t)
			}
			writeDur := time.Since(writeStart)
			st.frame(size, len(tiles), encDur, capDur)
			if !fpsLogged {
				fpsLogged = true
				log.Printf("首帧已发送 %dx%d，脏块 %d，采集 %.1f ms，编码 %.1f ms",
					frame.Width, frame.Height, len(tiles),
					float64(capDur)/float64(time.Millisecond), float64(encDur)/float64(time.Millisecond))
			}

			// 只用「编码+发送」耗时做自适应：采集等待（静态画面下最长 20ms）
			// 是空闲时间而非负载，计入会导致画质在静态桌面被误降到最低并来回抖动。
			if !paused {
				adaptCtl.Observe(encDur+writeDur, time.Second/time.Duration(curFPS))
				if adaptCtl.FPS() != curFPS {
					applyFPS(adaptCtl.FPS())
					log.Printf("自适应调整采集帧率 -> %d fps（JPEG 质量 %d）", curFPS, adaptCtl.Quality())
				}
			}

		case <-statsTicker.C:
			snap := st.sample()
			payload, _ := json.Marshal(struct {
				FPS         float64 `json:"fps"`
				KBps        float64 `json:"kbps"`
				CaptureMS   float64 `json:"captureMs"`
				EncodeMS    float64 `json:"encodeMs"`
				Drops       float64 `json:"drops"`
				Quality     int     `json:"quality"`
				Mode        string  `json:"mode"`
				CaptureMode string  `json:"captureMode"`
			}{
				FPS: snap.fps, KBps: snap.kbps, CaptureMS: snap.captureMS, EncodeMS: snap.encodeMS,
				Drops: snap.drops, Quality: adaptCtl.Quality(), Mode: hw.modeText(), CaptureMode: cap.Mode(),
			})
			if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlStats, Payload: payload}); err != nil {
				log.Printf("发送统计失败: %v", err)
				return
			}
			tickCount++
			if tickCount%5 == 0 {
				log.Printf("推流 %.1f fps | %.1f KB/s | 采集 %.1f ms | 编码 %.1f ms | 脏块 %.0f | 丢帧 %.0f/s",
					snap.fps, snap.kbps, snap.captureMS, snap.encodeMS, snap.tilesAvg, snap.drops)
			}

		case <-clipTicker.C:
			if allowed(proto.PermClipboard) && clipW.Changed() {
				if err := sendLocalClipboard(conn); err != nil {
					log.Printf("发送剪贴板失败: %v", err)
					return
				}
			}

		case <-lockTicker.C:
			tryUnlockLockedSession()
			// 锁屏/安全桌面下 DXGI 取不到画面，切 GDI 采集 Winlogon 桌面。
			name := inputDesktopName()
			cap.SetLocked(name != "" && name != "Default")
			// 显示器拔插/分辨率变化：目标屏还在就按新矩形重建，已消失则回退主显示器。
			list := capture.Displays()
			if displaySignature(list) != lastSig {
				target := displaySnapshot()
				found := false
				for _, d := range list {
					if capture.SameRect(d, target) {
						target = d
						found = true
						break
					}
				}
				if !found {
					target = capture.PrimaryDisplay()
				}
				applyDisplay(target)
			}
		}
	}
}

func readCtrl(conn proto.FrameConn, done chan<- error, clipW *clipboard.Watcher, dataAddr string, dyn *dvc.Hub,
	fpsCh, qualityCh chan<- int, audioCh chan<- bool, resizeCh chan<- [2]int, displayCh chan<- int,
	encoderCh chan<- [2]byte) {
	for {
		f, err := conn.ReadFrame()
		if err != nil {
			done <- err
			return
		}
		switch {
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlPing:
			if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlPong, Payload: f.Payload}); err != nil {
				done <- err
				return
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetFPS:
			if len(f.Payload) >= 2 {
				select {
				case fpsCh <- int(binary.BigEndian.Uint16(f.Payload[:2])):
				default:
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetQuality:
			if len(f.Payload) >= 1 {
				select {
				case qualityCh <- int(f.Payload[0]):
				default:
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetResolution:
			if len(f.Payload) >= 4 {
				select {
				case resizeCh <- [2]int{
					int(binary.BigEndian.Uint16(f.Payload[0:2])),
					int(binary.BigEndian.Uint16(f.Payload[2:4])),
				}:
				default:
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetEncoder:
			if len(f.Payload) >= 2 {
				select {
				case encoderCh <- [2]byte{f.Payload[0], f.Payload[1]}:
				default:
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetAudio:
			if len(f.Payload) >= 1 {
				on := f.Payload[0] != 0 && allowed(proto.PermAudio)
				select {
				case audioCh <- on:
				default:
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetPerms:
			if len(f.Payload) >= 1 {
				perms := uint32(f.Payload[0]) & proto.PermAll
				previous := sessionPerms.Swap(perms)
				if previous&proto.PermControl != 0 && perms&proto.PermControl == 0 {
					if err := input.ReleaseAll(); err != nil {
						log.Printf("收回控制权限时释放远程输入失败: %v", err)
					}
				}
				log.Printf("会话权限已更新: 0x%x", perms)
				if !allowed(proto.PermAudio) {
					select {
					case audioCh <- false:
					default:
					}
				}
				// 收回控制权限时同步撤掉隐私屏，避免目标机停在黑屏无法恢复。
				if !allowed(proto.PermControl) && PrivacyScreenActive() {
					go func() {
						SetPrivacyScreen(false)
						payload, _ := json.Marshal(proto.PrivacyResult{On: false, OK: true})
						_ = conn.WriteFrame(&proto.Frame{
							Chan: proto.ChanCtrl, Type: proto.CtrlPrivacyResult, Payload: payload,
						})
					}()
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetRate:
			if len(f.Payload) >= 4 {
				rate := int64(binary.BigEndian.Uint32(f.Payload[:4]))
				sessionRate.Store(rate)
				sessionLimiter.SetRate(int(rate))
				log.Printf("传输限速已更新: %d KB/s", rate)
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetDisplay:
			if len(f.Payload) >= 1 {
				select {
				case displayCh <- int(f.Payload[0]):
				default:
				}
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSetPrivacy:
			if len(f.Payload) >= 1 {
				on := f.Payload[0] != 0
				// 创建窗口与消息循环耗时不可控，放到独立协程避免阻塞心跳。
				go func() {
					ok, msg := false, ""
					if on && !allowed(proto.PermControl) {
						msg = "会话权限不足"
					} else {
						ok, msg = SetPrivacyScreen(on)
					}
					payload, _ := json.Marshal(proto.PrivacyResult{On: on, OK: ok, Message: msg})
					if err := conn.WriteFrame(&proto.Frame{
						Chan: proto.ChanCtrl, Type: proto.CtrlPrivacyResult, Payload: payload,
					}); err != nil {
						log.Printf("发送隐私屏结果失败: %v", err)
					}
				}()
			}
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlSysPrep:
			// 设置项较多且要执行命令，放到独立协程，避免阻塞输入/心跳。
			go func() {
				res := applySysPrep()
				payload, _ := json.Marshal(res)
				if err := conn.WriteFrame(&proto.Frame{
					Chan: proto.ChanCtrl, Type: proto.CtrlSysPrepResult, Payload: payload,
				}); err != nil {
					log.Printf("发送目标机设置结果失败: %v", err)
				}
			}()
		case f.Chan == proto.ChanCtrl && f.Type == proto.CtrlTool:
			handleToolRequest(conn, f.Payload)
		case f.Chan == proto.ChanDyn:
			dyn.HandleData(f.Payload)
		case f.Chan == proto.ChanCtrl && (f.Type == proto.CtrlDynOpen || f.Type == proto.CtrlDynAccept ||
			f.Type == proto.CtrlDynReject || f.Type == proto.CtrlDynClose):
			dyn.HandleControl(f.Type, f.Payload)
		case f.Chan == proto.ChanInput:
			handleInput(f)
		case f.Chan == proto.ChanClip && f.Type == proto.ClipText:
			if allowed(proto.PermClipboard) && clipboard.WriteText(string(f.Payload)) == nil {
				clipW.Mark()
			}
		case f.Chan == proto.ChanClip && f.Type == proto.ClipImage:
			if allowed(proto.PermClipboard) && clipboard.WriteImage(f.Payload) == nil {
				clipW.Mark()
			}
		case f.Chan == proto.ChanClip && f.Type == proto.ClipEmpty:
			if allowed(proto.PermClipboard) && clipboard.Clear() == nil {
				clipW.Mark()
			}
		case f.Chan == proto.ChanFile:
			if allowed(proto.PermFiles) {
				handleFileFrame(conn, f, dataAddr, clipW)
			}
		}
	}
}

// handleInput 把主控端下发的输入事件注入本机。坐标为当前推流图像像素坐标，
// 映射时以当前采集显示器为基准，多显示器下不会偏移到主屏。
func handleInput(f *proto.Frame) {
	if !allowed(proto.PermControl) {
		return
	}
	imgW, imgH := streamSize()
	d := displaySnapshot()
	m := input.Monitor{Left: d.Left, Top: d.Top, Width: d.Width, Height: d.Height}
	switch f.Type {
	case proto.InputReleaseAll:
		if err := input.ReleaseAll(); err != nil {
			log.Printf("控制端失焦时释放远程输入失败: %v", err)
		}
	case proto.InputSAS:
		log.Printf("收到 Ctrl+Alt+Del 请求")
		input.SendSAS()
		return
	case proto.InputMouseMove:
		if len(f.Payload) < 4 {
			return
		}
		_ = input.MouseMove(
			int(binary.BigEndian.Uint16(f.Payload[0:2])),
			int(binary.BigEndian.Uint16(f.Payload[2:4])),
			imgW, imgH, m,
		)
	case proto.InputMouseButton:
		if len(f.Payload) < 6 {
			return
		}
		_ = input.MouseButton(
			int(f.Payload[0]),
			f.Payload[1] != 0,
			int(binary.BigEndian.Uint16(f.Payload[2:4])),
			int(binary.BigEndian.Uint16(f.Payload[4:6])),
			imgW, imgH, m,
		)
	case proto.InputMouseWheel:
		if len(f.Payload) < 6 {
			return
		}
		_ = input.MouseWheel(
			int(int16(binary.BigEndian.Uint16(f.Payload[0:2]))),
			int(binary.BigEndian.Uint16(f.Payload[2:4])),
			int(binary.BigEndian.Uint16(f.Payload[4:6])),
			imgW, imgH, m,
		)
	case proto.InputKey:
		if len(f.Payload) < 4 {
			return
		}
		_ = input.Key(
			binary.BigEndian.Uint16(f.Payload[0:2]),
			f.Payload[2] != 0,
			f.Payload[3] != 0,
		)
	}
}

// displayListText 把显示器列表格式化为日志文本。
func displayListText(list []capture.Display) string {
	parts := make([]string, 0, len(list))
	for _, d := range list {
		tag := ""
		if d.Primary {
			tag = " 主"
		}
		parts = append(parts, fmt.Sprintf("#%d %dx%d（%d,%d）%s%s", d.Index, d.Width, d.Height, d.Left, d.Top, d.Name, tag))
	}
	return strings.Join(parts, "；")
}

// displaySignature 用矩形与主屏标记生成显示器配置指纹，用于发现拔插/分辨率变化。
func displaySignature(list []capture.Display) string {
	var b strings.Builder
	for _, d := range list {
		fmt.Fprintf(&b, "%d,%d,%dx%d,%t;", d.Left, d.Top, d.Width, d.Height, d.Primary)
	}
	return b.String()
}

// sendDisplays 把显示器列表与当前采集目标发给主控端。
func sendDisplays(conn proto.FrameConn, target capture.Display) {
	list := capture.Displays()
	out := proto.Displays{Items: make([]proto.DisplayInfo, 0, len(list))}
	for _, d := range list {
		out.Items = append(out.Items, proto.DisplayInfo{
			Index:   d.Index,
			Left:    d.Left,
			Top:     d.Top,
			Width:   d.Width,
			Height:  d.Height,
			Primary: d.Primary,
			Name:    d.Name,
		})
		if capture.SameRect(d, target) {
			out.Current = d.Index
		}
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return
	}
	_ = conn.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlDisplays, Payload: payload})
}
