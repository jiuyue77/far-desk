//go:build !windows

package transport

import "net"

func wrapUDPConn(c *net.UDPConn) net.PacketConn { return c }
