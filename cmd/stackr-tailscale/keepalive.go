package main

import "os"

// setNetstackKeepalive shortens the TCP keepalive netstack puts on every connection
// it accepts (tsnet's own default is a little over two hours): a tailnet peer that
// vanished without closing is found in about two minutes, while a quiet but living
// peer answers the probes and its stream stays. Set before tsnet starts; an operator's
// own value wins.
func setNetstackKeepalive() {
	for k, v := range map[string]string{"TS_NETSTACK_KEEPALIVE_IDLE": "60s", "TS_NETSTACK_KEEPALIVE_INTERVAL": "15s"} {
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}
