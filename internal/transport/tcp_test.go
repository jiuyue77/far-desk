package transport

import (
	"net"
	"testing"
	"time"

	"fardesk/internal/proto"
)

// TestTCPRejectsPlaintext 校验 TCP 强制 TLS：明文帧不能完成 HELLO 读取，
// 避免后续改动误把明文回退加回来。
func TestTCPRejectsPlaintext(t *testing.T) {
	ln, err := ListenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()

	done := make(chan error, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr != nil {
			done <- aerr
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, rerr := proto.ReadHello(c)
		done <- rerr
	}()

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("明文连接失败: %v", err)
	}
	defer raw.Close()
	if err := proto.WriteFrameTo(raw, &proto.Frame{
		Chan: proto.ChanCtrl, Type: proto.CtrlHello, Payload: []byte("{}"),
	}); err != nil {
		t.Fatalf("发送明文 HELLO 失败: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("明文 HELLO 不应被接受")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("服务端未拒绝明文连接")
	}
}
