//go:build windows

package agent

import (
	"fmt"
	"net"
	"testing"
	"time"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请空闲端口失败: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func TestDirectServerLoopback(t *testing.T) {
	viewer := "127.0.0.1:1"

	// 正确密码 + 正确设备码：应通过认证并拉起会话进程（测试二进制随即退出）。
	port := freeTCPPort(t)
	srv, err := StartDirect(port, "TESTKEY1", "123456789", nil)
	if err != nil {
		t.Fatalf("启动设备端口监听失败: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- DirectConnect("127.0.0.1", port, "TESTKEY1", "123456789", viewer, "sesspass", "tcp", 30, 90)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("正确密码直连失败: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("直连超时")
	}
	srv.Close()

	// 错误配对密码应被拒绝。
	port = freeTCPPort(t)
	srv, err = StartDirect(port, "TESTKEY1", "123456789", nil)
	if err != nil {
		t.Fatalf("启动设备端口监听失败: %v", err)
	}
	if err := DirectConnect("127.0.0.1", port, "WRONGKEY", "123456789", viewer, "sesspass", "tcp", 30, 90); err == nil {
		t.Fatal("错误配对密码应被拒绝")
	}
	srv.Close()

	// 设备码不一致时应中止，避免连到错误的机器。
	port = freeTCPPort(t)
	srv, err = StartDirect(port, "TESTKEY1", "123456789", nil)
	if err != nil {
		t.Fatalf("启动设备端口监听失败: %v", err)
	}
	err = DirectConnect("127.0.0.1", port, "TESTKEY1", "999999999", viewer, "sesspass", "tcp", 30, 90)
	if err == nil {
		t.Fatal("设备码不一致应中止连接")
	}
	fmt.Printf("设备码校验失败信息: %v\n", err)
	srv.Close()
}
