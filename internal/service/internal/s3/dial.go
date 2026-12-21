package s3

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// DialError is what the dial func of NewDialClient failed with. The SDK and
// net/http wrap a dial error in many layers; the Admin methods hand the
// caller this one's cause alone.
type DialError struct{ Err error }

func (e *DialError) Error() string { return e.Err.Error() }
func (e *DialError) Unwrap() error { return e.Err }

// RetryableError: a dial is worth repeating unless its cause says otherwise
// (RetryableError false) or the request is over (ctx ended).
func (e *DialError) RetryableError() bool {
	if errors.Is(e.Err, context.Canceled) || errors.Is(e.Err, context.DeadlineExceeded) {
		return false
	}
	var r interface{ RetryableError() bool }
	return !errors.As(e.Err, &r) || r.RetryableError()
}

// dialLimit bounds one connection setup: net/http runs the dial detached from
// the request, so a hung one would outlive it.
const dialLimit = 25 * time.Second

// NewDialClient is an HTTP client whose every connection comes from dial,
// whatever address the URL names (the host is only a label). One per Admin,
// not per SDK call: an idle connection lingers a few seconds, then closes.
func NewDialClient(dial func(ctx context.Context) (net.Conn, error)) *http.Client {
	return &http.Client{CheckRedirect: followSameMethod, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, dialLimit)
			defer cancel()
			c, err := dial(ctx)
			if err != nil {
				return nil, &DialError{err}
			}
			return c, nil
		},
		IdleConnTimeout: 5 * time.Second,
	}}
}

// unDial turns a dial failure anywhere in *err into its cause.
func unDial(err *error) {
	var d *DialError
	if errors.As(*err, &d) {
		*err = d.Err
	}
}

// keyErr is err for one key of a Restore: its dial cause alone, else key: err.
func keyErr(key string, err error) error {
	var d *DialError
	if errors.As(err, &d) {
		return d.Err
	}
	return fmt.Errorf("%s: %w", key, err)
}

// followSameMethod is the SDK's own rule: only 307 and 308 are followed, as
// they keep the method; a 301/302/303 would turn a PUT into a GET that may
// answer 200.
func followSameMethod(r *http.Request, via []*http.Request) error {
	if c := r.Response.StatusCode; (c != http.StatusTemporaryRedirect && c != http.StatusPermanentRedirect) || len(via) >= 10 {
		return http.ErrUseLastResponse
	}
	return nil
}
