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

// RetryableError is what the cause says (default no): the SDK and admin()
// retry a dial the cause calls transient, and fail at once on the rest.
func (e *DialError) RetryableError() bool {
	var r interface{ RetryableError() bool }
	return errors.As(e.Err, &r) && r.RetryableError()
}

// dialLimit bounds one connection setup: net/http runs the dial detached from
// the request, so a hung one would outlive it.
const dialLimit = 15 * time.Second

// NewDialClient is an HTTP client whose every connection comes from dial,
// whatever address the URL names (the host is only a label). One per Admin,
// not per SDK call: an idle connection lingers a few seconds, then closes.
func NewDialClient(dial func(ctx context.Context) (net.Conn, error)) *http.Client {
	return &http.Client{Transport: &http.Transport{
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
