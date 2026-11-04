//go:build windows

package devmgr

import (
	"encoding/binary"
	"net"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi              = windows.NewLazySystemDLL("iphlpapi.dll")
	procIcmpCreateFile    = iphlpapi.NewProc("IcmpCreateFile")
	procIcmpSendEcho      = iphlpapi.NewProc("IcmpSendEcho")
	procIcmpCloseHandle   = iphlpapi.NewProc("IcmpCloseHandle")
	icmpOnce              sync.Once
	icmpHandle            windows.Handle
	icmpAvailable         = true
	icmpReplyStatusOffset = 4 // ICMP_ECHO_REPLY.Status 偏移
)

// Probe 探测主机是否可达：优先 ICMP，失败后补一次 TCP 445。
func Probe(ip string, timeout time.Duration) bool {
	if icmpProbe(ip, timeout) {
		return true
	}
	return tcpProbe(ip, timeout)
}

func icmpProbe(ip string, timeout time.Duration) bool {
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	v4 := addr.To4()
	if v4 == nil {
		return false
	}
	icmpOnce.Do(func() {
		if err := iphlpapi.Load(); err != nil {
			icmpAvailable = false
			return
		}
		h, _, _ := procIcmpCreateFile.Call()
		if h == 0 || h == uintptr(windows.InvalidHandle) {
			icmpAvailable = false
			return
		}
		icmpHandle = windows.Handle(h)
	})
	if !icmpAvailable {
		return false
	}
	if timeout <= 0 {
		timeout = time.Second
	}

	var request [32]byte
	for i := range request {
		request[i] = byte(i)
	}
	// ICMP_ECHO_REPLY + 请求数据 + 余量，避免对齐问题
	var reply [256]byte
	dest := binary.LittleEndian.Uint32(v4)

	ret, _, _ := procIcmpSendEcho.Call(
		uintptr(icmpHandle),
		uintptr(dest),
		uintptr(unsafe.Pointer(&request[0])),
		uintptr(len(request)),
		0,
		uintptr(unsafe.Pointer(&reply[0])),
		uintptr(len(reply)),
		uintptr(uint32(timeout/time.Millisecond)),
	)
	if ret == 0 {
		return false
	}
	status := binary.LittleEndian.Uint32(reply[icmpReplyStatusOffset : icmpReplyStatusOffset+4])
	return status == 0 // IP_SUCCESS
}

func tcpProbe(ip string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = time.Second
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, "445"), timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// CloseICMP 释放 ICMP 句柄（进程退出时可选调用）
func CloseICMP() {
	if icmpHandle != 0 {
		_, _, _ = procIcmpCloseHandle.Call(uintptr(icmpHandle))
		icmpHandle = 0
	}
}
