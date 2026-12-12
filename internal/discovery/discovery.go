// Package discovery 通过 UDP 广播按设备码查找同一局域网内的 FarDesk 实例。
//
// 设备码是人工输入的口令式编号，本身不带地址信息；同网段内用一次广播问「谁是这个
// 设备码」即可拿到对方的设备端口地址。广播只在同一广播域内可达，跨网段、路由器
// 不开定向广播、Wi-Fi 客户端隔离或防火墙拦截入站 UDP 时收不到应答，此时由用户
// 直接填写目标机地址。
package discovery

import (
	"encoding/json"
	"errors"
	"net"
	"time"
)

// DefaultPort 发现服务使用的 UDP 端口，与本机控制/数据/设备端口互不重叠。
const DefaultPort = 48734

// Device 一台 FarDesk 实例的对外身份。
type Device struct {
	Code     string `json:"code"`     // 9 位设备码
	Hostname string `json:"hostname"` // 计算机名，用于自动命名设备
	Port     int    `json:"port"`     // 设备端口（接受直连的 TCP 端口）
	// IP 应答报文的来源地址，由查询方回填：它就是当前网络下可达的对方地址，
	// 不需要对方猜测自己有几张网卡。不参与报文序列化。
	IP string `json:"-"`
}

// ErrNotFound 广播窗口内没有任何实例应答该设备码。
var ErrNotFound = errors.New("未发现该设备码")

const (
	kindQuery  = "query"
	kindAnswer = "answer"
	// resendInterval 广播重发间隔：UDP 可能丢包，窗口中重复发送提高命中率。
	resendInterval = 300 * time.Millisecond
)

// packet 广播报文：查询只带设备码，应答带本机身份。
type packet struct {
	Kind   string  `json:"kind"`
	Code   string  `json:"code,omitempty"`
	Device *Device `json:"device,omitempty"`
}

// Responder 常驻应答本机设备码查询，随主界面启动。
type Responder struct {
	conn *net.UDPConn
	me   func() Device
}

// Start 在 port 上监听查询并应答；端口被其它实例占用时返回错误。
func Start(port int, me func() Device) (*Responder, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
	if err != nil {
		return nil, err
	}
	r := &Responder{conn: conn, me: me}
	go r.serve()
	return r, nil
}

// Close 停止应答。
func (r *Responder) Close() error {
	if r == nil || r.conn == nil {
		return nil
	}
	return r.conn.Close()
}

func (r *Responder) serve() {
	buf := make([]byte, 2048)
	for {
		n, addr, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var p packet
		if json.Unmarshal(buf[:n], &p) != nil || p.Kind != kindQuery {
			continue
		}
		me := r.me()
		if me.Code == "" || (p.Code != "" && p.Code != me.Code) {
			continue
		}
		reply, err := json.Marshal(packet{Kind: kindAnswer, Device: &me})
		if err != nil {
			continue
		}
		_, _ = r.conn.WriteToUDP(reply, addr)
	}
}

// Lookup 在局域网内查询设备码对应的地址，超时未命中返回 ErrNotFound。
func Lookup(code string, timeout time.Duration) (Device, error) {
	return lookupAddrs(code, timeout, broadcastAddrs(DefaultPort))
}

// broadcastAddrs 汇总广播目标：受限广播地址加各网卡的定向广播地址。
// 只发 255.255.255.255 时部分系统会只从默认网卡发出，多网卡场景会漏掉目标网段。
func broadcastAddrs(port int) []*net.UDPAddr {
	out := []*net.UDPAddr{{IP: net.IPv4bcast, Port: port}}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || len(ipnet.Mask) != net.IPv4len {
				continue
			}
			b := make(net.IP, net.IPv4len)
			for i := 0; i < net.IPv4len; i++ {
				b[i] = ip4[i] | ^ipnet.Mask[i]
			}
			out = append(out, &net.UDPAddr{IP: b, Port: port})
		}
	}
	return out
}

// lookupAddrs 向指定地址重复发送查询，直到收到匹配应答或超时。
func lookupAddrs(code string, timeout time.Duration, addrs []*net.UDPAddr) (Device, error) {
	if code == "" || len(addrs) == 0 {
		return Device{}, ErrNotFound
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return Device{}, err
	}
	defer conn.Close()
	payload, err := json.Marshal(packet{Kind: kindQuery, Code: code})
	if err != nil {
		return Device{}, err
	}
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 2048)
	for {
		for _, addr := range addrs {
			_, _ = conn.WriteToUDP(payload, addr)
		}
		wait := time.Now().Add(resendInterval)
		if wait.After(deadline) {
			wait = deadline
		}
		_ = conn.SetReadDeadline(wait)
		for {
			n, from, rerr := conn.ReadFromUDP(buf)
			if rerr != nil {
				break
			}
			var p packet
			if json.Unmarshal(buf[:n], &p) != nil || p.Kind != kindAnswer || p.Device == nil {
				continue
			}
			if p.Device.Code != code || p.Device.Port <= 0 || p.Device.Port > 65535 {
				continue
			}
			dev := *p.Device
			dev.IP = from.IP.String()
			return dev, nil
		}
		if !time.Now().Before(deadline) {
			return Device{}, ErrNotFound
		}
	}
}
