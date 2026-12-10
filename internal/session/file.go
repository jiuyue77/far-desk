package session

import (
	"fardesk/internal/proto"
	"fardesk/internal/xfer"
)

// RegisterToken 在发出传输协商前注册令牌通道，避免 agent 拨号过快导致连接被丢弃。
func (v *Viewer) RegisterToken(token string, streams int) chan proto.FrameConn {
	return v.Hub.RegisterToken(token, streams)
}

// DropToken 移除令牌。
func (v *Viewer) DropToken(token string) {
	v.Hub.DropToken(token)
}

// NewTransfer 创建传输并复用已注册的令牌通道，结束后自动清理令牌。
func (v *Viewer) NewTransfer(id uint32, token string, role xfer.Role, files []proto.XferFile, streams int, ch chan proto.FrameConn) *xfer.Transfer {
	t := xfer.NewWithChan(id, token, role, files, streams, ch)
	// 会话内所有传输共享同一个限速器，2 路并发时合计速率不超设置值。
	t.SetLimiter(v.sharedLimiter())
	go func() {
		<-t.Done()
		v.Hub.DropToken(token)
	}()
	return t
}

// IsActive 当前是否有已建立的会话
func (v *Viewer) IsActive() bool { return v.active.Load() }
