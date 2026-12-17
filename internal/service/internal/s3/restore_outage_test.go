package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// outageS3 is a versioned S3 with no network: a RoundTripper, so a synctest
// bubble runs its waits on the fake clock. down says what the server does
// from the moment the listing was answered, given the time since: "" works,
// "dial" fails the dial, "503" answers 503.
type outageS3 struct {
	mu       sync.Mutex
	keys     int
	down     func(since time.Duration) string
	listedAt time.Time
	copies   map[string]int
	reqs     int
	status   map[string]int // path -> status for copy and head (default 200)
}

func (f *outageS3) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs++
	reply := func(code int, body string) (*http.Response, error) {
		h := http.Header{"X-Amz-Version-Id": {"live"}}
		return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if f.down != nil && !f.listedAt.IsZero() {
		switch f.down(time.Since(f.listedAt)) {
		case "dial":
			return nil, &DialError{Err: errBoom}
		case "503":
			return reply(503, `<Error><Code>ServiceUnavailable</Code><Message>starting</Message></Error>`)
		}
	}
	if st := f.status[r.URL.Path]; st != 0 {
		return reply(st, `<Error><Code>Nope</Code><Message>no</Message></Error>`)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
		var vs string
		for i := range f.keys {
			vs += ver(fmt.Sprintf("k%d", i), "v1", true, "2026-01-01T00:00:00Z", 1)
		}
		f.listedAt = time.Now()
		return reply(200, `<ListVersionsResult><IsTruncated>false</IsTruncated>`+vs+`</ListVersionsResult>`)
	case r.Method == http.MethodHead:
		return reply(200, "")
	case r.Header.Get("X-Amz-Copy-Source") != "":
		f.copies[r.URL.Path]++
		return reply(200, `<CopyObjectResult><ETag>"x"</ETag></CopyObjectResult>`)
	}
	return reply(501, "")
}

func (f *outageS3) admin() Admin {
	return Admin{Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s", HTTP: &http.Client{Transport: f}}
}

func newOutage(keys int, down func(time.Duration) string) *outageS3 {
	return &outageS3{keys: keys, down: down, copies: map[string]int{}}
}

var restoreAt = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

// A server down for a while and then back: every key is restored exactly
// once, whether the outage is a failed dial or a 503.
func TestRestoreWaitsOutAnOutage(t *testing.T) {
	for _, kind := range []string{"dial", "503"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOutage(5, func(since time.Duration) string {
					if since < 20*time.Second {
						return kind
					}
					return ""
				})
				r, err := f.admin().Restore(context.Background(), "bk", "", false, restoreAt, nil)
				if err != nil || r.Restored != 5 || r.Failed != 0 || r.Err != nil {
					t.Fatalf("%+v %v", r, err)
				}
				for i := range 5 {
					if n := f.copies[fmt.Sprintf("/bk/k%d", i)]; n != 1 {
						t.Errorf("k%d copied %d times", i, n)
					}
				}
			})
		})
	}
}

// A server that stays down: Restore gives up after its waiting budget, counts
// every key it did not reach as failed, and does not grind through each.
func TestRestoreOutageBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOutage(5, func(time.Duration) string { return "dial" })
		var told RestoreResult
		r, err := f.admin().Restore(context.Background(), "bk", "", false, restoreAt, func(r RestoreResult) { told = r })
		if err != nil || r.Restored != 0 || r.Failed != 5 || r.Err != errBoom {
			t.Fatalf("%+v %v", r, err)
		}
		if told.Failed != 5 {
			t.Errorf("progress last said %+v", told)
		}
		if n := f.reqs; n > 60 { // one key's tries, not five keys'
			t.Errorf("%d requests: it ground through the keys", n)
		}
	})
}

// A cancel ends the wait at once.
func TestRestoreCancelDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Now()
		f := newOutage(3, func(time.Duration) string { return "dial" })
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(10 * time.Second); cancel() }()
		_, err := f.admin().Restore(ctx, "bk", "", false, restoreAt, nil)
		if !errors.Is(err, context.Canceled) || time.Since(t0) > 20*time.Second {
			t.Fatalf("err %v after %v", err, time.Since(t0))
		}
	})
}

// A copy that failed for another reason is not redone.
func TestRestoreDoesNotRedoARefusedCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOutage(2, nil)
		f.status = map[string]int{"/bk/k0": 403}
		r, err := f.admin().Restore(context.Background(), "bk", "", false, restoreAt, nil)
		if err != nil || r.Failed != 1 || r.Restored != 1 || r.Err == nil {
			t.Fatalf("%+v %v", r, err)
		}
		if f.copies["/bk/k1"] != 1 || f.copies["/bk/k0"] != 0 {
			t.Fatalf("copies %v", f.copies)
		}
	})
}

// A HeadObject that fails for any reason but 404 is an error, not a panic.
func TestCurrentHeadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOutage(1, nil)
		f.status = map[string]int{"/bk/k": 500}
		if _, err := f.admin().current(context.Background(), "bk", "k"); err == nil {
			t.Error("a 500 head was no error")
		}
		cut := &http.Client{Transport: roundFunc(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })}
		a := Admin{Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s", HTTP: cut}
		if _, err := a.current(context.Background(), "bk", "k"); err == nil {
			t.Error("a cut connection was no error")
		}
	})
}

type roundFunc func(*http.Request) (*http.Response, error)

func (f roundFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
