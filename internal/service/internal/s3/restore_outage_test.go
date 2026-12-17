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

// bucketFake is a versioned S3 with no network: a RoundTripper, so a synctest
// bubble runs its waits on the fake clock. Every key has an old version v1
// (the one a restore wants) and a live one; a copy makes v1's content live.
type bucketFake struct {
	mu    sync.Mutex
	t0    time.Time
	keys  []string
	live  map[string]string // key -> live version id
	copy  map[string]int    // key -> copies committed
	reqs  int
	delay time.Duration // every head and copy takes this long

	already map[string]bool // keys whose only version is v1, live
	young   map[string]bool // keys that did not exist at the restore time

	// fault runs first on every request; a non-nil answer is used. kind is "dial"
	// (the dial fails), "500", "503", "hang" (no answer until the ctx ends), "cut"
	// (the body ends early) or "" (carry on).
	fault func(f *bucketFake, r *http.Request) string
	// afterCopy runs once a copy is committed, before the answer; its error is the answer.
	afterCopy func(f *bucketFake, key string) error
}

var restoreAt = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

func newBucket(n int) *bucketFake {
	f := &bucketFake{t0: time.Now(), live: map[string]string{}, copy: map[string]int{}, already: map[string]bool{}, young: map[string]bool{}}
	for i := range n {
		k := fmt.Sprintf("k%d", i)
		f.keys = append(f.keys, k)
		f.live[k] = "live"
	}
	return f
}

func (f *bucketFake) since() time.Duration { return time.Since(f.t0) }

func (f *bucketFake) admin() Admin {
	return Admin{Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s", HTTP: &http.Client{Transport: f}}
}

// versions is the listing body.
func (f *bucketFake) versions() string {
	var vs string
	for _, k := range f.keys {
		switch {
		case f.already[k]:
			vs += ver(k, "v1", true, "2026-01-01T00:00:00Z", 1)
		case f.young[k]:
			vs += ver(k, "v9", true, "2026-01-10T00:00:00Z", 9)
		default:
			vs += ver(k, "v1", false, "2026-01-01T00:00:00Z", 1) + ver(k, f.live[k], true, "2026-01-10T00:00:00Z", 9)
		}
	}
	vs = strings.ReplaceAll(vs, "</Size>", `</Size><ETag>"e1"</ETag>`)
	return `<ListVersionsResult><IsTruncated>false</IsTruncated>` + vs + `</ListVersionsResult>`
}

func (f *bucketFake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.reqs++
	kind := ""
	if f.fault != nil {
		kind = f.fault(f, r)
	}
	f.mu.Unlock()
	reply := func(code int, hdr http.Header, body io.Reader) (*http.Response, error) {
		if hdr == nil {
			hdr = http.Header{}
		}
		return &http.Response{StatusCode: code, Header: hdr, Body: io.NopCloser(body), Request: r}, nil
	}
	switch kind {
	case "dial":
		return nil, &DialError{Err: errBoom}
	case "503":
		return reply(503, nil, strings.NewReader(`<Error><Code>ServiceUnavailable</Code><Message>starting</Message></Error>`))
	case "500":
		return reply(500, nil, strings.NewReader(`<Error><Code>InternalError</Code><Message>x</Message></Error>`))
	case "hang":
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	key := strings.TrimPrefix(r.URL.Path, "/bk/")
	if r.Method != http.MethodGet {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
		body := f.versions()
		if r.URL.Query().Has("max-keys") {
			body = `<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`
		}
		if kind == "cut" {
			return reply(200, nil, io.MultiReader(strings.NewReader(body[:len(body)/2]), errReader{io.ErrUnexpectedEOF}))
		}
		return reply(200, nil, strings.NewReader(body))
	case r.Method == http.MethodHead:
		h := http.Header{"X-Amz-Version-Id": {f.live[key]}, "Etag": {`"L"`}, "Content-Length": {"9"}}
		if f.live[key] != "live" && f.live[key] != "app" {
			h.Set("Etag", `"e1"`)
			h.Set("Content-Length", "1")
		}
		return reply(200, h, strings.NewReader(""))
	case r.Header.Get("X-Amz-Copy-Source") != "":
		f.copy[key]++
		f.live[key] = "copy-" + key
		if f.afterCopy != nil {
			if err := f.afterCopy(f, key); err != nil {
				return nil, err
			}
		}
		return reply(200, nil, strings.NewReader(`<CopyObjectResult><ETag>"e1"</ETag></CopyObjectResult>`))
	}
	return reply(501, nil, strings.NewReader(""))
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func notes() (func(string), func() string) {
	var mu sync.Mutex
	var out []string
	return func(s string) { mu.Lock(); out = append(out, s); mu.Unlock() },
		func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(out, "\n") }
}

func restoreAll(t *testing.T, f *bucketFake, ctx context.Context) (RestoreResult, string, error) {
	t.Helper()
	note, got := notes()
	r, err := f.admin().Restore(ctx, "bk", "", false, restoreAt, nil, note)
	return r, got(), err
}

// One key that always answers 503 while the server is up is that key's own
// failure: the rest are restored, none is left untried.
func TestRestoreOneBadKeyDoesNotStopTheRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBucket(5)
		f.fault = func(_ *bucketFake, r *http.Request) string {
			if r.Header.Get("X-Amz-Copy-Source") != "" && strings.HasSuffix(r.URL.Path, "/k2") {
				return "503"
			}
			return ""
		}
		r, _, err := restoreAll(t, f, context.Background())
		if err != nil || r.Restored != 4 || r.Failed != 1 || r.NotTried != 0 || r.Err == nil || !strings.HasPrefix(r.Err.Error(), "k2: ") {
			t.Fatalf("%+v %v", r, err)
		}
		for _, k := range []string{"k0", "k1", "k3", "k4"} {
			if f.copy[k] != 1 {
				t.Errorf("%s copied %d times", k, f.copy[k])
			}
		}
	})
}

