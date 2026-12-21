package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type failPut struct {
	s3.Destination
	err error
}

func (f failPut) Put(context.Context, string, io.Reader) error { return f.err }

// Only a failed Put of a remote destination is typed; its text is the
// wrapped error's, and a net error from anywhere else carries no cause.
func TestClassedPut(t *testing.T) {
	t.Parallel()
	netErr := &net.OpError{Op: "dial", Err: errors.New("refused")}
	remote := store.BackupDest{ID: "d1", Kind: "s3", Endpoint: "https://s3.example.com", Bucket: "b"}
	err := classed{failPut{err: netErr}, remote}.Put(context.Background(), "k", nil)
	var de *DestError
	if !errors.As(err, &de) || de.DestID != "d1" || de.Class != s3.ClassUnreachable || err.Error() != netErr.Error() {
		t.Fatalf("%v", err)
	}
	if err := (classed{failPut{err: netErr}, store.BackupDest{ID: "l", Kind: "local"}}).Put(context.Background(), "k", nil); errors.As(err, &de) {
		t.Error("a local destination was classified")
	}
	if dockerErr := fmt.Errorf("docker: %w", netErr); errors.As(dockerErr, &de) {
		t.Error("a net error outside Put was classified")
	}
}

// putFn is a destination whose Put is a function.
type putFn func(ctx context.Context, body io.Reader) error

func (p putFn) Put(ctx context.Context, _ string, body io.Reader) error { return p(ctx, body) }
func (putFn) Get(context.Context, string) (io.ReadCloser, error)        { return nil, nil }
func (putFn) List(context.Context, string) ([]string, error)            { return nil, nil }
func (putFn) Delete(context.Context, string) error                      { return nil }

// forever writes until it is stopped.
func forever(ctx context.Context, w io.Writer) error {
	for ctx.Err() == nil {
		if _, err := w.Write([]byte("data")); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// The side that failed first owns the error.
func TestStreamFailureOrder(t *testing.T) {
	boom, putBoom := errors.New("producer boom"), errors.New("put boom")
	f := &Flow{}
	t.Run("put fails early, the producer is cancelled after", func(t *testing.T) {
		_, err := f.stream(context.Background(), putFn(func(context.Context, io.Reader) error { return putBoom }), "k", forever)
		if !errors.Is(err, putBoom) || !strings.HasPrefix(err.Error(), "upload: ") {
			t.Errorf("%v", err)
		}
	})
	t.Run("put closes the body, then fails", func(t *testing.T) {
		d := putFn(func(_ context.Context, body io.Reader) error {
			_, _ = body.Read(make([]byte, 4))
			_ = body.(io.Closer).Close() // what the HTTP transport does
			time.Sleep(20 * time.Millisecond)
			return putBoom
		})
		_, err := f.stream(context.Background(), d, "k", forever)
		if !errors.Is(err, putBoom) || errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%v", err)
		}
	})
	t.Run("the producer fails first, put wraps it", func(t *testing.T) {
		d := putFn(func(_ context.Context, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return &DestError{DestID: "d", Class: "unreachable", Err: fmt.Errorf("put: %w", err)}
		})
		produce := func(_ context.Context, w io.Writer) error {
			_, _ = w.Write([]byte("x"))
			return boom
		}
		_, err := f.stream(context.Background(), d, "k", produce)
		var de *DestError
		if !errors.Is(err, boom) || errors.As(err, &de) || strings.HasPrefix(err.Error(), "upload:") {
			t.Errorf("a producer error was reported as the destination's: %v", err)
		}
	})
}

// A done caller context says nothing about the destination; the probe's own
// limit running out is "cannot reach".
func TestDestErrAndProbeLimit(t *testing.T) {
	d := store.BackupDest{ID: "d1", Kind: "s3", Endpoint: "https://s3.example.com", Bucket: "b"}
	netErr := &net.OpError{Op: "dial", Err: errors.New("refused")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var de *DestError
	if err := destErr(ctx, d, netErr); errors.As(err, &de) {
		t.Error("a cancelled job was classified")
	}
	if err := destErr(context.Background(), d, netErr); !errors.As(err, &de) {
		t.Error("a live job was not classified")
	}
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	d.Endpoint, d.AccessKey, d.SecretKey = srv.URL, "a", "s"
	err := (&Flow{ProbeLimit: 100 * time.Millisecond}).ProbeDest(context.Background(), d)
	if !errors.As(err, &de) || de.Class != s3.ClassUnreachable || !strings.HasPrefix(de.Text, "cannot reach ") {
		t.Errorf("probe timeout: %v", err)
	}
	if err := (&Flow{}).ProbeDest(ctx, d); errors.As(err, &de) && de.Class != "" && ctx.Err() != nil {
		t.Errorf("a cancelled job got a verdict: %v", err)
	}
}
