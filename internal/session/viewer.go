// Package session 主控端会话处理：握手、视频帧接收与画布合成、输入/剪贴板发送、连接详情统计。
package session

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"fardesk/internal/dvc"
	"fardesk/internal/mf"
	"fardesk/internal/proto"
	"fardesk/internal/xfer"
)

// Details 连接详情（技术方案 §7.6）
type Details struct {
	Hostname string
	OS       string
	Agent    string
	// Caps 双方能力交集；0 表示旧受控端未上报能力位图，门控回退版本判断。
	Caps        proto.Caps
	Protocol    string // 实际传输方式：tcp / udp / quic
	Mode        string // 受控端选择的模式：tcp / udp / quic / auto
	RemoteAddr  string
	Width       int
	Height      int
	FPS         float64 // 最近一秒
	KBps        float64
	AgentFPS    float64
	AgentKBps   float64
	CaptureMode string
	AvgFPS      float64 // 整个会话
	AvgKBps     float64
	CaptureMS   float64
	DecodeMS    float64
	EncodeMS    float64
	RTTMS       float64
	// Drops 每秒因采集/编码超时被跳过的帧数
	Drops float64
	// EncodeMode 受控端上报的编码方式
	EncodeMode string
	// Quality 受控端当前 JPEG 质量
	Quality  int
	Duration time.Duration
	Bytes    int64
	Started  time.Time
}

// Supports 判断本次会话是否具备 bit；旧受控端未上报能力位图时回退版本门控。
func (d Details) Supports(bit proto.Caps, fallback func(string) bool) bool {
	return d.Caps.Supports(bit, d.Agent, fallback)
}

// Viewer 主控端会话
type Viewer struct {
	// Hub 全进程共用的文件传输数据通道，一个会话对应一个实例。
	Hub      *DataHub
	OnFrame  func(*image.RGBA)
	OnStatus func(string)
	// OnCursor echo 为 true 表示目标机这次位置变化就是本机下发的鼠标注入的回显。
	OnCursor func(x, y int, visible, echo bool)
	// OnClipboard 收到远端剪贴板文本
	OnClipboard func(string)
	// OnClipImage 收到远端剪贴板图片（PNG）
	OnClipImage func([]byte)
	// OnClipFiles 收到远端剪贴板文件清单
	OnClipFiles func(proto.ClipFiles)
	// OnClipEmpty 远端剪贴板已清空
	OnClipEmpty func()
	// OnDetails 每秒回调一次实时连接详情
	OnDetails func(Details)
	// OnEnd 会话结束回调（可写连接历史）
	OnEnd func(Details, error)
	// OnFile 收到 file 通道消息（目录浏览/文件操作/传输协商结果）
	OnFile func(typ uint8, payload []byte)
	// OnSysPrep 收到受控端一次性系统设置结果
	OnSysPrep func(proto.SysPrepResult)
	// OnDisplays 收到受控端显示器列表与当前采集目标
	OnDisplays func(proto.Displays)
	// OnAudioFormat 收到远端音频格式（PCM16），用于初始化播放设备
	OnAudioFormat func(rate, channels, bits int)
	// OnAudioPCM 收到一段远端 PCM16 数据
	OnAudioPCM func(pcm []byte)
	// OnPrivacyResult 收到受控端隐私屏开关结果
	OnPrivacyResult func(proto.PrivacyResult)
	// OnToolResult 收到远程工具箱操作结果
	OnToolResult func(proto.ToolResponse)
	// OnEncoderInfo 收到受控端编码方式切换结果（含回退到 JPEG 的原因）
	OnEncoderInfo func(proto.EncoderInfo)

	// Inbox 待发送的输入/剪贴板帧；由调用方初始化。无会话时写入会被丢弃。
	Inbox         chan *proto.Frame
	inputs        inputFrameQueue
	inputWake     chan struct{}
	inputWakeOnce sync.Once

	connMu sync.Mutex
	conn   proto.FrameConn
	active atomic.Bool
	// RateKBps 本端发送文件时的限速（KB/s），由主控端设置。
	RateKBps atomic.Int64
	// rateLimiter 会话级共享限速器：所有并发传输共用，0 表示不限速。
	rateOnce    sync.Once
	rateLimiter *xfer.Limiter

	// agentVer 受控端版本，用于能力判断（SetRemoteEncoder）。
	agentVer string
	// caps 双方能力交集；0 表示旧受控端未上报，能力门控回退版本判断。
	caps proto.Caps
	// 媒体旁路：视频与音频各自独立连接，控制连接只保留输入、光标与文件元数据。
	mediaMu      sync.Mutex
	mediaVideo   <-chan proto.FrameConn
	mediaAudio   <-chan proto.FrameConn
	mediaCleanup func()
	// decMask 本机解码能力：bit0=H.264，bit1=H.265。
	decMask uint8
	// dec 当前 H.264/H.265 码流的解码器；JPEG 路径为 nil。
	dec *mf.Decoder
	// streamCodec 当前码流编码名，空表示 JPEG 瓦片。
	streamCodec string
	// needKey 切换码流后要等到关键帧才开始解码，避免花屏。
	needKey bool
}

