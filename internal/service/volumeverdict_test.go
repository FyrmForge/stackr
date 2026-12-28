package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

func TestVolVerdictRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := storetest.Store(t)

	if _, ok, err := getVolVerdict(ctx, s.Settings, "v1"); ok || err != nil {
		t.Fatalf("missing record: found=%v err=%v", ok, err)
	}
	w, err := setVolVerdict(ctx, s.Settings, "v1", volVerdict{State: volWaiting, Dump: true})
	must(t, err)
	got, ok, err := getVolVerdict(ctx, s.Settings, "v1")
	must(t, err)
	if !ok || got.State != volWaiting || !got.Dump || got.FromBackup || got.Rev != w.Rev {
		t.Fatalf("round trip: found=%v got=%+v wrote=%+v", ok, got, w)
	}
	if got.Since.IsZero() || got.Since.Location() != time.UTC || !got.Since.Equal(w.Since) {
		t.Fatalf("since: got %v, wrote %v", got.Since, w.Since)
	}
}

func TestVolVerdictNewRevOnEverySet(t *testing.T) {
	ctx := context.Background()
	s := storetest.Store(t)
	r := volVerdict{State: volIncomplete, FromBackup: true, Since: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}

	first, err := setVolVerdict(ctx, s.Settings, "v1", r)
	must(t, err)
	second, err := setVolVerdict(ctx, s.Settings, "v1", r)
	must(t, err)
	if first.Rev == second.Rev {
		t.Fatal("same content, same rev")
	}
	must(t, clearVolVerdict(ctx, s.Settings, "v1"))
	third, err := setVolVerdict(ctx, s.Settings, "v1", r)
	must(t, err)
	if third.Rev == second.Rev {
		t.Fatal("set after clear reused a rev")
	}
}

