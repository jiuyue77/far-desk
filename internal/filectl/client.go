// Package filectl 主控端文件面板客户端：封装远端盘符/目录浏览、文件操作与旁路传输协商。
//
// 所有方法均为阻塞调用，须在后台协程执行，进度通过回调上报。
package filectl

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/session"
	"fardesk/internal/xfer"
)

// Streams 并行传输流数
const Streams = 4

var (
	// ErrNoSession 尚未连接受控端
	ErrNoSession = errors.New("尚未连接受控端")
	// ErrTimeout 等待远端响应超时
	ErrTimeout = errors.New("等待远端响应超时")
	// ErrBusy 同类请求尚未完成
	ErrBusy = errors.New("上一个请求尚未完成")
)

// Progress 传输进度快照
type Progress struct {
	Done      int64
	Total     int64
	SpeedMBps float64
	Percent   float64
	// RemainingSec 预计剩余秒数（速度为 0 时为 0）
	RemainingSec float64
}

// ProgressFunc 传输进度回调（在调用方协程中触发）
type ProgressFunc func(Progress)

type event struct {
	typ     uint8
	payload []byte
}

// Client 文件面板客户端，一个会话对应一个实例。
type Client struct {
	sess *session.Viewer

	evCh chan event

	mu        sync.Mutex
	pending   map[uint8]chan []byte
	onXferEnd func(proto.FileXferEnd)
	active    *xfer.Transfer

	// xferMu 串行化所有传输：同一时刻只跑一个任务，避免响应通道互相挤占。
	xferMu sync.Mutex

	// conflictMu 保护同名冲突策略（rename / overwrite / skip）。
	conflictMu sync.Mutex
	conflict   string

	// res 会话级目标路径预留表：并发下载同名文件时避免两路写同一目标。
	res *xfer.Reservations

	id      atomic.Uint32
	closed  chan struct{}
	closeMu sync.Once
}

// SetConflict 设置同名冲突策略：rename（默认）/ overwrite / skip。
func (c *Client) SetConflict(policy string) {
	switch policy {
	case "rename", "overwrite", "skip":
	default:
		policy = "rename"
	}
	c.conflictMu.Lock()
	c.conflict = policy
	c.conflictMu.Unlock()
}

// SetReservations 设置会话级目标路径预留表，2 路并发下载同名文件时避免写同一目标。
func (c *Client) SetReservations(r *xfer.Reservations) {
	c.res = r
}

// Conflict 返回当前冲突策略。
func (c *Client) Conflict() string {
	c.conflictMu.Lock()
	defer c.conflictMu.Unlock()
	if c.conflict == "" {
		return "rename"
	}
	return c.conflict
}

// New 创建客户端并启动事件分发协程。
func New(sess *session.Viewer) *Client {
	c := &Client{
		sess:    sess,
		evCh:    make(chan event, 128),
		pending: make(map[uint8]chan []byte),
		closed:  make(chan struct{}),
	}
	go c.loop()
	return c
}

// OnFrame 供 session.Viewer.OnFile 挂载。
func (c *Client) OnFrame(typ uint8, payload []byte) {
	select {
	case c.evCh <- event{typ: typ, payload: payload}:
	case <-c.closed:
	}
}

// SetOnXferEnd 设置异步传输结束回调（未被请求等待的 FileMsgXferEnd）。
func (c *Client) SetOnXferEnd(fn func(proto.FileXferEnd)) {
	c.mu.Lock()
	c.onXferEnd = fn
	c.mu.Unlock()
}

// Close 停止事件分发协程。
func (c *Client) Close() {
	c.closeMu.Do(func() {
		close(c.closed)
	})
}

func (c *Client) loop() {
	for {
		select {
		case <-c.closed:
			return
		case ev := <-c.evCh:
			c.mu.Lock()
			ch := c.pending[ev.typ]
			cb := c.onXferEnd
			c.mu.Unlock()

			if ch != nil {
				select {
				case ch <- ev.payload:
				default:
				}
				continue
			}
			if ev.typ == proto.FileMsgXferEnd && cb != nil {
				var end proto.FileXferEnd
				if json.Unmarshal(ev.payload, &end) == nil {
					cb(end)
				}
			}
		}
	}
}

func (c *Client) nextID() uint32 { return c.id.Add(1) }

