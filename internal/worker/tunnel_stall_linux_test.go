package worker

import (
	"crypto/sha256"
	"crypto/tls"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// shortRig is a pipe that checks for a stall every 30ms and cuts after 300ms.
func shortRig(t *testing.T) *pipeRig {
	return newPipeRig(t, 300*time.Millisecond, 30*time.Millisecond)
}

// A container that accepts and stops reading, the panel gone: the node's
// write never returns and nothing reads the panel conn. Both conns must be
// closed and pipe must return.
func TestPipeStalledContainerPanelGone(t *testing.T) {
	p := shortRig(t)
	go func() { _, _ = p.panel.Write(make([]byte, 64<<20)) }() // far more than the buffers hold
	time.Sleep(time.Second)                                    // the node's write is stuck by now
	select {
	case <-p.done:
		t.Fatal("cut with the panel still there")
	default:
	}
	// A reset: a plain FIN would queue behind the panel's unsent data, which
	// the node cannot take while its write is stuck, and the state would stay
	// ESTABLISHED (see peergone_linux.go).
	_ = p.panel.(*tls.Conn).NetConn().(*net.TCPConn).SetLinger(0)
	_ = p.panel.Close()
	p.wantDone(t, "stalled write, panel gone")
	_ = p.container.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, p.container); err != nil && os.IsTimeout(err) {
		t.Fatal("the container conn stayed open")
	}
}

// The same stall with the panel alive is never cut; when the container reads
// again every byte arrives.
func TestPipeStalledContainerPanelAlive(t *testing.T) {
	p := shortRig(t)
	data := make([]byte, 16<<20)
	for i := range data {
		data[i] = byte(i * 13)
	}
	go func() {
		_, _ = p.panel.Write(data)
		_ = p.panel.(interface{ CloseWrite() error }).CloseWrite()
	}()
	time.Sleep(1500 * time.Millisecond) // five times the limit
	select {
	case <-p.done:
		t.Fatal("cut though the panel is alive")
	default:
	}
	h := sha256.New()
	if n, err := io.Copy(h, p.container); err != nil || int(n) != len(data) || [32]byte(h.Sum(nil)) != sha256.Sum256(data) {
		t.Fatalf("got %d bytes, %v", n, err)
	}
	_ = p.container.(*net.TCPConn).CloseWrite()
	_, _ = io.Copy(io.Discard, p.panel)
	_ = p.panel.Close()
	p.wantDone(t, "all delivered")
}

// A panel that uploaded everything and left while a slow, moving container
// still drains: the data is delivered, the tunnel is not cut.
func TestPipePanelLeftContainerDrains(t *testing.T) {
	p := shortRig(t)
	data := make([]byte, 48<<20)
	for i := range data {
		data[i] = byte(i * 7)
	}
	go func() {
		_, _ = p.panel.Write(data)
		_ = p.panel.Close()
	}()
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var n int
	_ = p.container.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		time.Sleep(15 * time.Millisecond) // slow but moving
		k, err := p.container.Read(buf)
		h.Write(buf[:k])
		n += k
		if err != nil {
			break
		}
	}
	if n != len(data) || [32]byte(h.Sum(nil)) != sha256.Sum256(data) {
		t.Fatalf("got %d of %d bytes", n, len(data))
	}
	p.wantDone(t, "drained")
}
