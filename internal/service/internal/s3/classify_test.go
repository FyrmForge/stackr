package s3

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
)

type apiErr struct {
	code   string
	status int
}

func (e apiErr) Error() string       { return "api " + e.code }
func (e apiErr) ErrorCode() string   { return e.code }
func (e apiErr) HTTPStatusCode() int { return e.status }

func TestClassify(t *testing.T) {
	t.Parallel()
	timeout := &url.Error{Op: "Put", URL: "https://s3.example.com/b/k", Err: &net.OpError{Op: "dial", Err: errTimeout{}}}
	for _, tt := range []struct {
		name, class, text string
		err               error
	}{
		{"timeout", ClassUnreachable, "cannot reach s3.example.com", fmt.Errorf("operation error S3: PutObject: %w", timeout)},
		{"dns", ClassUnreachable, "cannot reach s3.example.com", fmt.Errorf("x: %w", &net.DNSError{Err: "no such host", Name: "s3.example.com"})},
		{"x509", ClassTLS, "s3.example.com has a bad certificate", fmt.Errorf("x: %w", &url.Error{Err: x509.UnknownAuthorityError{}})},
		{"denied", ClassAuth, "s3.example.com refused the credentials", fmt.Errorf("x: %w", apiErr{"AccessDenied", 403})},
		{"key", ClassAuth, "s3.example.com refused the credentials", apiErr{"InvalidAccessKeyId", 403}},
		{"status", ClassAuth, "s3.example.com refused the credentials", apiErr{"Whatever", 401}},
		{"bucket", ClassBucket, "bucket b is missing on s3.example.com", apiErr{"NoSuchBucket", 404}},
		{"other", "code:SlowDown", "s3.example.com answered SlowDown", apiErr{"SlowDown", 503}},
		{"plain", "", "", errors.New("disk full")},
	} {
		class, text := Classify(tt.err, "https://user:pw@s3.example.com/path", "b")
		if class != tt.class || text != tt.text {
			t.Errorf("%s: %q %q, want %q %q", tt.name, class, text, tt.class, tt.text)
		}
	}
}

type errTimeout struct{}

func (errTimeout) Error() string   { return "i/o timeout" }
func (errTimeout) Timeout() bool   { return true }
func (errTimeout) Temporary() bool { return true }

// A public-only bucket on a loopback address is refused by its own dialer:
// that is waiting for approval, not an unreachable host. A cancel is no class.
func TestClassifyApprovalAndCancel(t *testing.T) {
	t.Parallel()
	f := newFakeS3(t)
	b := f.bucket()
	b.PublicOnly = true
	err := b.Put(context.Background(), "k", strings.NewReader("x"))
	if err == nil {
		t.Fatal("a loopback endpoint was reached")
	}
	class, text := Classify(err, b.Endpoint, b.Bucket)
	if class != ClassApproval || !strings.HasSuffix(text, " waits for admin approval") {
		t.Errorf("%q %q (%v)", class, text, err)
	}
	canceled := &url.Error{Op: "Put", URL: "https://s3.example.com", Err: context.Canceled}
	if class, _ := Classify(canceled, "https://s3.example.com", "b"); class != "" {
		t.Errorf("a cancel got class %q", class)
	}
}
