package main

import "testing"

// Only STACKR_LIVE=sse turns the live socket off; any other value is on.
func TestLiveSSE(t *testing.T) {
	for v, want := range map[string]bool{"sse": true, "": false, "socket": false, "SSE": false, "off": false} {
		if got := liveSSE(v); got != want {
			t.Errorf("liveSSE(%q) = %v, want %v", v, got, want)
		}
	}
}
