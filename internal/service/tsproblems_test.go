package service

import (
	"context"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The Tailscale problems read well in the grouped list: plain lines (never a
// backup group), one short sentence that does not repeat the connector's name,
// the right link, and Dismiss by the one rule every problem has: a dismissed
// problem stays hidden while it stands, whatever its text becomes, and shows
// again only once it has cleared and opens anew.
func TestTailscaleProblemsInTheGroupedList(t *testing.T) {
	t.Parallel()
	p := newPauseWorld(t, "tailscale")
	ctx := context.Background()
	label := cmpLabel(p.in)
	listener := warnKey(p.in.ID, "listener")
	join := warnKey(p.in.ID, "join")
	blocked := "alert." + blockedProblem + "wiki.example.com"
	open := func() {
		p.orch.openProblem(ctx, listener, SevWarning, "The private listener is unavailable.")
		p.orch.openProblem(ctx, join, SevWarning, label+": The device could not join: i/o timeout")
		p.orch.raiseBlocked(ctx, privateFactsOf{Blocked: map[string]string{"wiki.example.com": tsNotConnectedWhy}})
	}
	open()
	find := func(key string) (Problem, bool) {
		ps, err := p.orch.Problems(ctx)
		must(t, err)
		i := slices.IndexFunc(ps, func(x Problem) bool { return x.Key == key })
		if i < 0 {
			return Problem{}, false
		}
		return ps[i], true
	}
	for key, want := range map[string]struct{ link, text string }{
		strings.TrimPrefix(listener, "alert."): {"/-/admin/connectors", "Open connectors"},
		strings.TrimPrefix(join, "alert."):     {"/-/admin/connectors", "Open connectors"},
		strings.TrimPrefix(blocked, "alert."):  {"/-/admin/domains", "Open domains"}, // a bound connector: the fix is in the domain rows
	} {
		x, ok := find(key)
		if !ok {
			t.Fatalf("%s is not in the list", key)
		}
		if len(x.Members) != 0 || strings.HasPrefix(x.Key, groupPrefix) || !x.CanDismiss {
			t.Errorf("%s is grouped or cannot be dismissed: %+v", key, x)
		}
		if x.Link != want.link || x.LinkText != want.text {
			t.Errorf("%s links to %q %q, want %q %q", key, x.Link, x.LinkText, want.link, want.text)
		}
		if n := utf8.RuneCountInString(x.Message); n > 110 {
			t.Errorf("%s is %d characters, the list cuts it: %q", key, n, x.Message)
		}
		if body, ok := strings.CutPrefix(x.Message, label+": "); ok && strings.HasPrefix(strings.ToLower(body), strings.ToLower(label)) {
			t.Errorf("%s repeats the connector name: %q", key, x.Message)
		}
	}

	// Dismiss hides one problem and no other.
	must(t, p.orch.DismissProblem(ctx, "xconn."+p.in.ID+".listener"))
	if _, ok := find(strings.TrimPrefix(listener, "alert.")); ok {
		t.Fatal("the dismissed problem is still listed")
	}
	if _, ok := find(strings.TrimPrefix(join, "alert.")); !ok {
		t.Fatal("another problem went with it")
	}
	// Standing: opened again every beat with the same text, it stays hidden
	// and its row is not written again.
	raw, _, _ := p.orch.store.Settings.Get(ctx, problemKey(listener))
	for range 3 {
		open()
	}
	if again, _, _ := p.orch.store.Settings.Get(ctx, problemKey(listener)); again != raw {
		t.Errorf("a beat rewrote the dismissed row:\n%s\n%s", raw, again)
	}
	if _, ok := find(strings.TrimPrefix(listener, "alert.")); ok {
		t.Fatal("the dismissed problem came back on the next beat")
	}
	// Its text changes while it stands (a pause that gains a failed removal): still hidden.
	p.orch.openProblem(ctx, listener, SevWarning, "The private listener could not start.")
	if _, ok := find(strings.TrimPrefix(listener, "alert.")); ok {
		t.Fatal("a new text brought a dismissed problem back")
	}
	// It clears and opens anew: shown again, not dismissed.
	p.orch.clearProblem(ctx, listener)
	p.orch.openProblem(ctx, listener, SevWarning, "The private listener is unavailable.")
	if x, ok := find(strings.TrimPrefix(listener, "alert.")); !ok || x.Message != "The private listener is unavailable." {
		t.Fatalf("a problem that opened anew stays hidden: %+v", x)
	}
	// A worse severity shows it again too.
	must(t, p.orch.DismissProblem(ctx, "xconn."+p.in.ID+".listener"))
	p.orch.openProblem(ctx, listener, SevCritical, "The private listener is unavailable.")
	if _, ok := find(strings.TrimPrefix(listener, "alert.")); !ok {
		t.Fatal("a rising severity stays hidden")
	}
}

// proxy.private.<node> is a node problem: its link must not read the whole
// tail as a node id, or the list drops the problem as one about a deleted node.
func TestPrivateListenerProblemKeepsItsLink(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	ns, err := w.orch.Nodes(ctx)
	must(t, err)
	w.orch.openProblem(ctx, "alert."+privateProblem+ns[0].ID, SevWarning, "Private sites are closed: the Tailscale listener could not be set up: boom")
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	i := slices.IndexFunc(ps, func(x Problem) bool { return x.Key == privateProblem+ns[0].ID })
	if i < 0 || ps[i].LinkText != "Open node" || !strings.HasSuffix(ps[i].Link, "node:"+ns[0].ID) {
		t.Fatalf("problems = %+v", ps)
	}
}
