package smtp

import (
	"crypto/tls"
	"time"
)

// KindWith is a Kind that trusts conf and waits timeout (0 and nil keep the
// defaults).
func KindWith(conf *tls.Config, timeout time.Duration) Kind {
	return Kind{tlsConfig: conf, timeout: timeout}
}
