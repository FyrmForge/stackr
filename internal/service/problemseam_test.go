package service

import (
	"strings"
	"testing"
)

// A moved forward auth address sits beside a backup group as its own line: it
// is never merged or retried, a dismissed one stays away while the watch keeps
// finding the same move, and the next move after a clear shows again.
func TestFwdProblemBesideBackupGroup(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	o := w.orch
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	for _, id := range []string{"a", "b"} {
		backupSchedule(t, w, id)
		schedFail(o, id, destFail("d1", "unreachable", "cannot reach s3", "x"))
	}
	key := strings.TrimPrefix(fwdAddrKey(mon.ID), "alert.")
	see := func(fwd, group bool) {
		t.Helper()
		ps, err := o.Problems(ctx)
		must(t, err)
		p, ok := problemByKey(ps, key)
		if ok != fwd || (ok && (p.CanRetry || !p.CanDismiss || len(p.Members) > 0 || !strings.HasPrefix(p.Message, "mon in dev: "))) {
			t.Fatalf("forward auth problem = %+v, want shown %v", p, fwd)
		}
		g, ok := problemByKey(ps, "group.backup|d1|unreachable")
		if ok != group || (ok && len(g.Members) != 2) {
			t.Fatalf("group = %+v, want shown %v", g, group)
		}
	}
	see(false, true)
	dns.set("auth.lan", "192.168.1.104")
	o.fwdWatch(ctx, false)
	see(true, true)
	if _, err := o.RetryProblem(ctx, key); err == nil {
		t.Fatal("a forward auth problem was retried")
	}
	must(t, o.DismissProblem(ctx, "group.backup|d1|unreachable"))
	see(true, false) // dismissing the group leaves the other line
	must(t, o.DismissProblem(ctx, key))
	o.fwdWatch(ctx, false)
	see(false, false)
	dns.set("auth.lan", "192.168.1.103") // back: cleared, dismissal and all
	o.fwdWatch(ctx, false)
	if o.hasProblem(ctx, fwdAddrKey(mon.ID)) {
		t.Fatal("the row stayed after the address was right again")
	}
	dns.set("auth.lan", "192.168.1.104")
	o.fwdWatch(ctx, false)
	see(true, false)
}