// A restart during the listing, and a listing cut in the middle of its body,
// are waited out: the listing runs again and every key is restored once.
func TestRestoreSurvivesRestartDuringListing(t *testing.T) {
	for _, kind := range []string{"dial", "503", "cut"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBucket(4)
				cut := false
				f.fault = func(f *bucketFake, r *http.Request) string {
					listing := r.Method == http.MethodGet && r.URL.Query().Has("versions") && !r.URL.Query().Has("max-keys")
					if kind == "cut" {
						if listing && !cut {
							cut = true
							return "cut"
						}
						return ""
					}
					if f.since() < 20*time.Second {
						return kind
					}
					return ""
				}
				r, log, err := restoreAll(t, f, context.Background())
				if err != nil || r.Restored != 4 || r.Failed != 0 {
					t.Fatalf("%+v %v", r, err)
				}
				for _, k := range f.keys {
					if f.copy[k] != 1 {
						t.Errorf("%s copied %d times", k, f.copy[k])
					}
				}
				if kind != "cut" && !strings.Contains(log, "waiting for it") {
					t.Errorf("no note in the log: %q", log)
				}
			})
		})
	}
}

// An app write during the outage is not overwritten: the copy that never
// reached the server is not sent again over a version that appeared meanwhile.
func TestRestoreLeavesAnAppWriteAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBucket(3)
		f.fault = func(f *bucketFake, r *http.Request) string {
			if r.Header.Get("X-Amz-Copy-Source") != "" && strings.HasSuffix(r.URL.Path, "/k1") && f.live["k1"] == "live" {
				f.live["k1"] = "app" // the app writes just after our head, while the server is struggling
				return "503"
			}
			return ""
		}
		r, log, err := restoreAll(t, f, context.Background())
		if err != nil || r.Restored != 2 || r.Changed != 1 || r.Failed != 0 || f.live["k1"] != "app" || f.copy["k1"] != 0 {
			t.Fatalf("%+v %v live=%s copies=%d", r, err, f.live["k1"], f.copy["k1"])
		}
		if !strings.Contains(log, "k1 changed during the restore, left alone") {
			t.Errorf("log %q", log)
		}
	})
}

// A copy that landed while its answer was lost is counted restored and not
// sent a second time.
func TestRestoreCopyThatLandedIsNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBucket(2)
		lost := false
		f.afterCopy = func(_ *bucketFake, key string) error {
			if key == "k0" && !lost {
				lost = true
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		r, _, err := restoreAll(t, f, context.Background())
		if err != nil || r.Restored != 2 || r.Failed != 0 || r.Changed != 0 || f.copy["k0"] != 1 {
			t.Fatalf("%+v %v copies=%d", r, err, f.copy["k0"])
		}
	})
}

