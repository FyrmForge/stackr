package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

func bytesReader(b []byte) io.Reader {
	if b == nil {
		return nil
	}
	return bytes.NewReader(b)
}

type reply struct {
	status int
	body   []byte
	err    error
}

// ask sends one question and decodes the answer into out. Deadline: 10s for
// a read, 30s for a write, never past ctx. Whatever the connector does, the
// result is an answer or an error that names it.
func (k *Kind) ask(ctx context.Context, write bool, path string, req request, out any) error {
	body, err := json.Marshal(req)
	if err != nil || len(body) > MaxBody {
		return errs.Refusedf("%s: the request is too large to send", k.label)
	}
	d := ReadTimeout
	if write {
		d = WriteTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	ch := make(chan reply, 1)
	go func() {
		s, b, err := k.call(ctx, http.MethodPost, path, body)
		ch <- reply{s, b, err}
	}()
	var r reply
	select {
	case r = <-ch:
	case <-ctx.Done():
		return k.retry("did not answer in time")
	}
	switch {
	case r.err != nil && ctx.Err() != nil:
		return k.retry("did not answer in time")
	case r.err != nil:
		return unreachable{k.retry("could not be reached").(Retry)}
	case len(r.body) > MaxBody:
		return k.malformed("the answer is too large")
	case r.status != http.StatusOK:
		return k.failure(r.status, r.body)
	}
	if len(bytes.TrimSpace(r.body)) == 0 {
		if _, ok := out.(*empty); ok {
			return nil
		}
		return k.malformed("the answer is empty")
	}
	if err := decode(r.body, out); err != nil {
		return k.malformed(err.Error())
	}
	return nil
}

// unreachable is a Retry for a connector, or the node that hosts it, that
// could not be reached at all (not a slow or a refusing connector).
type unreachable struct{ Retry }

func (e unreachable) Unwrap() error { return e.Retry }

func isUnreachable(err error) bool {
	var u unreachable
	return errors.As(err, &u)
}

func (k *Kind) retry(why string) error {
	return Retry{errs.Refused{Msg: fmt.Sprintf("%s %s. Try again in a minute.", k.label, why)}}
}

// malformed is a refusal for an answer that cannot be used. why may quote
// what the connector sent (the decoder names an unknown field), so only its
// first 200 bytes are kept, as plain text.
func (k *Kind) malformed(why string) error {
	if len(why) > 200 {
		why = strings.ToValidUTF8(why[:200], "") + "..."
	}
	why = connectors.PlainText(why)
	return errs.Refusedf("%s sent an answer stackr could not use: %s", k.label, why)
}

// failure maps a wire error to the error types the built in kinds return.
func (k *Kind) failure(status int, body []byte) error {
	var e errBody
	if decode(body, &e) != nil || e.Error.Kind == "" {
		if status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests {
			return k.retry("is busy")
		}
		return errs.Refusedf("%s refused the request (HTTP %d)", k.label, status)
	}
	msg := clean(e.Error.Message)
	switch e.Error.Kind {
	case kindInvalid:
		var all []error
		for _, f := range e.Error.Fields {
			if m := clean(f.Message); m != "" && len(f.Field) <= 64 && !hasControl(f.Field, false) {
				all = append(all, errs.Invalid{Field: f.Field, Msg: m})
			}
		}
		if len(all) == 0 {
			return k.malformed("an invalid field answer names no field")
		}
		return errors.Join(all...)
	case kindRetry:
		if msg == "" {
			msg = "is busy"
		}
		return Retry{errs.Refused{Msg: fmt.Sprintf("%s: %s", k.label, msg)}}
	case kindRefused:
		if msg == "" {
			return errs.Refusedf("%s refused the request", k.label)
		}
		return errs.Refusedf("%s: %s", k.label, msg)
	}
	return k.malformed("an error of an unknown kind")
}