func TestVolVerdictBrokenRecordIsError(t *testing.T) {
	ctx := context.Background()
	cases := map[string]string{
		"broken json":   `{"state":`,
		"unknown state": `{"state":"fine","rev":"x"}`,
		"empty rev":     `{"state":"waiting"}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			s := storetest.Store(t)
			must(t, s.Settings.Set(ctx, volVerdictKey+"v1", raw))
			_, ok, err := getVolVerdict(ctx, s.Settings, "v1")
			if err == nil || ok || !errors.Is(err, errVolVerdict) {
				t.Fatalf("found=%v err=%v, want the unreadable error", ok, err)
			}
		})
	}
	t.Run("set refuses unknown state", func(t *testing.T) {
		s := storetest.Store(t)
		if _, err := setVolVerdict(ctx, s.Settings, "v1", volVerdict{State: "fine"}); !errors.Is(err, errVolVerdict) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestVolVerdictExchange(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		a, b         bool
		wantA, wantB bool
	}{
		{name: "both", a: true, b: true, wantA: true, wantB: true},
		{name: "only a", a: true, wantB: true},
		{name: "only b", b: true, wantA: true},
		{name: "none"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := storetest.Store(t)
			var ra, rb volVerdict
			var err error
			if c.a {
				ra, err = setVolVerdict(ctx, s.Settings, "a", volVerdict{State: volWriting, Since: at})
				must(t, err)
			}
			if c.b {
				rb, err = setVolVerdict(ctx, s.Settings, "b", volVerdict{State: volWaiting, Dump: true, Since: at.Add(time.Hour)})
				must(t, err)
			}
			must(t, exchangeVolVerdicts(ctx, s.Settings, "a", "b"))

			gotA, okA, err := getVolVerdict(ctx, s.Settings, "a")
			must(t, err)
			gotB, okB, err := getVolVerdict(ctx, s.Settings, "b")
			must(t, err)
			if okA != c.wantA || okB != c.wantB {
				t.Fatalf("found a=%v b=%v, want a=%v b=%v", okA, okB, c.wantA, c.wantB)
			}
			if c.b && (gotA.State != volWaiting || !gotA.Dump || !gotA.Since.Equal(rb.Since) || gotA.Rev == rb.Rev) {
				t.Fatalf("a got %+v, want b's record with a fresh rev", gotA)
			}
			if c.a && (gotB.State != volWriting || !gotB.Since.Equal(ra.Since) || gotB.Rev == ra.Rev) {
				t.Fatalf("b got %+v, want a's record with a fresh rev", gotB)
			}
		})
	}
}

func TestVolVerdictClearWithOldRev(t *testing.T) {
	ctx := context.Background()
	s := storetest.Store(t)
	old, err := setVolVerdict(ctx, s.Settings, "v1", volVerdict{State: volWaiting})
	must(t, err)
	newer, err := setVolVerdict(ctx, s.Settings, "v1", volVerdict{State: volWriting})
	must(t, err)

	cleared, err := clearVolVerdictIf(ctx, s.Settings, "v1", old.Rev)
	must(t, err)
	if cleared {
		t.Fatal("old rev cleared the newer record")
	}
	got, ok, err := getVolVerdict(ctx, s.Settings, "v1")
	must(t, err)
	if !ok || got.Rev != newer.Rev {
		t.Fatalf("newer record gone or replaced: found=%v got=%+v", ok, got)
	}
	cleared, err = clearVolVerdictIf(ctx, s.Settings, "v1", newer.Rev)
	must(t, err)
	if !cleared {
		t.Fatal("current rev did not clear")
	}
	if _, ok, _ := getVolVerdict(ctx, s.Settings, "v1"); ok {
		t.Fatal("record still there after clear")
	}
}

func TestVolVerdictCopy(t *testing.T) {
	ctx := context.Background()
	s := storetest.Store(t)
	src, err := setVolVerdict(ctx, s.Settings, "from", volVerdict{State: volIncomplete, FromBackup: true})
	must(t, err)
	must(t, copyVolVerdict(ctx, s.Settings, "from", "to"))

	dst, ok, err := getVolVerdict(ctx, s.Settings, "to")
	must(t, err)
	if !ok || dst.State != volIncomplete || !dst.FromBackup || !dst.Since.Equal(src.Since) || dst.Rev == src.Rev {
		t.Fatalf("copy: found=%v got=%+v from=%+v", ok, dst, src)
	}
	if _, ok, _ := getVolVerdict(ctx, s.Settings, "from"); !ok {
		t.Fatal("copy removed the source")
	}
}

func TestVolVerdictBadBackupMark(t *testing.T) {
	ctx := context.Background()
	s := storetest.Store(t)
	must(t, markBadBackup(ctx, s.Settings, "run1"))
	if marked, err := isBadBackup(ctx, s.Settings, "run1"); !marked || err != nil {
		t.Fatalf("run1 marked=%v err=%v", marked, err)
	}
	if marked, err := isBadBackup(ctx, s.Settings, "run2"); marked || err != nil {
		t.Fatalf("run2 marked=%v err=%v", marked, err)
	}
}

func TestVolVerdictRollbackKeepsOldRecord(t *testing.T) {
	ctx := context.Background()
	s := storetest.Store(t)
	old, err := setVolVerdict(ctx, s.Settings, "v1", volVerdict{State: volWaiting})
	must(t, err)

	err = s.Tx(ctx, func(tx store.Tx) error {
		if _, err := setVolVerdict(ctx, tx.Settings, "v1", volVerdict{State: volWriting}); err != nil {
			return err
		}
		return errors.New("cut")
	})
	if err == nil {
		t.Fatal("tx did not fail")
	}
	got, ok, err := getVolVerdict(ctx, s.Settings, "v1")
	must(t, err)
	if !ok || got.State != volWaiting || got.Rev != old.Rev {
		t.Fatalf("rolled back record: found=%v got=%+v want %+v", ok, got, old)
	}
}