type agentStats struct {
	CaptureMS   float64 `json:"captureMs"`
	EncodeMS    float64 `json:"encodeMs"`
	FPS         float64 `json:"fps"`
	KBps        float64 `json:"kbps"`
	Drops       float64 `json:"drops"`
	Quality     int     `json:"quality"`
	Mode        string  `json:"mode"`
	CaptureMode string  `json:"captureMode"`
}

type connStats struct {
	mu          sync.Mutex
	started     time.Time
	lastRecv    time.Time
	totalFrames int64
	totalBytes  int64
	winFrames   int64
	winBytes    int64
	last        time.Time
	fps         float64
	kbps        float64
	agentFPS    float64
	agentKBps   float64
	captureMode string
	encodeMS    float64
	captureMS   float64
	decodeMS    float64
	rttMS       float64
	drops       float64
	quality     int
	mode        string
	w, h        int
}

// SetMediaStreams 登记本次会话的媒体连接交接通道与令牌注销函数。
// 须在 Handle 之前调用；旧受控端不走媒体旁路时保持为空。
func (v *Viewer) SetMediaStreams(video, audio <-chan proto.FrameConn, cleanup func()) {
	v.mediaMu.Lock()
	v.mediaVideo, v.mediaAudio, v.mediaCleanup = video, audio, cleanup
	v.mediaMu.Unlock()
}

// Handle 处理一个已完成握手的连接，阻塞直到断开。
// 同一会话只接受一条连接：常驻 agent 与下载运行的 agent 可能同时回连，后到者直接丢弃。
func (v *Viewer) Handle(c proto.FrameConn, hello *proto.Hello) error {
	defer c.Close()
	// 媒体令牌在握手阶段登记，重复连接也要注销，避免令牌与交接通道泄漏。
	v.mediaMu.Lock()
	mediaVideo, mediaAudio, mediaCleanup := v.mediaVideo, v.mediaAudio, v.mediaCleanup
	v.mediaMu.Unlock()
	if mediaCleanup != nil {
		defer mediaCleanup()
	}
	if !v.active.CompareAndSwap(false, true) {
		return fmt.Errorf("会话已建立，忽略重复连接")
	}

	started := time.Now()
	_ = c.SetDeadline(time.Time{})
	v.connMu.Lock()
	v.conn = c
	v.connMu.Unlock()
	v.status(fmt.Sprintf("已连接 %s [%s]", hello.Hostname, c.Method()))
	log.Printf("受控端已连接: host=%s os=%s agent=%s transport=%s addr=%s",
		hello.Hostname, hello.OS, hello.Agent, c.Method(), c.RemoteAddr())

	base := Details{
		Hostname:   hello.Hostname,
		OS:         hello.OS,
		Agent:      hello.Agent,
		Caps:       hello.Caps,
		Protocol:   c.Method(),
		Mode:       hello.Transport,
		RemoteAddr: c.RemoteAddr().String(),
		Started:    started,
	}
	st := &connStats{started: started, last: started, lastRecv: started}
	v.agentVer = hello.Agent
	v.caps = hello.Caps
	v.decMask = localDecoderMask()
	// 动态通道按能力交集门控；未置位时对端打开请求一律拒绝。
	dyn := dvc.New(func(f *proto.Frame) error { return c.WriteFrame(f) },
		v.caps.Has(proto.CapsDynamicChannel), dvc.SideViewer)
	defer dyn.Close()

	v.drainInbox()
	v.inputs.clear()
	v.inputWakeOnce.Do(func() { v.inputWake = make(chan struct{}, 1) })
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		v.writeLoop(c, done)
	}()
	go func() {
		defer wg.Done()
		v.detailsLoop(st, base, done)
	}()
	// 每秒发一次 PING 必有一帧 PONG 回包；超过 5 秒没收到任何控制帧说明对端已死，
	// 主动断开，避免界面停在最后一帧看起来像卡死。
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if st.silentFor() > 5*time.Second {
					log.Printf("控制连接超过 5 秒无响应，主动断开")
					_ = c.Close()
					return
				}
			}
		}
	}()
	// 媒体连接由 agent 反向拨号，握手完成后随时可能到达；断线后 agent 会重建。
	if mediaVideo != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v.mediaLoop(mediaVideo, MediaVideo, st, done)
		}()
	}
	if mediaAudio != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v.mediaLoop(mediaAudio, MediaAudio, st, done)
		}()
	}

	err := v.readLoop(c, st, dyn)
	// 先停掉媒体读取协程再释放解码器，避免它们仍在解帧时访问已关闭的解码器。
	close(done)
	wg.Wait()
	v.closeDecoder()
	v.inputs.clear()
	// 先清活动标记再回调 OnEnd：自动重连依赖「会话已结束」这一状态。
	v.active.Store(false)
	v.connMu.Lock()
	v.conn = nil
	v.connMu.Unlock()

	final := base
	final.Duration = time.Since(started)
	st.finalize(&final)
	if v.OnEnd != nil {
		v.OnEnd(final, err)
	}
	v.status("连接已断开")
	return err
}

