package render

import (
	"testing"
	"time"
)

// A container line carries docker's stream mark and timestamp; both come
// off, the time kept apart. A line without them stays whole.
func TestLogView(t *testing.T) {
	for in, want := range map[string][2]string{
		"O 2026-09-25T00:11:08.057377964Z done":  {"00:11:08", "done"},
		"E 2026-09-25T00:11:08.057377964Z ERROR": {"00:11:08", "ERROR"},
		"2026-09-25T00:11:08Z plain":             {"00:11:08", "plain"},
		"O not a time":                           {"", "O not a time"},
	} {
		l := LogView(in)
		at := ""
		if !l.Time.IsZero() {
			at = l.Time.In(time.UTC).Format(time.TimeOnly)
		}
		if at != want[0] || l.Text != want[1] {
			t.Errorf("LogView(%q) = %q %q, want %q", in, at, l.Text, want)
		}
	}
}

// A run log is never asked for a time, so it cannot resume, whatever the
// viewer sends and also after the file was trimmed.
func TestLogFeedRunLog(t *testing.T) {
	f := NewLogFeed("c|5|1")
	id, news := f.id(time.Unix(0, 5))
	if !f.Reset() || id != "-" || !news {
		t.Errorf("reset %v, id %q, new %v; want true, -, true", f.Reset(), id, news)
	}
}
