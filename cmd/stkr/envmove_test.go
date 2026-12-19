package main

import (
	"strings"
	"testing"
)

func TestReviewedEnvMoveCLI(t *testing.T) {
	const path = "/api/v1/orgs/acme/stacks/shop/envs/prod/backup-move"
	const review = `{"placement":"far","from_placement":"near","destination_label":"Off box","destination_id":"d1","keep_dns":true,"review":"reviewed","volumes":["uploads"]}`
	const plan = `POST ` + path + `/plan {"destination_id":"d1","keep_dns":true,"placement":"far"}`
	const start = `POST ` + path + ` {"destination_id":"d1","keep_dns":true,"placement":"far","review":"reviewed"}`
	args := []string{"env", "move", "far", "--stack", "shop", "--env", "prod", "--destination", "d1", "--keep-dns"}
	answers := map[string]string{"/backup-move/plan": review, "/backup-move": `{"move_id":"m1","job_id":"j1"}`}
	r := fake(t, answers)
	code, out, errw := cli(t, args...)
	if code != 3 || !strings.Contains(out, "uploads") || !strings.Contains(out, "Off box") || !strings.Contains(errw, "Move acme/shop/prod to far?") {
		t.Fatalf("unconfirmed move = %d %q %q", code, out, errw)
	}
	if w := writes(r); len(w) != 1 || w[0] != plan {
		t.Fatalf("unconfirmed requests = %v", w)
	}
	r = fake(t, answers)
	code, out, errw = cli(t, append([]string{"--json"}, append(args, "--plan")...)...)
	if code != 0 || !strings.Contains(out, `"review": "reviewed"`) || len(writes(r)) != 1 {
		t.Fatalf("review only = %d %q %q, requests %v", code, out, errw, writes(r))
	}
	r = fake(t, answers)
	code, _, errw = cli(t, append(args, "--review", "stale", "--yes")...)
	if code != 1 || !strings.Contains(errw, "move plan changed") || len(writes(r)) != 1 {
		t.Fatalf("stale review = %d %q, requests %v", code, errw, writes(r))
	}
	r = fake(t, answers)
	code, out, errw = cli(t, append(args, "--review", "reviewed", "--yes", "--no-wait")...)
	if code != 0 || !strings.Contains(out, "m1") || !strings.Contains(out, "j1") {
		t.Fatalf("start = %d %q %q", code, out, errw)
	}
	if w := writes(r); len(w) != 2 || w[0] != plan || w[1] != start {
		t.Fatalf("confirmed requests = %v", w)
	}
}

func TestEnvMoveStatusAndCancelCLI(t *testing.T) {
	const path = "/api/v1/orgs/acme/stacks/shop/envs/prod/backup-move"
	const safe = `{"move_id":"m1","job_id":"j4","phase":"queued","to_placement":"far","can_cancel":true,"active":true}`
	scope := []string{"--stack", "shop", "--env", "prod"}
	r := fake(t, map[string]string{"/backup-move": safe})
	code, out, errw := cli(t, append([]string{"env", "move-status", "m1"}, scope...)...)
	if code != 0 || !strings.Contains(out, "Current job j4") || len(r.reqs) != 1 || r.reqs[0] != "GET "+path+"?move_id=m1 " {
		t.Fatalf("status = %d %q %q, requests %v", code, out, errw, r.reqs)
	}
	r = fake(t, map[string]string{"/backup-move": safe})
	code, _, errw = cli(t, append([]string{"env", "move-cancel", "m1"}, scope...)...)
	if code != 3 || len(writes(r)) != 0 {
		t.Fatalf("unconfirmed cancel = %d %q, writes %v", code, errw, writes(r))
	}
	r = fake(t, map[string]string{"/backup-move": safe})
	code, out, errw = cli(t, append([]string{"--yes", "env", "move-cancel", "m1"}, scope...)...)
	if w := writes(r); code != 0 || !strings.Contains(out, "Cancelled move m1") || len(w) != 1 || w[0] != `POST `+path+`/cancel {"job_id":"j4","move_id":"m1"}` {
		t.Fatalf("cancel = %d %q %q, writes %v", code, out, errw, w)
	}
	r = fake(t, map[string]string{"/backup-move": strings.Replace(safe, `"can_cancel":true`, `"can_cancel":false`, 1)})
	code, _, errw = cli(t, append([]string{"--yes", "env", "move-cancel"}, scope...)...)
	if code != 1 || !strings.Contains(errw, "cannot be safely cancelled") || len(writes(r)) != 0 {
		t.Fatalf("unsafe cancel = %d %q, writes %v", code, errw, writes(r))
	}
}

func TestEnvMoveRecoverCLI(t *testing.T) {
	const path = "/api/v1/orgs/acme/stacks/shop/envs/prod/backup-move"
	const stopped = `{"move_id":"m1","job_id":"j4","phase":"cleaning","step":"clean-source","recovery_action":"keep-target","active":true,"needs_attention":true}`
	args := []string{"env", "move-recover", "m1", "--stack", "shop", "--env", "prod", "--no-wait"}
	answers := map[string]string{"/backup-move": stopped, "/backup-move/recover": `{"move_id":"m1","job_id":"j5"}`}
	r := fake(t, answers)
	code, _, errw := cli(t, args...)
	if code != 3 || !strings.Contains(errw, "inspected both nodes and job j4") || len(writes(r)) != 0 {
		t.Fatalf("unconfirmed recovery = %d %q, writes %v", code, errw, writes(r))
	}
	r = fake(t, answers)
	code, out, errw := cli(t, append(args, "--yes")...)
	if w := writes(r); code != 0 || !strings.Contains(out, "j5") || len(w) != 1 ||
		w[0] != `POST `+path+`/recover {"action":"keep-target","confirmed":true,"job_id":"j4","move_id":"m1","step":"clean-source"}` {
		t.Fatalf("confirmed recovery = %d %q %q, writes %v", code, out, errw, w)
	}
}
