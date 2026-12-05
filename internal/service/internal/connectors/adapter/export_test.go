package adapter

import "time"

// SetNoListRetry sets how long a failure is remembered while there is no good
// list, and returns what puts it back.
func SetNoListRetry(d time.Duration) func() {
	was := trustedRetryNoList
	trustedRetryNoList = d
	return func() { trustedRetryNoList = was }
}

// SetKeep sets how long a good list is kept, and returns what puts it back.
func SetKeep(d time.Duration) func() {
	was := trustedKeep
	trustedKeep = d
	return func() { trustedKeep = was }
}

// SetDownRetry sets how long a failure to reach the connector is remembered
// while there is no good list, and returns what puts it back.
func SetDownRetry(d time.Duration) func() {
	was := trustedRetryDown
	trustedRetryDown = d
	return func() { trustedRetryDown = was }
}
