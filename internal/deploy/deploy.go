//go:build windows

// Package deploy 内网下载服务与内嵌的另一架构受控端程序。
//
// 目标机通过浏览器从主控端下载通用 FarDesk.exe（不含任何会话参数），
// 运行后显示 6 位配对码，主控端用该码直连建立会话。
// 早期版本的 SMB 远程推送（共享拷贝 + 临时服务）已移除，归档在 smb-push 分支。
package deploy

import "net"

// LocalIPFor 通过 UDP 路由查询本机到目标的可达 IP（不实际发包）。
func LocalIPFor(target string) string {
	c, err := net.Dial("udp", net.JoinHostPort(target, "48731"))
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// DefaultRouteIP 返回默认路由出口的本机 IPv4，供不面向具体目标机的场景使用
// （例如「受控端下载」菜单）。会话场景必须用 LocalIPFor，不要用本函数兜底。
func DefaultRouteIP() string {
	// 连一个公网地址只为让系统做一次路由选路，UDP 不会真正发包。
	c, err := net.Dial("udp", "223.5.5.5:53")
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}