// expect 预留某个响应类型的接收通道。
// 通道留足缓冲：多客户端并发时每个客户端都会收到全部 file 通道消息，
// 按类型单槽缓冲会在「他人消息先到、自己的后到」时把自己的消息挤掉。
func (c *Client) expect(want uint8) (chan []byte, func(), error) {
	ch := make(chan []byte, 32)
	c.mu.Lock()
	if c.pending[want] != nil {
		c.mu.Unlock()
		return nil, nil, ErrBusy
	}
	c.pending[want] = ch
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		delete(c.pending, want)
		c.mu.Unlock()
	}, nil
}

func (c *Client) send(typ uint8, v interface{}) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.sess.Send(&proto.Frame{Chan: proto.ChanFile, Type: typ, Payload: payload})
	return nil
}

func (c *Client) wait(ch chan []byte, timeout time.Duration) ([]byte, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case p := <-ch:
		return p, nil
	case <-timer.C:
		return nil, ErrTimeout
	case <-c.closed:
		return nil, ErrNoSession
	}
}

// waitOr 在超时内等待一个可选的响应（用于续传偏移，缺失时按整文件传输）。
func (c *Client) waitOr(ch chan []byte, timeout time.Duration) ([]byte, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case p := <-ch:
		return p, true
	case <-timer.C:
		return nil, false
	case <-c.closed:
		return nil, false
	}
}

func (c *Client) request(typ uint8, v interface{}, want uint8, timeout time.Duration) ([]byte, error) {
	if !c.sess.IsActive() {
		return nil, ErrNoSession
	}
	ch, release, err := c.expect(want)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := c.send(typ, v); err != nil {
		return nil, err
	}
	return c.wait(ch, timeout)
}

// Drives 列出远端盘符。
func (c *Client) Drives() ([]proto.FileDrive, error) {
	payload, err := c.request(proto.FileMsgDrivesReq, struct{}{}, proto.FileMsgDrivesResp, 10*time.Second)
	if err != nil {
		return nil, err
	}
	var drives []proto.FileDrive
	if err := json.Unmarshal(payload, &drives); err != nil {
		return nil, fmt.Errorf("解析盘符失败: %w", err)
	}
	return drives, nil
}

// List 浏览远端目录。
func (c *Client) List(path string) (proto.FileListResp, error) {
	payload, err := c.request(proto.FileMsgListReq, proto.FileListReq{Path: path}, proto.FileMsgListResp, 10*time.Second)
	if err != nil {
		return proto.FileListResp{}, err
	}
	var resp proto.FileListResp
	if err := json.Unmarshal(payload, &resp); err != nil {
		return proto.FileListResp{}, fmt.Errorf("解析目录失败: %w", err)
	}
	if resp.Err != "" {
		return resp, errors.New(resp.Err)
	}
	return resp, nil
}

// Op 执行远端文件操作，op 取 mkdir / delete / rename / move。
func (c *Client) Op(op, path, dest string) error {
	payload, err := c.request(proto.FileMsgOpReq, proto.FileOpReq{Op: op, Path: path, Dest: dest}, proto.FileMsgOpResp, 30*time.Second)
	if err != nil {
		return err
	}
	var resp proto.FileOpResp
	if err := json.Unmarshal(payload, &resp); err != nil {
		return fmt.Errorf("解析操作结果失败: %w", err)
	}
	if !resp.OK {
		return errors.New(resp.Err)
	}
	return nil
}

// Download 下载远端文件或目录到本地目录。
func (c *Client) Download(remote, localDir string, fn ProgressFunc) (Progress, error) {
	if !c.sess.IsActive() {
		return Progress{}, ErrNoSession
	}
	abs, err := filepath.Abs(localDir)
	if err != nil {
		return Progress{}, fmt.Errorf("本地目录非法: %w", err)
	}
	progress, _, err := c.pull([]string{remote}, abs, fn)
	return progress, err
}

// PullClipboard 把远端剪贴板文件下载到本地暂存目录，返回可写入剪贴板的顶层路径。
func (c *Client) PullClipboard(offer proto.ClipFiles, fn ProgressFunc) ([]string, error) {
	if len(offer.Files) == 0 {
		return nil, errors.New("远端剪贴板没有文件")
	}
	base := xfer.ClipboardStagingBase()
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, fmt.Errorf("创建暂存目录失败: %w", err)
	}
	root, err := os.MkdirTemp(base, "job-")
	if err != nil {
		return nil, fmt.Errorf("创建暂存目录失败: %w", err)
	}
	sources := make([]string, 0, len(offer.Files))
	for _, f := range offer.Files {
		sources = append(sources, f.Path)
	}
	_, files, err := c.pull(sources, root, fn)
	if err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	return xfer.TopLevelPaths(files, root), nil
}

