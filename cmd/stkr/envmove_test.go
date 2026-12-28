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

func TestEnvMoveRepairCLI(t *testing.T) {
	const path = "/api/v1/orgs/acme/stacks/shop/envs/prod/backup-move"
	const state = `{"move_id":"m1","job_id":"j4","phase":"starting","step":"promote-release","recovery_action":"repair-promotion","active":true,"needs_attention":true}`
	const review = `{"move_id":"m1","job_id":"j4","step":"promote-release","release_id":"rel-17","release_number":17,"target":"far","review":"reviewed","slots":[{"tile":"web","replicas":2,"ordinals":[1,3]}]}`
	const start = `POST ` + path + `/recover {"action":"repair-promotion","confirmed":true,"job_id":"j4","move_id":"m1","review":"reviewed","step":"promote-release"}`
	args := []string{"env", "move-recover", "m1", "--stack", "shop", "--env", "prod", "--no-wait"}
	answers := map[string]string{"/backup-move": state, "/backup-move/repair-plan": review, "/backup-move/recover": `{"move_id":"m1","job_id":"j5"}`}
	r := fake(t, answers)
	code, out, errw := cli(t, append(args, "--plan", "--yes")...)
	if code != 0 || !strings.Contains(out, "Repair release 17 on far") || !strings.Contains(out, "web · replicas 1, 3") || len(writes(r)) != 0 {
		t.Fatalf("review only = %d %q %q, requests %v", code, out, errw, r.reqs)
	}
	r = fake(t, answers)
	code, _, errw = cli(t, args...)
	if code != 3 || !strings.Contains(errw, "start only the reviewed missing replicas") || len(writes(r)) != 0 {
		t.Fatalf("unconfirmed repair = %d %q, requests %v", code, errw, r.reqs)
	}
	r = fake(t, answers)
	code, _, errw = cli(t, append(args, "--yes")...)
	if code != 2 || !strings.Contains(errw, "--yes requires the fingerprint from --plan") || len(r.reqs) != 1 || len(writes(r)) != 0 {
		t.Fatalf("--yes without prior review = %d %q, requests %v", code, errw, r.reqs)
	}
	r = fake(t, answers)
	code, _, errw = cli(t, append(args, "--review", "old", "--yes")...)
	if code != 1 || !strings.Contains(errw, "repair plan changed") || len(writes(r)) != 0 {
		t.Fatalf("stale repair = %d %q, requests %v", code, errw, r.reqs)
	}
	r = fake(t, answers)
	code, out, errw = cli(t, append(args, "--review", "reviewed", "--yes")...)
	if w := writes(r); code != 0 || !strings.Contains(out, "j5") || len(w) != 1 || w[0] != start {
		t.Fatalf("confirmed repair = %d %q %q, writes %v", code, out, errw, w)
	}
}

func TestEnvMoveBackupRetentionCLI(t *testing.T) {
	const status = `{"move_id":"current","phase":"copying","archive":{"move_id":"current","state":"pending"},"archive_history":[
		{"move_id":"completed","state":"completed","saved":2,"failed":1},{"move_id":"scheduled","state":"completed","delete_after":"2026-12-26T08:00:00Z"},
		{"move_id":"deleted","state":"deleted","delete_after":"2026-12-25T08:00:00Z","deleted_at":"2026-12-25T09:00:00Z"},
		{"move_id":"partial","state":"partial","saved":1,"failed":1},
		{"move_id":"expiring","state":"expiring"},
		{"move_id":"legacy","released_at":"2026-12-19T08:00:00Z"}]}`
	r := fake(t, map[string]string{"/backup-move": status})
	args := []string{"env", "move-status", "--stack", "shop", "--env", "prod"}
	code, out, errw := cli(t, args...)
	for _, want := range []string{
		"Move current: backup upload pending",
		"Move completed: backup uploads completed",
		"2 uploaded · 1 failed",
		"Move scheduled: move backups eligible for automatic deletion after 2026-12-26T08:00:00Z",
		"Move deleted: move backups deleted at 2026-12-25T09:00:00Z",
		"Move partial: partial backup history",
		"1 uploaded · 1 failed",
		"Move expiring: backup deletion in progress",
		"Move legacy: legacy archive protection released at 2026-12-19T08:00:00Z",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("missing %q: code %d out %q err %q", want, code, out, errw)
		}
	}
	code, out, errw = cli(t, append(args, "--json")...)
	if code != 0 || !strings.Contains(out, `"delete_after": "2026-12-26T08:00:00Z"`) ||
		!strings.Contains(out, `"deleted_at": "2026-12-25T09:00:00Z"`) {
		t.Fatalf("JSON retention: code %d out %q err %q", code, out, errw)
	}
	if got := writes(r); len(got) != 0 {
		t.Fatalf("status made writes: %v", got)
	}
}

// A kept volume that the move leaves on the source is named in the plan
// print, and nothing is printed when no volume stays.
func TestEnvMovePlanNamesKeptVolumes(t *testing.T) {
	args := []string{"env", "move", "far", "--stack", "shop", "--env", "prod", "--plan"}
	fake(t, map[string]string{"/backup-move/plan": `{"placement":"far","from_placement":"near","volumes":["uploads"],"stays":["old"],"review":"reviewed"}`})
	code, out, errw := cli(t, args...)
	if code != 0 || !strings.Contains(out, "Kept volumes stay on near: old.") {
		t.Fatalf("plan with a kept volume = %d %q %q", code, out, errw)
	}
	fake(t, map[string]string{"/backup-move/plan": `{"placement":"far","from_placement":"near","volumes":["uploads"],"stays":[],"review":"reviewed"}`})
	code, out, errw = cli(t, args...)
	if code != 0 || strings.Contains(out, "Kept volumes") {
		t.Fatalf("plan without kept volumes = %d %q %q", code, out, errw)
	}
}