// A server that stays down: the clock holds (an outage is 60 s by the clock,
// requests included, also when each one hangs), the key it stopped on is
// failed, the keys that needed a restore are not tried, the others count as
// they always do.
func TestRestoreOutageLongerThanTheLimit(t *testing.T) {
	for _, kind := range []string{"dial", "hang"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBucket(8)
				f.already["k5"], f.young["k6"] = true, true
				f.fault = func(f *bucketFake, _ *http.Request) string {
					total := 0
					for _, n := range f.copy {
						total += n
					}
					if total >= 2 {
						return kind
					}
					return ""
				}
				start := time.Now()
				r, log, err := restoreAll(t, f, context.Background())
				if err != nil || r.Restored != 2 || r.Failed != 1 || r.NotTried != 3 || r.Skipped != 2 || r.Err == nil {
					t.Fatalf("%+v %v", r, err)
				}
				if el := time.Since(start); el > 2*time.Minute {
					t.Errorf("%v on the clock", el)
				}
				if !strings.Contains(log, "waiting for it") {
					t.Errorf("log %q", log)
				}
			})
		})
	}
}

// A server dead twice for 40 s each is waited out both times: every outage has
// its own 60 s.
func TestRestoreTwoOutagesAreFine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBucket(10)
		f.delay = 3 * time.Second
		f.fault = func(f *bucketFake, _ *http.Request) string {
			if s := f.since(); s < 40*time.Second || (s > 60*time.Second && s < 100*time.Second) {
				return "dial"
			}
			return ""
		}
		r, log, err := restoreAll(t, f, context.Background())
		if err != nil || r.Restored != 10 || r.Failed != 0 || r.NotTried != 0 {
			t.Fatalf("%+v %v", r, err)
		}
		if n := strings.Count(log, "waiting for it"); n < 2 {
			t.Errorf("%d waits noted: %q", n, log)
		}
	})
}

// A cancel while waiting ends the wait at once with the counts so far; so
// does one right after a finished copy, which is still counted.
func TestRestoreCancel(t *testing.T) {
	t.Run("while waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newBucket(4)
			f.fault = func(f *bucketFake, _ *http.Request) string {
				if f.copy["k0"] >= 1 {
					return "dial"
				}
				return ""
			}
			ctx, cancel := context.WithCancel(context.Background())
			go func() { time.Sleep(10 * time.Second); cancel() }()
			start := time.Now()
			r, _, err := restoreAll(t, f, ctx)
			if !errors.Is(err, context.Canceled) || r.Restored != 1 || time.Since(start) > 20*time.Second {
				t.Fatalf("%+v %v after %v", r, err, time.Since(start))
			}
		})
	})
	t.Run("after a finished copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newBucket(4)
			ctx, cancel := context.WithCancel(context.Background())
			f.afterCopy = func(_ *bucketFake, key string) error {
				if key == "k1" {
					cancel()
				}
				return nil
			}
			r, _, err := restoreAll(t, f, ctx)
			if !errors.Is(err, context.Canceled) || r.Restored != 2 {
				t.Fatalf("%+v %v, want the finished copy counted", r, err)
			}
		})
	})
}

// A HeadObject that fails for any reason but 404 is an error, not a panic.
func TestCurrentHeadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBucket(1)
		f.fault = func(*bucketFake, *http.Request) string { return "503" }
		if _, err := f.admin().current(context.Background(), "bk", "k0"); err == nil {
			t.Error("a 503 head was no error")
		}
		cut := &http.Client{Transport: roundFunc(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })}
		a := Admin{Endpoint: "http://x:1", AccessKey: "k", SecretKey: "s", HTTP: cut}
		if _, err := a.current(context.Background(), "bk", "k0"); err == nil {
			t.Error("a cut connection was no error")
		}
	})
}

type roundFunc func(*http.Request) (*http.Response, error)

func (f roundFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// What counts as trouble decides between "wait for the server" and "this key failed".
func TestTrouble(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"dial":          {&DialError{errors.New("s3 is not running")}, true},
		"dial deadline": {&DialError{context.DeadlineExceeded}, true},
		"final dial":    {&DialError{final{errors.New("too old")}}, false},
		"cut":           {io.ErrUnexpectedEOF, true},
	} {
		if got := trouble(context.Background(), c.err); got != c.want {
			t.Errorf("%s: trouble = %v, want %v", name, got, c.want)
		}
	}
}

// A single 500 on a copy is tried once more, as the SDK's own retry is off there.
func TestRestoreOneOff500(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, hit := newBucket(3), false
		f.fault = func(_ *bucketFake, r *http.Request) string {
			if !hit && r.Header.Get("X-Amz-Copy-Source") != "" {
				hit = true
				return "500"
			}
			return ""
		}
		if r, _, err := restoreAll(t, f, context.Background()); err != nil || r.Restored != 3 || r.Failed != 0 {
			t.Fatalf("%+v %v", r, err)
		}
	})
}