// pull 协商并接收远端文件到 targetDir。
func (c *Client) pull(sources []string, targetDir string, fn ProgressFunc) (Progress, []proto.XferFile, error) {
	c.xferMu.Lock()
	defer c.xferMu.Unlock()
	if !c.sess.IsActive() {
		return Progress{}, nil, ErrNoSession
	}

	id := c.nextID()
	token := xfer.NewToken()
	begin := proto.FileXferBegin{
		ID:        id,
		Direction: "download",
		Token:     token,
		Streams:   Streams,
		Sources:   sources,
		TargetDir: targetDir,
	}
	ready, ch, err := c.negotiate(begin)
	if err != nil {
		return Progress{}, nil, err
	}
	// 下载方向由本端决定同名处理：改名/跳过/覆盖后再协商续传偏移。
	policy := c.Conflict()
	ready.Files = xfer.ApplyConflictWith(ready.Files, policy, c.res)
	if policy == "rename" {
		// 传输结束后释放路径预留，后续任务可复用同名目标。
		defer c.res.ReleaseFiles(ready.Files)
	}
	if policy == "overwrite" {
		xfer.RemoveExisting(ready.Files)
	}
	if policy == "skip" {
		// 跳过项仍会由对端发来数据（接收端直接丢弃），把期望大小归零，
		// 避免总进度因跳过项永远到不了 100%。
		for i := range ready.Files {
			if ready.Files[i].Skip {
				ready.Files[i].Size = 0
			}
		}
	}
	// 下载方向 viewer 是接收方：扫描本地已存在文件，把续传偏移告知 agent。
	starts := xfer.ExistingStarts(ready.Files)
	_ = c.send(proto.FileMsgXferResume, proto.FileXferResume{ID: id, Starts: starts})
	t := c.sess.NewTransfer(id, token, xfer.RoleReceive, ready.Files, Streams, ch)
	t.SetStarts(starts)
	progress, err := c.runTransfer(t, fn)
	return progress, ready.Files, err
}

// Upload 上传本地文件或目录到远端目录。
func (c *Client) Upload(local, remoteDir string, fn ProgressFunc) (Progress, error) {
	if !c.sess.IsActive() {
		return Progress{}, ErrNoSession
	}
	files, err := xfer.Expand([]string{local}, remoteDir)
	if err != nil {
		return Progress{}, fmt.Errorf("读取本地文件失败: %w", err)
	}
	if len(files) == 0 {
		return Progress{}, errors.New("没有可上传的文件")
	}
	return c.push(files, "upload", fn)
}

// PushClipboard 把本地文件/目录传到目标机剪贴板暂存目录，agent 校验通过后写入剪贴板。
func (c *Client) PushClipboard(sources []string, fn ProgressFunc) (Progress, error) {
	files, err := c.expandRelative(sources)
	if err != nil {
		return Progress{}, err
	}
	return c.push(files, "clipup", fn)
}

// DropUpload 把拖入会话窗口的文件/目录上传到目标机桌面。
func (c *Client) DropUpload(sources []string, fn ProgressFunc) (Progress, error) {
	files, err := c.expandRelative(sources)
	if err != nil {
		return Progress{}, err
	}
	return c.push(files, "drop", fn)
}

// expandRelative 展开为相对目标路径（由 agent 决定落地根目录）。
func (c *Client) expandRelative(sources []string) ([]proto.XferFile, error) {
	if !c.sess.IsActive() {
		return nil, ErrNoSession
	}
	files, err := xfer.Expand(sources, "")
	if err != nil {
		return nil, fmt.Errorf("读取本地文件失败: %w", err)
	}
	if len(files) == 0 {
		return nil, errors.New("没有可上传的文件")
	}
	return files, nil
}

