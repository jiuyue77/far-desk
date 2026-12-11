// Package dvc 实现 FDP 动态通道框架：固定通道之外的能力按通道名协商，
// 数据统一经 ChanDyn 承载。通道 ID 由发起方分配，未声明的 ID 一律忽略。
package dvc

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"fardesk/internal/proto"
)

const (
	// MaxChannels 单会话同时打开的通道上限，避免对端无限申请资源。
	MaxChannels = 32
	// FrameBuffer 单通道接收队列长度，满时丢帧以免拖住会话读取协程。
	FrameBuffer = 64
	// openTimeout 打开请求等待对端响应的最长时间。
	openTimeout = 10 * time.Second
)

// Side 本端角色：通道 ID 由发起方分配，主控端用奇数、受控端用偶数，
// 避免两端同时打开时分配到同一个 ID。
type Side uint8

const (
	SideViewer Side = iota
	SideAgent
)

// Channel 一条已打开的动态通道。
type Channel struct {
	ID    uint16
	Name  string
	Attrs map[string]string

	hub    *Hub
	frames chan *proto.Frame
	done   chan struct{}

	mu     sync.Mutex
	closed bool
}

// Send 发送一条通道消息；通道已关闭时返回错误。
func (c *Channel) Send(typ uint8, data []byte) error {
	select {
	case <-c.done:
		return fmt.Errorf("动态通道 %s 已关闭", c.Name)
	default:
	}
	return c.hub.write(&proto.Frame{Chan: proto.ChanDyn, Payload: proto.EncodeDyn(c.ID, typ, data)})
}

// Frames 接收对端数据，通道关闭时随之关闭。
func (c *Channel) Frames() <-chan *proto.Frame { return c.frames }

// Close 关闭通道并通知对端。
func (c *Channel) Close() error {
	c.hub.closeChannel(c, true)
	return nil
}

// deliver 投递一条对端数据；队列满时丢帧。
func (c *Channel) deliver(typ uint8, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.frames <- &proto.Frame{Chan: proto.ChanDyn, Type: typ, Payload: data}:
	default:
	}
}

// closeLocal 关闭本端视图，可重复调用。
func (c *Channel) closeLocal() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	close(c.done)
	close(c.frames)
}

type pendingOpen struct {
	name  string
	attrs map[string]string
	ready chan openResult
}

type openResult struct {
	ch  *Channel
	err error
}

// Hub 一个会话的动态通道注册表，除回调外的方法均可并发调用。
// OnChannel / Accept 须在会话开始前设置，回调内不要阻塞。
type Hub struct {
	write   func(*proto.Frame) error
	enabled bool
	nextID  uint16

	// OnChannel 对端打开并接受成功后的回调。
	OnChannel func(*Channel)
	// Accept 决定是否接受对端打开的通道；nil 表示本端未实现任何通道。
	Accept func(name string, attrs map[string]string) bool

	mu       sync.Mutex
	channels map[uint16]*Channel
	names    map[string]*Channel
	pending  map[uint16]*pendingOpen
	closed   bool
}

// New 创建通道注册表；enabled 由双方能力位图交集决定，未置位时拒绝一切打开。
func New(write func(*proto.Frame) error, enabled bool, side Side) *Hub {
	first := uint16(1)
	if side == SideAgent {
		first = 2
	}
	return &Hub{
		write:    write,
		enabled:  enabled,
		nextID:   first,
		channels: make(map[uint16]*Channel),
		names:    make(map[string]*Channel),
		pending:  make(map[uint16]*pendingOpen),
	}
}

// Open 打开一条命名的动态通道，阻塞到对端接受或拒绝。
// 只能在会话读取协程之外调用，避免与 Accept 回调互等。
func (h *Hub) Open(name string, attrs map[string]string) (*Channel, error) {
	if name == "" {
		return nil, fmt.Errorf("动态通道名不能为空")
	}
	h.mu.Lock()
	var err error
	switch {
	case !h.enabled:
		err = fmt.Errorf("双方未协商动态通道")
	case h.closed:
		err = fmt.Errorf("会话已结束")
	case h.names[name] != nil:
		err = fmt.Errorf("动态通道 %s 已打开", name)
	case len(h.channels)+len(h.pending) >= MaxChannels:
		err = fmt.Errorf("动态通道数已达上限 %d", MaxChannels)
	}
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	id := h.allocIDLocked()
	if id == 0 {
		h.mu.Unlock()
		return nil, fmt.Errorf("动态通道 ID 分配失败")
	}
	p := &pendingOpen{name: name, attrs: attrs, ready: make(chan openResult, 1)}
	h.pending[id] = p
	h.mu.Unlock()

	payload, _ := json.Marshal(proto.DynOpen{ID: id, Name: name, Attrs: attrs})
	if err := h.write(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlDynOpen, Payload: payload}); err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return nil, err
	}

	select {
	case res := <-p.ready:
		return res.ch, res.err
	case <-time.After(openTimeout):
		h.mu.Lock()
		_, waiting := h.pending[id]
		delete(h.pending, id)
		h.mu.Unlock()
		if waiting {
			// 超时后对端仍可能接受：补发关闭，避免留下半开通道。
			h.reply(proto.CtrlDynClose, id, "")
		}
		return nil, fmt.Errorf("动态通道 %s 打开超时", name)
	}
}

// HandleControl 处理动态通道控制消息；其他类型忽略。
func (h *Hub) HandleControl(typ uint8, payload []byte) {
	switch typ {
	case proto.CtrlDynOpen:
		h.handleOpen(payload)
	case proto.CtrlDynAccept:
		h.handleReply(payload, true)
	case proto.CtrlDynReject:
		h.handleReply(payload, false)
	case proto.CtrlDynClose:
		h.handleClose(payload)
	}
}

