package discovery

import (
	"errors"
	"net"
	"testing"
	"time"
)

// freeUDPPort 借系统分配一个空闲 UDP 端口，供应答端在测试里监听。
func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatalf("申请空闲端口失败: %v", err)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return port
}

func TestLookupFindsDevice(t *testing.T) {
	port := freeUDPPort(t)
	r, err := Start(port, func() Device {
		return Device{Code: "123456789", Hostname: "test-pc", Port: 48733}
	})
	if err != nil {
		t.Fatalf("启动应答端失败: %v", err)
	}
	defer r.Close()

	got, err := lookupAddrs("123456789", 3*time.Second,
		[]*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: port}})
	if err != nil {
		t.Fatalf("查询设备码失败: %v", err)
	}
	if got.Port != 48733 || got.Hostname != "test-pc" {
		t.Fatalf("应答内容不符: %+v", got)
	}
}

func TestLookupIgnoresOtherCode(t *testing.T) {
	port := freeUDPPort(t)
	r, err := Start(port, func() Device {
		return Device{Code: "111111111", Port: 48733}
	})
	if err != nil {
		t.Fatalf("启动应答端失败: %v", err)
	}
	defer r.Close()

	_, err = lookupAddrs("222222222", 600*time.Millisecond,
		[]*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: port}})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("查询其它设备码应未命中，实际 err=%v", err)
	}
}

func TestLookupEmptyCode(t *testing.T) {
	if _, err := lookupAddrs("", time.Second, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("空设备码应返回 ErrNotFound，实际 %v", err)
	}
}

func TestBroadcastAddrsContainsPort(t *testing.T) {
	addrs := broadcastAddrs(DefaultPort)
	if len(addrs) == 0 {
		t.Fatal("广播地址列表为空")
	}
	for _, a := range addrs {
		if a.Port != DefaultPort {
			t.Fatalf("广播地址端口不符: %v", a)
		}
	}
}
