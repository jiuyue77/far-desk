package session

import (
	"testing"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

// TestMediaAttachByToken 校验媒体旁路连接按令牌与流类型交接，
// 且交接后的连接能正常读取受控端发来的帧。
func TestMediaAttachByToken(t *testing.T) {
	ln, err := transport.ListenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	hub := NewDataHub()
	hub.SetListener(ln, 0)
	go hub.AcceptData()

	token := xfer.NewToken()
	ch := hub.RegisterMedia(token, MediaVideo)
	defer hub.DropMedia(token)

	client, err := transport.DialRawTCP(ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer client.Close()
	hdr := make([]byte, 4+xfer.TokenLen)
	copy(hdr[:4], proto.MediaMagicVideo[:])
	copy(hdr[4:], token)
	if _, err := client.Write(hdr); err != nil {
		t.Fatalf("发送令牌失败: %v", err)
	}
	if err := proto.WriteFrameTo(client, &proto.Frame{
		Chan: proto.ChanVideo, Type: proto.VideoFrameBegin, Payload: []byte{1, 2, 3},
	}); err != nil {
		t.Fatalf("发送帧失败: %v", err)
	}

	var fc proto.FrameConn
	select {
	case fc = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("媒体连接未交接给会话")
	}
	defer fc.Close()
	_ = fc.SetDeadline(time.Now().Add(3 * time.Second))
	f, err := fc.ReadFrame()
	if err != nil {
		t.Fatalf("读取媒体帧失败: %v", err)
	}
	if f.Chan != proto.ChanVideo || f.Type != proto.VideoFrameBegin || len(f.Payload) != 3 {
		t.Fatalf("媒体帧不匹配: chan=%d type=%d len=%d", f.Chan, f.Type, len(f.Payload))
	}
}

// TestMediaRejectsWrongKind 校验视频 MAGIC 不能占用音频令牌，避免两路串线。
func TestMediaRejectsWrongKind(t *testing.T) {
	ln, err := transport.ListenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	hub := NewDataHub()
	hub.SetListener(ln, 0)
	go hub.AcceptData()

	token := xfer.NewToken()
	ch := hub.RegisterMedia(token, MediaAudio)
	defer hub.DropMedia(token)

	client, err := transport.DialRawTCP(ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer client.Close()
	hdr := make([]byte, 4+xfer.TokenLen)
	copy(hdr[:4], proto.MediaMagicVideo[:])
	copy(hdr[4:], token)
	if _, err := client.Write(hdr); err != nil {
		t.Fatalf("发送令牌失败: %v", err)
	}

	select {
	case c := <-ch:
		_ = c.Close()
		t.Fatal("视频连接不应交给音频通道")
	case <-time.After(300 * time.Millisecond):
	}
}