func (v *Viewer) readLoop(c proto.FrameConn, st *connStats, dyn *dvc.Hub) error {
	vs := &videoState{}
	for {
		f, err := c.ReadFrame()
		if err != nil {
			return err
		}
		st.markRecv()
		st.addBytes(len(f.Payload))
		switch f.Chan {
		case proto.ChanCtrl:
			switch f.Type {
			case proto.CtrlPing:
				_ = c.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlPong, Payload: f.Payload})
			case proto.CtrlPong:
				if len(f.Payload) >= 8 {
					sent := int64(binary.BigEndian.Uint64(f.Payload[:8]))
					st.setRTT(float64(time.Since(time.Unix(0, sent))) / float64(time.Millisecond))
				}
			case proto.CtrlStats:
				var s agentStats
				if json.Unmarshal(f.Payload, &s) == nil {
					st.setStats(s)
				}
			case proto.CtrlSysPrepResult:
				var r proto.SysPrepResult
				if json.Unmarshal(f.Payload, &r) == nil && v.OnSysPrep != nil {
					v.OnSysPrep(r)
				}
			case proto.CtrlDisplays:
				var d proto.Displays
				if json.Unmarshal(f.Payload, &d) == nil && v.OnDisplays != nil {
					v.OnDisplays(d)
				}
			case proto.CtrlPrivacyResult:
				var r proto.PrivacyResult
				if json.Unmarshal(f.Payload, &r) == nil && v.OnPrivacyResult != nil {
					v.OnPrivacyResult(r)
				}
			case proto.CtrlToolResult:
				var r proto.ToolResponse
				if json.Unmarshal(f.Payload, &r) == nil && v.OnToolResult != nil {
					v.OnToolResult(r)
				}
			case proto.CtrlEncoderInfo:
				var info proto.EncoderInfo
				if json.Unmarshal(f.Payload, &info) == nil {
					if info.Codec == "jpeg" {
						v.closeDecoder()
					}
					log.Printf("受控端编码方式: %s（硬件=%v）%s", info.Codec, info.Hardware, info.Reason)
					if v.OnEncoderInfo != nil {
						v.OnEncoderInfo(info)
					}
				}
			case proto.CtrlDynOpen, proto.CtrlDynAccept, proto.CtrlDynReject, proto.CtrlDynClose:
				dyn.HandleControl(f.Type, f.Payload)
			}
		case proto.ChanVideo:
			v.handleVideoFrame(f, st, vs)
		case proto.ChanCursor:
			if f.Type == proto.CursorPos && len(f.Payload) >= 5 && v.OnCursor != nil {
				x := int(binary.BigEndian.Uint16(f.Payload[0:2]))
				y := int(binary.BigEndian.Uint16(f.Payload[2:4]))
				echo := len(f.Payload) >= 6 && f.Payload[5]&proto.CursorFlagEcho != 0
				v.OnCursor(x, y, f.Payload[4] != 0, echo)
			}
		case proto.ChanClip:
			switch f.Type {
			case proto.ClipText:
				if v.OnClipboard != nil {
					v.OnClipboard(string(f.Payload))
				}
			case proto.ClipImage:
				if v.OnClipImage != nil {
					v.OnClipImage(f.Payload)
				}
			case proto.ClipFilesOffer:
				if v.OnClipFiles != nil {
					var offer proto.ClipFiles
					if json.Unmarshal(f.Payload, &offer) == nil {
						v.OnClipFiles(offer)
					}
				}
			case proto.ClipEmpty:
				if v.OnClipEmpty != nil {
					v.OnClipEmpty()
				}
			}
		case proto.ChanFile:
			if v.OnFile != nil {
				v.OnFile(f.Type, f.Payload)
			}
		case proto.ChanAudio:
			v.handleAudioFrame(f)
		case proto.ChanDyn:
			dyn.HandleData(f.Payload)
		}
	}
}