// HandleData 处理 ChanDyn 数据帧；未声明的通道 ID 一律忽略。
func (h *Hub) HandleData(payload []byte) {
	id, typ, data, ok := proto.DecodeDyn(payload)
	if !ok {
		return
	}
	h.mu.Lock()
	ch := h.channels[id]
	h.mu.Unlock()
	if ch == nil {
		return
	}
	ch.deliver(typ, data)
}

// Close 会话结束时释放全部通道并唤醒等待中的 Open。
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	channels := make([]*Channel, 0, len(h.channels))
	for _, ch := range h.channels {
		channels = append(channels, ch)
	}
	pending := h.pending
	h.channels = make(map[uint16]*Channel)
	h.names = make(map[string]*Channel)
	h.pending = make(map[uint16]*pendingOpen)
	h.mu.Unlock()

	for _, ch := range channels {
		ch.closeLocal()
	}
	for _, p := range pending {
		p.ready <- openResult{err: fmt.Errorf("会话已结束")}
	}
}

func (h *Hub) handleOpen(payload []byte) {
	var req proto.DynOpen
	if json.Unmarshal(payload, &req) != nil {
		return
	}
	h.mu.Lock()
	enabled, closed, accept := h.enabled, h.closed, h.Accept
	h.mu.Unlock()
	switch {
	case !enabled:
		h.reply(proto.CtrlDynReject, req.ID, "未协商动态通道")
		return
	case closed:
		h.reply(proto.CtrlDynReject, req.ID, "会话已结束")
		return
	case accept == nil || !accept(req.Name, req.Attrs):
		h.reply(proto.CtrlDynReject, req.ID, "通道未支持")
		return
	}
	ch, reason := h.register(req.ID, req.Name, req.Attrs)
	if reason != "" {
		h.reply(proto.CtrlDynReject, req.ID, reason)
		return
	}
	h.reply(proto.CtrlDynAccept, req.ID, "")
	if h.OnChannel != nil {
		h.OnChannel(ch)
	}
}

func (h *Hub) handleReply(payload []byte, ok bool) {
	var rep proto.DynReply
	if json.Unmarshal(payload, &rep) != nil {
		return
	}
	h.mu.Lock()
	p, exists := h.pending[rep.ID]
	if exists {
		delete(h.pending, rep.ID)
	}
	h.mu.Unlock()
	if !exists {
		// 响应晚于打开超时：本端已放弃，通知对端关闭，避免留下半开通道。
		if ok {
			h.reply(proto.CtrlDynClose, rep.ID, "")
		}
		return
	}
	if !ok {
		reason := rep.Reason
		if reason == "" {
			reason = "未说明原因"
		}
		p.ready <- openResult{err: fmt.Errorf("对端拒绝动态通道 %s: %s", p.name, reason)}
		return
	}
	ch, reason := h.register(rep.ID, p.name, p.attrs)
	if reason != "" {
		h.reply(proto.CtrlDynClose, rep.ID, "")
		p.ready <- openResult{err: fmt.Errorf("动态通道 %s 打开失败: %s", p.name, reason)}
		return
	}
	p.ready <- openResult{ch: ch}
}

func (h *Hub) handleClose(payload []byte) {
	var rep proto.DynReply
	if json.Unmarshal(payload, &rep) != nil {
		return
	}
	h.mu.Lock()
	ch := h.channels[rep.ID]
	h.mu.Unlock()
	if ch != nil {
		h.closeChannel(ch, false)
	}
}

// register 原子地检查通道表并登记新通道，失败时返回拒绝原因。
func (h *Hub) register(id uint16, name string, attrs map[string]string) (*Channel, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.closed:
		return nil, "会话已结束"
	case id == 0:
		return nil, "通道 ID 非法"
	case len(h.channels)+len(h.pending) >= MaxChannels:
		return nil, "动态通道数超限"
	case h.channels[id] != nil:
		return nil, "通道 ID 已占用"
	case h.names[name] != nil:
		return nil, "通道名已占用"
	}
	ch := &Channel{
		ID:     id,
		Name:   name,
		Attrs:  attrs,
		hub:    h,
		frames: make(chan *proto.Frame, FrameBuffer),
		done:   make(chan struct{}),
	}
	h.channels[id] = ch
	h.names[name] = ch
	return ch, ""
}

// closeChannel 从通道表移除并关闭本地视图，notify 时通知对端。
func (h *Hub) closeChannel(ch *Channel, notify bool) {
	h.mu.Lock()
	owned := h.channels[ch.ID] == ch
	if owned {
		delete(h.channels, ch.ID)
		delete(h.names, ch.Name)
	}
	h.mu.Unlock()
	ch.closeLocal()
	if owned && notify {
		h.reply(proto.CtrlDynClose, ch.ID, "")
	}
}

func (h *Hub) reply(typ uint8, id uint16, reason string) {
	payload, _ := json.Marshal(proto.DynReply{ID: id, Reason: reason})
	_ = h.write(&proto.Frame{Chan: proto.ChanCtrl, Type: typ, Payload: payload})
}

// allocIDLocked 按本端奇偶序列取下一个空闲 ID，调用方须持有 h.mu。
func (h *Hub) allocIDLocked() uint16 {
	for i := 0; i < MaxChannels; i++ {
		id := h.nextID
		h.nextID += 2
		if _, used := h.pending[id]; !used && h.channels[id] == nil {
			return id
		}
	}
	return 0
}
