package adapter

import "time"

// SetNoListRetry sets how long a failure is remembered while there is no good
// list, and returns what puts it back.
func SetNoListRetry(d time.Duration) func() {
	was := trustedRetryNoList
	trustedRetryNoList = d
	return func() { trustedRetryNoList = was }
}