// videoState 一条视频来源的组帧状态。
// 控制连接与媒体连接各自持有独立状态，避免两路并发时瓦片拼到同一画布。
type videoState struct {
	canvas        *image.RGBA
	pending       int
	decodeStarted time.Time
}

// handleVideoFrame 处理 JPEG 瓦片组帧与 H.264/H.265 码流解码。
func (v *Viewer) handleVideoFrame(f *proto.Frame, st *connStats, vs *videoState) {
	if f.Chan != proto.ChanVideo {
		return
	}
	switch f.Type {
	case proto.VideoFrameBegin:
		w, h, count, err := parseBegin(f.Payload)
		if err != nil {
			log.Printf("帧头解析失败: %v", err)
			return
		}
		if vs.canvas == nil || vs.canvas.Rect.Dx() != w || vs.canvas.Rect.Dy() != h {
			vs.canvas = image.NewRGBA(image.Rect(0, 0, w, h))
		}
		vs.pending = count
		vs.decodeStarted = time.Now()
	case proto.VideoFrameTile:
		if vs.canvas == nil {
			return
		}
		x, y, w, h, data, err := parseTile(f.Payload)
		if err != nil {
			log.Printf("瓦片解析失败: %v", err)
			return
		}
		if x+w > vs.canvas.Rect.Dx() || y+h > vs.canvas.Rect.Dy() {
			return
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			log.Printf("JPEG 解码失败: %v", err)
		} else {
			draw.Draw(vs.canvas, image.Rect(x, y, x+w, y+h), img, img.Bounds().Min, draw.Src)
		}
		if vs.pending > 0 {
			vs.pending--
		}
		if vs.pending == 0 {
			if !vs.decodeStarted.IsZero() {
				st.setDecode(float64(time.Since(vs.decodeStarted)) / float64(time.Millisecond))
			}
			st.addFrame(vs.canvas.Rect.Dx(), vs.canvas.Rect.Dy())
			if v.OnFrame != nil {
				v.OnFrame(cloneRGBA(vs.canvas))
			}
		}
	case proto.VideoStreamConfig:
		v.applyStreamConfig(f.Payload)
	case proto.VideoStreamChunk:
		started := time.Now()
		v.decodeChunk(st, f.Payload)
		st.setDecode(float64(time.Since(started)) / float64(time.Millisecond))
	}
}

// handleAudioFrame 处理音频格式与 PCM 数据。
func (v *Viewer) handleAudioFrame(f *proto.Frame) {
	if f.Chan != proto.ChanAudio {
		return
	}
	switch f.Type {
	case proto.AudioFormat:
		if len(f.Payload) >= 8 && v.OnAudioFormat != nil {
			v.OnAudioFormat(
				int(binary.BigEndian.Uint32(f.Payload[0:4])),
				int(binary.BigEndian.Uint16(f.Payload[4:6])),
				int(binary.BigEndian.Uint16(f.Payload[6:8])))
		}
	case proto.AudioPCM:
		if v.OnAudioPCM != nil {
			v.OnAudioPCM(f.Payload)
		}
	}
}

// mediaLoop 接收媒体旁路连接：一条连接断开后等待受控端重建，期间该路丢帧。
func (v *Viewer) mediaLoop(ch <-chan proto.FrameConn, kind MediaKind, st *connStats, done <-chan struct{}) {
	vs := &videoState{}
	for {
		select {
		case <-done:
			return
		case c, ok := <-ch:
			if !ok {
				return
			}
			v.readMediaConn(c, kind, st, vs, done)
		}
	}
}

