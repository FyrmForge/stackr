package main

import (
	"strings"
	"testing"
)

func TestReviewedMoveAndPromoteCLI(t *testing.T) {
	const path = "/api/v1/orgs/acme/stacks/shop/envs/prod/promote/r9"
	const review = `{"release_id":"r9","destination_id":"d1","keep_dns":true,"review":"approved-review","move":{"placement":"far","from_placement":"near","destination_label":"Off box","volumes":["uploads"]},"release":{"release":9}}`
	answers := map[string]string{"/releases": `[{"id":"r9","number":9}]`, "/move-plan": review, "/move": `{"move_id":"m1","job_id":"j1"}`}
	args := []string{"promote", "9", "--stack", "shop", "--env", "prod", "--move", "--backup-destination", "d1", "--keep-dns"}
	r := fake(t, answers)
	code, out, errw := cli(t, args...)
	if code != 3 || !strings.Contains(out, "uploads") || !strings.Contains(errw, "Move acme/shop/prod to far and promote release 9?") || len(writes(r)) != 0 {
		t.Fatalf("unconfirmed = %d %q %q, requests %v", code, out, errw, r.reqs)
	}
	if !strings.Contains(strings.Join(r.reqs, "\n"), "GET "+path+"/move-plan?destination_id=d1&keep_dns=true ") {
		t.Fatalf("review request not scoped to the chosen release and options: %v", r.reqs)
	}
	r = fake(t, answers)
	code, out, errw = cli(t, append(args, "--json", "--dry-run")...)
	if code != 0 || !strings.Contains(out, `"review": "approved-review"`) || len(writes(r)) != 0 {
		t.Fatalf("dry run = %d %q %q, requests %v", code, out, errw, r.reqs)
	}
	r = fake(t, answers)
	code, _, errw = cli(t, append(args, "--move-review", "stale", "--yes")...)
	if code != 1 || !strings.Contains(errw, "plan changed") || len(writes(r)) != 0 {
		t.Fatalf("stale review = %d %q, requests %v", code, errw, r.reqs)
	}
	r = fake(t, answers)
	code, out, errw = cli(t, append(args, "--move-review", "approved-review", "--yes", "--no-wait")...)
	if w := writes(r); code != 0 || !strings.Contains(out, "m1") || len(w) != 1 ||
		w[0] != `POST `+path+`/move {"destination_id":"d1","keep_dns":true,"review":"approved-review"}` {
		t.Fatalf("confirmed = %d %q %q, requests %v", code, out, errw, r.reqs)
	}
	for _, outcome := range []struct {
		state string
		code  int
	}{
		{state: "applied", code: 0},
		{state: "not_applied", code: 1},
	} {
		answers["/backup-move"] = `{"move_id":"m1","phase":"done","promotion":{"release_id":"r9","release_number":9,"state":"` + outcome.state + `"}}`
		r = fake(t, answers)
		code, out, errw = cli(t, append(args, "--yes")...)
		if code != outcome.code || !strings.Contains(out, outcome.state) || !strings.Contains(strings.Join(r.reqs, "\n"), "/backup-move?move_id=m1 ") {
			t.Fatalf("move release result = %d %q %q, requests %v", code, out, errw, r.reqs)
		}
	}
}
