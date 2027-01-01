package canvas

import "time"

// Exposed is exposed() for the external tests.
var Exposed = exposed

// XWord is xword() for the external tests.
var XWord = xword

// XLiveEvery sets how often an install drawer's stream reads, and returns
// what puts it back.
func XLiveEvery(d time.Duration) func() {
	was := xLiveEvery
	xLiveEvery = d
	return func() { xLiveEvery = was }
}