// readMediaConn 读取一条媒体连接直到断开；本协程独享该路的组帧状态。
func (v *Viewer) readMediaConn(c proto.FrameConn, kind MediaKind, st *connStats, vs *videoState, done <-chan struct{}) {
	stop := make(chan struct{})
	defer close(stop)
	// 会话结束时控制连接先断开，这里主动关闭媒体连接解除 ReadFrame 阻塞。
	go func() {
		select {
		case <-done:
			_ = c.Close()
		case <-stop:
		}
	}()
	defer c.Close()
	_ = c.SetDeadline(time.Time{})
	for {
		f, err := c.ReadFrame()
		if err != nil {
			return
		}
		st.addBytes(len(f.Payload))
		switch kind {
		case MediaVideo:
			v.handleVideoFrame(f, st, vs)
		case MediaAudio:
			v.handleAudioFrame(f)
		}
	}
}

// writeLoop 发送输入/剪贴板事件，并每秒发一次 PING 测量 RTT
func cloneRGBA(src *image.RGBA) *image.RGBA {
	dst := image.NewRGBA(src.Rect)
	copy(dst.Pix, src.Pix)
	return dst
}

func (v *Viewer) writeLoop(c proto.FrameConn, done <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		default:
		}
		if f := v.inputs.pop(); f != nil {
			if err := c.WriteFrame(f); err != nil {
				_ = c.Close()
				return
			}
			continue
		}
		select {
		case <-done:
			return
		case f := <-v.Inbox:
			if f == nil {
				continue
			}
			if err := c.WriteFrame(f); err != nil {
				_ = c.Close()
				return
			}
		case <-v.inputWake:
			// The next loop iteration sends queued input before lower-priority frames.
		case <-ticker.C:
			buf := make([]byte, 8)
			binary.BigEndian.PutUint64(buf, uint64(time.Now().UnixNano()))
			if err := c.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlPing, Payload: buf}); err != nil {
				_ = c.Close()
				return
			}
		}
	}
}

func (v *Viewer) detailsLoop(st *connStats, base Details, done <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for tick := 1; ; tick++ {
		select {
		case <-done:
			return
		case <-ticker.C:
			st.sample()
			if v.OnDetails == nil {
				continue
			}
			d := base
			d.Started = st.started
			d.Duration = time.Since(st.started)
			st.apply(&d)
			// 每 5 秒把受控端上报的推流指标写进日志：帧率上不去时，
			// 只有采集/编码/解码/丢帧这几项能说明瓶颈在哪一端。
			if tick%5 == 0 {
				log.Printf("会话指标 %s %dx%d fps=%.1f(受控端 %.1f) %.0fKB/s 采集=%.1fms 编码=%.1fms 解码=%.1fms 丢帧=%.1f/s q=%d rtt=%.1fms",
					d.EncodeMode, d.Width, d.Height, d.FPS, d.AgentFPS, d.KBps,
					d.CaptureMS, d.EncodeMS, d.DecodeMS, d.Drops, d.Quality, d.RTTMS)
			}
			v.OnDetails(d)
		}
	}
}

// Send 非阻塞投递一帧（输入/剪贴板），无会话或队列满时丢弃
func (v *Viewer) Send(f *proto.Frame) {
	if v.Inbox == nil {
		return
	}
	if f != nil && f.Chan == proto.ChanInput {
		v.inputWakeOnce.Do(func() { v.inputWake = make(chan struct{}, 1) })
		v.inputs.push(f)
		select {
		case v.inputWake <- struct{}{}:
		default:
		}
		return
	}
	select {
	case v.Inbox <- f:
	default:
	}
}

// SetRemoteFPS 请求受控端调整采集帧率（0 表示暂停），用于文件传输期间让出带宽。
func (v *Viewer) SetRemoteFPS(fps int) {
	if !v.active.Load() {
		return
	}
	if fps < 0 {
		fps = 0
	}
	if fps > 120 {
		fps = 120
	}
	buf := make([]byte, 2)
	binary.BigEndian.PutUint16(buf, uint16(fps))
	v.sendCtrl(proto.CtrlSetFPS, buf)
}

// SetRemoteAudio 请求受控端开启/关闭系统声音环回采集。
func (v *Viewer) SetRemoteAudio(on bool) {
	if !v.active.Load() {
		return
	}
	b := byte(0)
	if on {
		b = 1
	}
	v.sendCtrl(proto.CtrlSetAudio, []byte{b})
}

