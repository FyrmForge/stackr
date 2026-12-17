package workerclient

import (
	"crypto/sha256"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// orphan: the panel writes until the whole path is full and blocked, the
// container never reads, and the panel closes with a normal Close from
// another goroutine. It returns how long the node took to close the
// container conn.
func orphan(t *testing.T, r *tunRig, limit time.Duration) (time.Duration, bool) {
	t.Helper()
	panel, ctr := r.open(t)
	_ = ctr
	var wrote atomic.Int64
	go func() {
		buf := make([]byte, 1<<20)
		for {
			n, err := panel.Write(buf)
			wrote.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	for last := int64(-1); ; { // until it blocks for a while
		time.Sleep(time.Second)
		if w := wrote.Load(); w == last {
			break
		} else {
			last = w
		}
	}
	t.Logf("blocked after %d MB", wrote.Load()>>20)
	start := time.Now()
	_ = panel.Close()
	select {
	case <-r.closed:
		return time.Since(start), true
	case <-time.After(limit):
		return limit, false
	}
}

// With the user timeout set at Close, a panel that leaves with a large
// upload stuck behind a container that never reads ends the node's tunnel.
func TestDialContainerOrphanedUpload(t *testing.T) {
	old := closeUserTimeout
	closeUserTimeout = 2 * time.Second
	t.Cleanup(func() { closeUserTimeout = old })
	r := newTunRig(t, 300*time.Millisecond, 30*time.Millisecond)
	d, ok := orphan(t, r, 60*time.Second)
	t.Logf("node closed the container conn after %v", d)
	if !ok {
		t.Fatal("the node kept the tunnel")
	}
}

// Real times, production limits (30 s user timeout, 30 s stall, 5 s tick),
// with and without the option. Slow: STACKR_SLOW=1.
func TestDialContainerOrphanedUploadReal(t *testing.T) {
	if os.Getenv("STACKR_SLOW") == "" {
		t.Skip("slow, set STACKR_SLOW=1")
	}
	for _, c := range []struct {
		name string
		ut   time.Duration
	}{{"with", 30 * time.Second}, {"without", 0}} {
		t.Run(c.name, func(t *testing.T) {
			old := closeUserTimeout
			closeUserTimeout = c.ut
			t.Cleanup(func() { closeUserTimeout = old })
			d, ok := orphan(t, newTunRig(t), 6*time.Minute)
			t.Logf("%s: ended=%v after %v", c.name, ok, d)
		})
	}
}

// A container that drains in bursts with pauses of seconds, the panel gone
// the whole time: every byte arrives. The limits are in proportion to the
// production ones (pauses shorter than the stall and user timeout).
func TestDialContainerSlowDrainAfterClose(t *testing.T) {
	old := closeUserTimeout
	closeUserTimeout = 6 * time.Second
	t.Cleanup(func() { closeUserTimeout = old })
	r := newTunRig(t, 6*time.Second, 500*time.Millisecond)
	panel, ctr := r.open(t)
	data := make([]byte, 32<<20)
	for i := range data {
		data[i] = byte(i * 11)
	}
	sent := make(chan struct{})
	go func() {
		_, _ = panel.Write(data)
		close(sent)
	}()
	time.Sleep(time.Second) // buffers full, the writer blocked
	select {
	case <-sent:
		t.Skip("the path absorbed the whole upload")
	default:
	}
	_ = ctr.SetReadDeadline(time.Now().Add(2 * time.Minute))
	go func() { <-sent; _ = panel.Close() }() // the panel leaves as soon as all is queued
	h := sha256.New()
	buf := make([]byte, 6<<20)
	var n int
	for {
		time.Sleep(2 * time.Second)
		k, err := io.ReadFull(ctr, buf)
		h.Write(buf[:k])
		n += k
		if err != nil {
			if err != io.ErrUnexpectedEOF && err != io.EOF {
				t.Fatalf("after %d bytes: %v", n, err)
			}
			break
		}
	}
	if n != len(data) || [32]byte(h.Sum(nil)) != sha256.Sum256(data) {
		t.Fatalf("got %d of %d bytes", n, len(data))
	}
}
