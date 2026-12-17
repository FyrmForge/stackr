package workerclient

import (
	"crypto/tls"
	"net"
	"syscall"
	"time"
)

const tcpUserTimeout = 0x12 // TCP_USER_TIMEOUT

// setUserTimeout makes the kernel give up on a conn whose sent data stays
// unacknowledged for d, zero window probes included.
func setUserTimeout(c *tls.Conn, d time.Duration) {
	tcp, ok := c.NetConn().(*net.TCPConn)
	if !ok {
		return
	}
	rc, err := tcp.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(d.Milliseconds()))
	})
}