// SetRemotePrivacy 请求受控端开启/关闭隐私屏（目标机本地屏幕遮罩）。
func (v *Viewer) SetRemotePrivacy(on bool) {
	if !v.active.Load() {
		return
	}
	b := byte(0)
	if on {
		b = 1
	}
	v.sendCtrl(proto.CtrlSetPrivacy, []byte{b})
}

// SendTool 发送远程工具箱操作请求，结果通过 OnToolResult 回调返回。
func (v *Viewer) SendTool(req proto.ToolRequest) {
	if !v.active.Load() {
		return
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return
	}
	v.sendCtrl(proto.CtrlTool, payload)
}

// SetRemoteResolution 请求受控端按目标分辨率等比缩放推流，0,0 表示恢复原始分辨率。
func (v *Viewer) SetRemoteResolution(w, h int) {
	if !v.active.Load() {
		return
	}
	if w < 0 {
		w = 0
	}
	if h < 0 {
		h = 0
	}
	if w > 65535 {
		w = 65535
	}
	if h > 65535 {
		h = 65535
	}
	buf := make([]byte, 4)
	binary.BigEndian.PutUint16(buf[0:2], uint16(w))
	binary.BigEndian.PutUint16(buf[2:4], uint16(h))
	v.sendCtrl(proto.CtrlSetResolution, buf)
}

// SetRemoteQuality 运行时切换受控端基础 JPEG 质量，立即生效。
func (v *Viewer) SetRemoteQuality(q int) {
	if !v.active.Load() {
		return
	}
	if q < 1 {
		q = 1
	}
	if q > 100 {
		q = 100
	}
	v.sendCtrl(proto.CtrlSetQuality, []byte{byte(q)})
}

// RequestSysPrep 请求受控端一次性解锁空密码网络登录、远程 UAC 令牌过滤
// 与管理共享。受控端完成后回 CtrlSysPrepResult。
func (v *Viewer) RequestSysPrep() {
	if !v.active.Load() {
		return
	}
	v.sendCtrl(proto.CtrlSysPrep, nil)
}

// SetRemoteDisplay 请求受控端切换采集显示器（多显示器目标机）。
func (v *Viewer) SetRemoteDisplay(index int) {
	if !v.active.Load() {
		return
	}
	if index < 0 {
		index = 0
	}
	if index > 255 {
		index = 255
	}
	v.sendCtrl(proto.CtrlSetDisplay, []byte{byte(index)})
}

// SetRemotePerms 运行时收回或恢复受控端权限（agent 端强制生效）。
func (v *Viewer) SetRemotePerms(bits uint32) {
	if !v.active.Load() {
		return
	}
	v.sendCtrl(proto.CtrlSetPerms, []byte{byte(bits & proto.PermAll)})
}

// SetRateLimit 设置本端发送文件时的限速（KB/s），0 表示不限。
// 同一会话的所有并发传输共享该速率。
func (v *Viewer) SetRateLimit(kbps int) {
	if kbps < 0 {
		kbps = 0
	}
	v.RateKBps.Store(int64(kbps))
	v.sharedLimiter().SetRate(kbps)
}

// sharedLimiter 返回会话级共享限速器（惰性创建）。
func (v *Viewer) sharedLimiter() *xfer.Limiter {
	v.rateOnce.Do(func() {
		v.rateLimiter = xfer.NewLimiter(int(v.RateKBps.Load()))
	})
	return v.rateLimiter
}

// SetRemoteRate 设置受控端发送文件时的限速（KB/s），0 表示不限。
func (v *Viewer) SetRemoteRate(kbps int) {
	if !v.active.Load() {
		return
	}
	if kbps < 0 {
		kbps = 0
	}
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, uint32(kbps))
	v.sendCtrl(proto.CtrlSetRate, buf)
}

// SetRemoteEncoder 请求受控端使用自动编码（硬件 H.264/H.265 优先）或强制 JPEG。
// 旧受控端不支持该指令，直接忽略。
func (v *Viewer) SetRemoteEncoder(mode string) {
	if !v.active.Load() || !v.caps.Supports(proto.CapsHardwareCodec, v.agentVer, proto.SupportHardwareCodec) {
		return
	}
	m := uint8(1)
	if mode == "jpeg" {
		m = 0
	}
	v.sendCtrl(proto.CtrlSetEncoder, []byte{m, v.decMask})
}

