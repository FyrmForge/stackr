package docker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/docker/client"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func transportClient(t *testing.T, f roundTrip) *Client {
	t.Helper()
	c, err := client.NewClientWithOpts(client.WithHost("tcp://node:1"), client.WithHTTPClient(&http.Client{Transport: f}))
	if err != nil {
		t.Fatal(err)
	}
	return &Client{cli: c}
}

// A node that takes the request and never answers: the opening ends.
func TestStreamLogsOpenBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := transportClient(t, func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(time.Hour):
				return nil, errors.New("never bounded")
			}
		})
		start := time.Now()
		_, _, err := d.StreamLogs(context.Background(), "c1", 10)
		if !errors.Is(err, context.DeadlineExceeded) || !Unreachable(err) || time.Since(start) != 15*time.Second {
			t.Errorf("err %v after %s", err, time.Since(start))
		}
	})
}

// The bound is on the opening alone, and stopping the follow lets go of the
// request.
func TestStreamLogsBodyOutlivesTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var req context.Context
		d := transportClient(t, func(r *http.Request) (*http.Response, error) {
			req = r.Context()
			body, w := io.Pipe()
			context.AfterFunc(req, func() { _ = w.CloseWithError(req.Err()) })
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: r}, nil
		})
		_, stop, err := d.StreamLogs(context.Background(), "c1", 10)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if req.Err() != nil {
			t.Fatal("the follow ended with the opening's bound")
		}
		stop()
		synctest.Wait()
		if req.Err() == nil {
			t.Error("the request is still held after stop")
		}
	})
}