// push 协商并发送本地文件到目标机。
func (c *Client) push(files []proto.XferFile, direction string, fn ProgressFunc) (Progress, error) {
	c.xferMu.Lock()
	defer c.xferMu.Unlock()
	if !c.sess.IsActive() {
		return Progress{}, ErrNoSession
	}

	id := c.nextID()
	token := xfer.NewToken()
	begin := proto.FileXferBegin{
		ID:        id,
		Direction: direction,
		Token:     token,
		Streams:   Streams,
		Files:     files,
		Conflict:  c.Conflict(),
	}
	// 上传方向 agent 是接收方，会先回传续传偏移再回 Ready，需提前预留接收通道。
	resumeCh, releaseResume, err := c.expect(proto.FileMsgXferResume)
	if err != nil {
		return Progress{}, err
	}
	defer releaseResume()

	ready, ch, err := c.negotiate(begin)
	if err != nil {
		return Progress{}, err
	}

	// 远端接收完成会回 FileMsgXferEnd，需在开始传数据前预留接收通道。
	endCh, release, err := c.expect(proto.FileMsgXferEnd)
	if err != nil {
		c.sess.DropToken(token)
		return Progress{}, err
	}
	defer release()

	t := c.sess.NewTransfer(id, token, xfer.RoleSend, ready.Files, Streams, ch)
	if payload, ok := c.waitID(resumeCh, id, 2*time.Second); ok {
		var resume proto.FileXferResume
		if json.Unmarshal(payload, &resume) == nil {
			t.SetStarts(resume.Starts)
		}
	}
	progress, xerr := c.runTransfer(t, fn)
	if xerr != nil {
		return progress, xerr
	}

	if payload, ok := c.waitID(endCh, id, 30*time.Second); ok {
		var end proto.FileXferEnd
		if json.Unmarshal(payload, &end) == nil && !end.OK {
			return progress, errors.New(end.Err)
		}
	}
	// 数据已发完，远端结果未回不影响主流程。
	return progress, nil
}

// CancelTransfer 取消当前传输（拖拽上传/剪贴板同步）。
func (c *Client) CancelTransfer() {
	c.mu.Lock()
	t := c.active
	c.mu.Unlock()
	if t != nil {
		t.Cancel()
	}
}

// waitID 等待指定类型且 JSON 中 id 匹配的消息；并发传输时用于丢弃其它会话/任务的消息。
func (c *Client) waitID(ch chan []byte, id uint32, timeout time.Duration) ([]byte, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case payload := <-ch:
			var head struct {
				ID uint32 `json:"id"`
			}
			if json.Unmarshal(payload, &head) == nil && head.ID == id {
				return payload, true
			}
		case <-timer.C:
			return nil, false
		case <-c.closed:
			return nil, false
		}
	}
}

// negotiate 注册令牌、发送 XferBegin 并等待 XferReady。
func (c *Client) negotiate(begin proto.FileXferBegin) (proto.FileXferReady, chan proto.FrameConn, error) {
	ch := c.sess.RegisterToken(begin.Token, begin.Streams)
	readyCh, release, err := c.expect(proto.FileMsgXferReady)
	if err != nil {
		c.sess.DropToken(begin.Token)
		return proto.FileXferReady{}, nil, err
	}
	defer release()

	if err := c.send(proto.FileMsgXferBegin, begin); err != nil {
		c.sess.DropToken(begin.Token)
		return proto.FileXferReady{}, nil, err
	}
	payload, ok := c.waitID(readyCh, begin.ID, 20*time.Second)
	if !ok {
		c.sess.DropToken(begin.Token)
		return proto.FileXferReady{}, nil, fmt.Errorf("等待传输协商结果超时")
	}
	var ready proto.FileXferReady
	if err := json.Unmarshal(payload, &ready); err != nil {
		c.sess.DropToken(begin.Token)
		return proto.FileXferReady{}, nil, fmt.Errorf("解析协商结果失败: %w", err)
	}
	if !ready.OK {
		c.sess.DropToken(begin.Token)
		return proto.FileXferReady{}, nil, errors.New(ready.Err)
	}
	if len(ready.Files) == 0 {
		c.sess.DropToken(begin.Token)
		return proto.FileXferReady{}, nil, errors.New("没有可传输的文件")
	}
	return ready, ch, nil
}

func (c *Client) runTransfer(t *xfer.Transfer, fn ProgressFunc) (Progress, error) {
	c.mu.Lock()
	c.active = t
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.active = nil
		c.mu.Unlock()
	}()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-t.Done():
			p := snapshot(t)
			if fn != nil {
				fn(p)
			}
			return p, t.Err()
		case <-ticker.C:
			if fn != nil {
				fn(snapshot(t))
			}
		case <-c.closed:
			return snapshot(t), ErrNoSession
		}
	}
}

func snapshot(t *xfer.Transfer) Progress {
	p := Progress{
		Done:      t.Progress(),
		Total:     t.Total(),
		SpeedMBps: t.SpeedMBps(),
	}
	if p.Total > 0 {
		p.Percent = float64(p.Done) / float64(p.Total) * 100
	}
	if p.SpeedMBps > 0 && p.Total > p.Done {
		p.RemainingSec = float64(p.Total-p.Done) / (p.SpeedMBps * 1024 * 1024)
	}
	return p
}

// HumanBytes 人类可读的字节数。
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}