// ViewerCaps 主控端能力集：协议基础能力 + 本机解码器支持的编码。
func ViewerCaps() proto.Caps {
	caps := proto.ViewerCaps()
	mask := localDecoderMask()
	if mask&1 != 0 {
		caps |= proto.CapsH264
	}
	if mask&2 != 0 {
		caps |= proto.CapsH265
	}
	if mask != 0 {
		// 没有可用解码器时不声明码流能力，受控端继续走 JPEG。
		caps |= proto.CapsHardwareCodec
	}
	return caps
}

// 解码器探测结果在进程内不变，缓存避免每次握手重复枚举 MFT。
var (
	decMaskOnce sync.Once
	decMaskVal  uint8
)

// localDecoderMask 探测本机可用的解码器，供受控端选择码流格式。
func localDecoderMask() uint8 {
	decMaskOnce.Do(func() {
		for _, c := range mf.ProbeDecoders() {
			switch c {
			case "h264":
				decMaskVal |= 1
			case "hevc":
				decMaskVal |= 2
			}
		}
	})
	return decMaskVal
}

// applyStreamConfig 受控端切换码流格式：重建解码器并等待关键帧。
func (v *Viewer) applyStreamConfig(p []byte) {
	if len(p) < 5 {
		return
	}
	codec := mf.CodecName(p[0])
	w := int(binary.BigEndian.Uint16(p[1:3]))
	h := int(binary.BigEndian.Uint16(p[3:5]))
	v.closeDecoder()
	if codec == "" || w < 16 || h < 16 {
		v.requestJPEG("码流配置非法")
		return
	}
	dec, err := mf.OpenDecoder(codec, w, h, nil)
	if err != nil {
		log.Printf("打开 %s 解码器失败: %v", codec, err)
		v.requestJPEG(err.Error())
		return
	}
	v.dec, v.streamCodec, v.needKey = dec, codec, true
	log.Printf("受控端切换为 %s 码流：%dx%d", codec, w, h)
}

// decodeChunk 解码一块 Annex-B 码流，解出画面后按原有渲染路径回调。
func (v *Viewer) decodeChunk(st *connStats, p []byte) {
	if v.dec == nil || len(p) < 2 {
		return
	}
	key := p[0]&1 != 0
	if v.needKey && !key {
		return
	}
	if key {
		v.needKey = false
	}
	img, err := v.dec.Decode(p[1:], key)
	if err != nil {
		log.Printf("解码 %s 码流失败: %v", v.streamCodec, err)
		v.closeDecoder()
		v.requestJPEG(err.Error())
		return
	}
	if img == nil {
		return
	}
	st.addFrame(img.Rect.Dx(), img.Rect.Dy())
	if v.OnFrame != nil {
		v.OnFrame(cloneRGBA(img))
	}
}

func (v *Viewer) closeDecoder() {
	if v.dec != nil {
		v.dec.Close()
		v.dec = nil
	}
	v.streamCodec = ""
	v.needKey = false
}

// requestJPEG 通知受控端回退 JPEG，并声明本机不再解码码流。
func (v *Viewer) requestJPEG(reason string) {
	if v.OnEncoderInfo != nil {
		v.OnEncoderInfo(proto.EncoderInfo{Codec: "jpeg", Reason: reason})
	}
	v.sendCtrl(proto.CtrlSetEncoder, []byte{0, 0})
}

// sendCtrl 直接写控制帧，避免输入队列拥塞时丢失画质/音频设置。
func (v *Viewer) sendCtrl(typ uint8, payload []byte) {
	v.connMu.Lock()
	c := v.conn
	v.connMu.Unlock()
	if c == nil {
		return
	}
	_ = c.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: typ, Payload: payload})
}

