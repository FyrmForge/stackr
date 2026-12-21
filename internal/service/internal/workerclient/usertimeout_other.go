//go:build !linux

package workerclient

import (
	"crypto/tls"
	"time"
)

func setUserTimeout(*tls.Conn, time.Duration) {}
