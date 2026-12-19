package service

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Each step of a move says how far it is and what it waits for, in words.
func TestMoveOfWords(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		row  store.IngressCutover
		want string
	}{
		{store.IngressCutover{Direction: cutToPrivate, Step: stepRoutes}, "Going private, 1 of 4: closing the public address."},
		{store.IngressCutover{Direction: cutToPrivate, Step: stepRoutes, Error: "Waiting for the proxy on h4 to apply the change."}, "Going private, 1 of 4: waiting for the proxy on h4 to apply the change."},
		{store.IngressCutover{Direction: cutToPrivate, Step: stepRecords, Error: "Waiting for the public DNS records to be removed."}, "Going private, 2 of 4: waiting for the public DNS records to be removed."},
		{store.IngressCutover{Direction: cutToPrivate, Step: stepSplit, Error: "Waiting for the Tailscale connector to reach wiki.example.org on its private listener."}, "Going private, 3 of 4: waiting for the Tailscale connector to reach wiki.example.org on its private listener."},
		{store.IngressCutover{Direction: cutToPrivate, Step: stepSplit, Error: "Waiting because the site answers 502."}, "Going private, 3 of 4: waiting because the site answers 502."},
		{store.IngressCutover{Direction: cutToPrivate, Step: stepSplit, Generation: cutPublished, Error: "Waiting for the Tailscale connector to apply the DNS change."}, "Going private, 4 of 4: waiting for the Tailscale connector to apply the DNS change."},
		{store.IngressCutover{Direction: cutToPrivate, Step: stepSplit, Generation: cutParked}, "Going private, 3 of 4: waiting until it can be served privately."},
		{store.IngressCutover{Direction: cutToPublic, Step: stepRoutes, Error: "Waiting for the public DNS records to be written."}, "Going public, 1 of 3: waiting for the public DNS records to be written."},
		{store.IngressCutover{Direction: cutToPublic, Step: stepSplit}, "Going public, 2 of 3: removing the private DNS."},
		{store.IngressCutover{Direction: cutToPublic, Step: stepRetire, Error: "zone says no"}, "Going public, 3 of 3: closing the private address. It failed and tries again."},
	} {
		m, ok := moveOf(c.row)
		if !ok || m.Text != c.want {
			t.Errorf("%s/%s %q: got %q, want %q", c.row.Direction, c.row.Step, c.row.Error, m.Text, c.want)
		}
	}
	if _, ok := moveOf(store.IngressCutover{Direction: cutToPublic, Step: "done"}); ok {
		t.Error("a done row is not a move")
	}
}

// A stored cutover shows on the domain list of its tile, so the move survives
// a reload; a host that is not moving says nothing.
func TestDomainViewsCarryTheMove(t *testing.T) {
	t.Parallel()
	w, _, mon, ctx := dnsRig(t)
	_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev"})
	must(t, err)
	_, err = w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "other.acme.dev"})
	must(t, err)
	must(t, w.st.IngressCutovers.Upsert(ctx, store.IngressCutover{Host: "mon.acme.dev", Direction: cutToPrivate, Step: stepRecords, Acks: "[]"}))
	for _, v := range w.view(t, mon) {
		switch {
		case v.Host == "mon.acme.dev" && !strings.HasPrefix(v.Move, "Going private, 2 of 4: "):
			t.Errorf("moving host: %q", v.Move)
		case v.Host == "other.acme.dev" && v.Move != "":
			t.Errorf("other host: %q", v.Move)
		}
	}
}