// Disconnect 主动断开当前会话（可在任意协程调用）。
func (v *Viewer) Disconnect() {
	v.connMu.Lock()
	c := v.conn
	v.connMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (v *Viewer) drainInbox() {
	if v.Inbox == nil {
		return
	}
	for {
		select {
		case <-v.Inbox:
		default:
			return
		}
	}
}

func (v *Viewer) status(s string) {
	if v.OnStatus != nil {
		v.OnStatus(s)
	}
}

func (s *connStats) addFrame(w, h int) {
	s.mu.Lock()
	s.totalFrames++
	s.winFrames++
	if w > 0 && h > 0 {
		s.w, s.h = w, h
	}
	s.mu.Unlock()
}

func (s *connStats) addBytes(n int) {
	s.mu.Lock()
	s.totalBytes += int64(n)
	s.winBytes += int64(n)
	s.mu.Unlock()
}

func (s *connStats) markRecv() {
	s.mu.Lock()
	s.lastRecv = time.Now()
	s.mu.Unlock()
}

func (s *connStats) silentFor() time.Duration {
	s.mu.Lock()
	d := time.Since(s.lastRecv)
	s.mu.Unlock()
	return d
}

func (s *connStats) setStats(a agentStats) {
	s.mu.Lock()
	s.agentFPS = a.FPS
	s.agentKBps = a.KBps
	s.captureMode = a.CaptureMode
	s.captureMS = a.CaptureMS
	s.encodeMS = a.EncodeMS
	s.drops = a.Drops
	s.quality = a.Quality
	s.mode = a.Mode
	s.mu.Unlock()
}

func (s *connStats) setRTT(v float64) {
	s.mu.Lock()
	s.rttMS = v
	s.mu.Unlock()
}

func (s *connStats) setDecode(v float64) {
	s.mu.Lock()
	s.decodeMS = v
	s.mu.Unlock()
}

// sample 每秒采样一次实时帧率/码率
func (s *connStats) sample() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if elapsed := now.Sub(s.last).Seconds(); elapsed > 0 {
		s.fps = float64(s.winFrames) / elapsed
		s.kbps = float64(s.winBytes) / elapsed / 1024
	}
	s.winFrames, s.winBytes = 0, 0
	s.last = now
}

func (s *connStats) apply(d *Details) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.FPS, d.KBps = s.fps, s.kbps
	d.AgentFPS, d.AgentKBps = s.agentFPS, s.agentKBps
	d.CaptureMode = s.captureMode
	d.CaptureMS = s.captureMS
	d.DecodeMS = s.decodeMS
	d.EncodeMS, d.RTTMS = s.encodeMS, s.rttMS
	d.Drops, d.Quality, d.EncodeMode = s.drops, s.quality, s.mode
	d.Width, d.Height = s.w, s.h
	d.Bytes = s.totalBytes
}

func (s *connStats) finalize(d *Details) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if elapsed := time.Since(s.started).Seconds(); elapsed > 0 {
		d.AvgFPS = float64(s.totalFrames) / elapsed
		d.AvgKBps = float64(s.totalBytes) / elapsed / 1024
	}
	d.FPS, d.KBps = s.fps, s.kbps
	d.AgentFPS, d.AgentKBps = s.agentFPS, s.agentKBps
	d.CaptureMode = s.captureMode
	d.CaptureMS = s.captureMS
	d.DecodeMS = s.decodeMS
	d.EncodeMS, d.RTTMS = s.encodeMS, s.rttMS
	d.Drops, d.Quality, d.EncodeMode = s.drops, s.quality, s.mode
	d.Width, d.Height = s.w, s.h
	d.Bytes = s.totalBytes
}

func parseBegin(p []byte) (w, h, count int, err error) {
	const header = 12
	if len(p) < header {
		return 0, 0, 0, fmt.Errorf("帧头长度不足: %d", len(p))
	}
	w = int(binary.BigEndian.Uint16(p[0:2]))
	h = int(binary.BigEndian.Uint16(p[2:4]))
	count = int(binary.BigEndian.Uint16(p[10:12]))
	if w <= 0 || h <= 0 || count <= 0 {
		return 0, 0, 0, fmt.Errorf("帧头数值非法: %dx%d count=%d", w, h, count)
	}
	return w, h, count, nil
}

func parseTile(p []byte) (x, y, w, h int, data []byte, err error) {
	if len(p) < 8 {
		return 0, 0, 0, 0, nil, fmt.Errorf("瓦片头长度不足: %d", len(p))
	}
	x = int(binary.BigEndian.Uint16(p[0:2]))
	y = int(binary.BigEndian.Uint16(p[2:4]))
	w = int(binary.BigEndian.Uint16(p[4:6]))
	h = int(binary.BigEndian.Uint16(p[6:8]))
	data = p[8:]
	if w <= 0 || h <= 0 || len(data) == 0 {
		return 0, 0, 0, 0, nil, fmt.Errorf("瓦片数据非法")
	}
	return x, y, w, h, data, nil
}
