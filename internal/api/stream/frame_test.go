package stream

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
)

// A line end of any kind in an HTML body stays inside its frame: a carriage
// return in a log line cannot start a field or an event of its own.
func TestHTMLBodyCannotSplitTheFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), rec)
	allow(c)
	if err := event(c, "line", HTML("a\revent: error\rdata: x\r\nb\nc")); err != nil {
		t.Fatal(err)
	}
	got := rec.Body.String()
	want := "event: line\ndata: a\ndata: event: error\ndata: data: x\ndata: b\ndata: c\n\n"
	if got != want {
		t.Fatalf("frame %q, want %q", got, want)
	}
	if strings.Contains(got, "\r") || strings.Count(got, "\n\n") != 1 {
		t.Fatalf("frame is split: %q", got)
	}
}
