package worker

import (
	"crypto/tls"
	"net"
	"syscall"
)

// tcpEstablished is TCP_ESTABLISHED, the tcpi_state of a conn whose peer has
// not closed.
const tcpEstablished = 1

// peerGone says the TCP conn under c (a TLS conn's too) is no longer
// ESTABLISHED: the peer closed or died. It asks the kernel and never reads,
// as a Read of the conn may be held by someone else. False when unknown.
// A FIN queued behind data the node cannot take (its recv window is full
// because its own write is stuck) is not seen until that data is read, and the
// node sends no keepalive probes while the panel's zero window probes keep the
// conn busy. The panel's conn gives up by itself: workerclient's Close sets
// TCP_USER_TIMEOUT, the kernel resets the conn, and the state becomes CLOSE
// here. Without that it took about 6 minutes, and that is also the time when
// the panel process is killed: its Close never runs, so the kernel's own
// timeout applies.
func peerGone(c net.Conn) bool {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		return false
	}
	rc, err := tcp.SyscallConn()
	if err != nil {
		return false
	}
	state, gerr := -1, error(nil)
	if cerr := rc.Control(func(fd uintptr) {
		// The first byte of struct tcp_info is tcpi_state.
		state, gerr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_INFO)
	}); cerr != nil || gerr != nil {
		return false
	}
	return state&0xff != tcpEstablished
}
