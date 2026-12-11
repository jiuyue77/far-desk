package dvc

import (
	"encoding/json"
	"testing"
	"time"

	"fardesk/internal/proto"
)

// newPair 用同步路由把两个 Hub 对接，模拟一条双向控制连接。
func newPair(t *testing.T) (*Hub, *Hub) {
	t.Helper()
	var a, b *Hub
	route := func(dst *Hub, f *proto.Frame) error {
		switch {
		case f.Chan == proto.ChanDyn:
			dst.HandleData(f.Payload)
		case f.Chan == proto.ChanCtrl:
			dst.HandleControl(f.Type, f.Payload)
		default:
			t.Errorf("意外的发送通道: %d", f.Chan)
		}
		return nil
	}
	a = New(func(f *proto.Frame) error { return route(b, f) }, true, SideViewer)
	b = New(func(f *proto.Frame) error { return route(a, f) }, true, SideAgent)
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	return a, b
}

func TestOpenAcceptDataClose(t *testing.T) {
	a, b := newPair(t)
	b.Accept = func(name string, attrs map[string]string) bool {
		return name == "drive" && attrs["path"] == `D:\`
	}
	accepted := make(chan *Channel, 1)
	b.OnChannel = func(c *Channel) { accepted <- c }

	chA, err := a.Open("drive", map[string]string{"path": `D:\`})
	if err != nil {
		t.Fatalf("打开通道失败: %v", err)
	}
	if chA.ID != 1 {
		t.Fatalf("主控端通道 ID 应为奇数 1，实际 %d", chA.ID)
	}
	var chB *Channel
	select {
	case chB = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("对端未收到通道")
	}
	if chB.ID != chA.ID || chB.Name != "drive" || chB.Attrs["path"] != `D:\` {
		t.Fatalf("对端通道与请求不一致: %+v", chB)
	}

	if err := chA.Send(1, []byte("list")); err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	select {
	case f := <-chB.Frames():
		if f.Type != 1 || string(f.Payload) != "list" {
			t.Fatalf("对端收到数据不正确: type=%d payload=%q", f.Type, f.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("对端未收到数据")
	}

	if err := chB.Send(2, []byte("ok")); err != nil {
		t.Fatalf("反向发送失败: %v", err)
	}
	select {
	case f := <-chA.Frames():
		if f.Type != 2 || string(f.Payload) != "ok" {
			t.Fatalf("发起方收到数据不正确: type=%d payload=%q", f.Type, f.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("发起方未收到数据")
	}

	if err := chA.Close(); err != nil {
		t.Fatalf("关闭通道失败: %v", err)
	}
	select {
	case _, ok := <-chB.Frames():
		if ok {
			t.Fatal("关闭后对端不应再收到数据")
		}
	case <-time.After(time.Second):
		t.Fatal("对端通道未关闭")
	}
	if err := chA.Send(1, nil); err == nil {
		t.Fatal("关闭后发送应返回错误")
	}
}

func TestChannelIDParity(t *testing.T) {
	a, b := newPair(t)
	a.Accept = func(string, map[string]string) bool { return true }
	b.Accept = func(string, map[string]string) bool { return true }

	chA, err := a.Open("drive", nil)
	if err != nil {
		t.Fatalf("主控端打开失败: %v", err)
	}
	chB, err := b.Open("printer", nil)
	if err != nil {
		t.Fatalf("受控端打开失败: %v", err)
	}
	if chA.ID%2 != 1 || chB.ID%2 != 0 {
		t.Fatalf("通道 ID 奇偶分配错误: viewer=%d agent=%d", chA.ID, chB.ID)
	}
	if chA.ID == chB.ID {
		t.Fatalf("两端通道 ID 冲突: %d", chA.ID)
	}
}

func TestOpenRejected(t *testing.T) {
	a, b := newPair(t)
	b.Accept = func(string, map[string]string) bool { return false }
	if _, err := a.Open("printer", nil); err == nil {
		t.Fatal("对端拒绝时 Open 应返回错误")
	}
}

func TestDuplicateName(t *testing.T) {
	a, b := newPair(t)
	a.Accept = func(string, map[string]string) bool { return true }
	b.Accept = func(string, map[string]string) bool { return true }
	if _, err := a.Open("drive", nil); err != nil {
		t.Fatalf("首次打开失败: %v", err)
	}
	if _, err := b.Open("drive", nil); err == nil {
		t.Fatal("同名通道不应重复打开")
	}
}

func TestUndeclaredIDIgnored(t *testing.T) {
	a, _ := newPair(t)
	a.HandleData(proto.EncodeDyn(1234, 1, []byte("stray")))
	a.HandleData([]byte{1})
}

func TestDisabledRejects(t *testing.T) {
	var sent []*proto.Frame
	h := New(func(f *proto.Frame) error {
		sent = append(sent, f)
		return nil
	}, false, SideViewer)
	if _, err := h.Open("drive", nil); err == nil {
		t.Fatal("未协商动态通道时不应允许打开")
	}
	payload, _ := json.Marshal(proto.DynOpen{ID: 2, Name: "drive"})
	h.HandleControl(proto.CtrlDynOpen, payload)
	if len(sent) != 1 || sent[0].Type != proto.CtrlDynReject {
		t.Fatalf("未协商时应拒绝对端打开，实际发送 %d 帧", len(sent))
	}
}
