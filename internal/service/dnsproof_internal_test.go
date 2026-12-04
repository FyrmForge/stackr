package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// A label that says " org=" cannot stand in for the org: the real one comes
// first and the label is plain text.
func TestProofDetailPutsTheOrgFirst(t *testing.T) {
	org := "o1"
	if got, want := proofDetail(&org, " Evil org=o2\u202e"), "org=o1 connector=Evil org=o2"; got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if got := proofDetail(nil, "x"); got != "org=server connector=x" {
		t.Errorf("detail = %q", got)
	}
}

// stubDNS is a provider that takes a TXT write, answers a miss on every
// lookup and fails the first deletes it is told to.
type stubDNS struct {
	connectors.DNS
	failDeletes, deletes int
}

func (s *stubDNS) Append(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	return rs, nil
}

func (s *stubDNS) Delete(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	s.deletes++
	if s.deletes <= s.failDeletes {
		return nil, errors.New("provider busy")
	}
	return rs, nil
}

// A failed delete of the check records is tried once more; a second failure
// is only logged.
func TestProofRetriesTheDeleteOfItsRecordsOnce(t *testing.T) {
	for _, c := range []struct{ fail, want int }{{0, 1}, {1, 2}, {5, 2}} {
		p := &stubDNS{failDeletes: c.fail}
		s := proofSeams{
			lookup: func(context.Context, string) ([]string, error) { return nil, nil },
			waits:  []time.Duration{time.Millisecond},
			limit:  time.Second,
			retry:  time.Millisecond,
		}
		if err := s.run(context.Background(), p, "acme.dev", "x"); err == nil {
			t.Fatal("a miss passed")
		}
		if p.deletes != c.want {
			t.Errorf("%d failing deletes: %d delete calls, want %d", c.fail, p.deletes, c.want)
		}
	}
}
