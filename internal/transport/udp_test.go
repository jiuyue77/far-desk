package transport

import (
	"bytes"
	"testing"
	"time"

	"fardesk/internal/proto"
)

// TestUDPFrameRoundTrip 校验可靠 UDP 的握手、双向大帧、按序交付与关闭。
func TestUDPFrameRoundTrip(t *testing.T) {
	ln, err := ListenUDP("127.0.0.1:0", "test-pass")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()

	accepted := make(chan proto.FrameConn, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr == nil {
			accepted <- c
		}
	}()

	client, err := DialUDP(ln.Addr().String(), "test-pass", 3*time.Second)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer client.Close()
	if client.Method() != "udp" {
		t.Fatalf("Method() = %q, 期望 udp", client.Method())
	}

	var server proto.FrameConn
	select {
	case server = <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 Accept 超时")
	}
	defer server.Close()

	// 客户端 → 服务端：1MB 随机负载。
	big := make([]byte, 1<<20)
	for i := range big {
		big[i] = byte(i * 37)
	}
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteFrame(&proto.Frame{Chan: proto.ChanVideo, Type: proto.VideoFrameTile, Payload: big}); err != nil {
		t.Fatalf("写入大帧失败: %v", err)
	}
	if err := server.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := server.ReadFrame()
	if err != nil {
		t.Fatalf("读取大帧失败: %v", err)
	}
	if got.Chan != proto.ChanVideo || got.Type != proto.VideoFrameTile || !bytes.Equal(got.Payload, big) {
		t.Fatal("大帧内容不一致")
	}

	// 服务端 → 客户端：反向帧顺序与内容。
	small := make([]byte, 300<<10)
	for i := range small {
		small[i] = byte(255 - i%251)
	}
	if err := server.WriteFrame(&proto.Frame{Chan: proto.ChanAudio, Type: proto.AudioPCM, Payload: small}); err != nil {
		t.Fatalf("反向写入失败: %v", err)
	}
	if err := server.WriteFrame(&proto.Frame{Chan: proto.ChanCtrl, Type: proto.CtrlPing, Payload: []byte("ping")}); err != nil {
		t.Fatalf("反向写入控制帧失败: %v", err)
	}
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	back, err := client.ReadFrame()
	if err != nil {
		t.Fatalf("反向读取失败: %v", err)
	}
	if back.Chan != proto.ChanAudio || !bytes.Equal(back.Payload, small) {
		t.Fatal("反向帧内容不一致")
	}
	ctrl, err := client.ReadFrame()
	if err != nil {
		t.Fatalf("读取控制帧失败: %v", err)
	}
	if ctrl.Chan != proto.ChanCtrl || string(ctrl.Payload) != "ping" {
		t.Fatal("控制帧内容不一致")
	}

	// 客户端关闭后，服务端应感知对端断开。
	_ = client.Close()
	if err := server.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.ReadFrame(); err == nil {
		t.Fatal("对端关闭后仍能读到帧")
	}
}

// TestUDPAddr 校验端口推导。
func TestUDPAddr(t *testing.T) {
	got, err := UDPAddr("192.168.1.10:48731")
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.168.1.10:48733" {
		t.Fatalf("UDPAddr = %q, 期望 192.168.1.10:48733", got)
	}
	if _, err := UDPAddr("192.168.1.10:65535"); err == nil {
		t.Fatal("端口溢出时应返回错误")
	}
	if _, err := UDPAddr("bad-addr"); err == nil {
		t.Fatal("缺少端口时应返回错误")
	}
}
