//go:build !linux

package worker

import "net"

// peerGone is unknown off Linux: a stuck write is then ended by keepalive only.
func peerGone(net.Conn) bool { return false }
