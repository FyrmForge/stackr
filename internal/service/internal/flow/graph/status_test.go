package graph

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestServiceWord(t *testing.T) {
	deployFailed := &store.Job{Kind: "deploy", State: "failed"}
	for _, c := range []struct {
		name string
		word string // tile.State's container word
		up   int
		job  *store.Job
		want string
	}{
		{"all replicas up", "running", 3, nil, "running"},
		{"some replicas down", "degraded", 2, nil, "degraded"},
		{"a replica unhealthy", "unhealthy", 3, nil, "unhealthy"},
		{"failed deploy, old version runs", "running", 1, deployFailed, "degraded"},
		{"failed deploy, old version partly up", "degraded", 1, deployFailed, "degraded"},
		{"failed deploy, old version unhealthy", "unhealthy", 1, deployFailed, "unhealthy"},
		{"failed deploy, nothing runs", "stopped", 0, deployFailed, "error"},
		{"failed deploy, never ran", "none", 0, deployFailed, "error"},
		{"failed backup over a healthy tile", "running", 1, &store.Job{Kind: "backup", State: "failed"}, "running"},
		{"failed env-wide promote over a running tile", "running", 1, &store.Job{Kind: "promote", State: "failed"}, "running"},
		{"deploy in flight", "running", 1, &store.Job{Kind: "deploy", State: "running"}, "building"},
		{"deploy done", "running", 1, &store.Job{Kind: "deploy", State: "done"}, "running"},
	} {
		got := c.word
		if c.job != nil {
			got = LayerJob(c.word, c.up, false, *c.job)
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRunWord(t *testing.T) {
	runs := func(ss ...string) []store.Run { // newest first
		rs := make([]store.Run, len(ss))
		for i, s := range ss {
			rs[i].Status = s
		}
		return rs
	}
	for _, c := range []struct {
		name string
		rs   []store.Run
		want string
	}{
		{"never run", nil, "none"},
		{"last run ok", runs("ok", "failed"), "done"},
		{"one failure", runs("failed"), "degraded"},
		{"one failure after a success", runs("failed", "ok"), "degraded"},
		{"two failures, fewer than three runs", runs("failed", "failed"), "degraded"},
		{"three failures in a row", runs("failed", "failed", "failed", "ok"), "error"},
		{"two failures then a success", runs("ok", "failed", "failed"), "done"},
		{"success breaks the streak", runs("failed", "failed", "ok", "failed"), "degraded"},
		{"a cancel is not a link", runs("failed", "cancelled", "failed", "failed"), "error"},
		{"only cancelled", runs("cancelled"), "none"},
		{"running after failures", runs("running", "failed", "failed", "failed"), "running"},
	} {
		if got := RunWord(c.rs); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRunKindJob(t *testing.T) {
	for _, c := range []struct {
		name string
		word string
		up   int
		job  store.Job
		want string
	}{
		{"its failed run job defers to the runs", "degraded", 1, store.Job{Kind: "run", State: "failed"}, "degraded"},
		{"its live run job defers to the runs", "running", 1, store.Job{Kind: "run", State: "running"}, "running"},
		{"failed redeploy, an older build fires", "done", 1, store.Job{Kind: "deploy", State: "failed"}, "degraded"},
		{"failed first deploy", "none", 0, store.Job{Kind: "deploy", State: "failed"}, "error"},
	} {
		if got := LayerJob(c.word, c.up, true, c.job); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The env is its worst tile: one failed cron run is amber, not Down.
func TestEnvWorstTile(t *testing.T) {
	fold := func(ws ...string) string {
		w := ""
		for _, x := range ws {
			w = worse(w, x)
		}
		return w
	}
	for _, c := range []struct {
		tiles []string
		want  string
	}{
		{[]string{"running", RunWord([]store.Run{{Status: "failed"}})}, "degraded"},
		{[]string{"running", "degraded", "error"}, "error"},
		{[]string{"done", "running", "unhealthy"}, "unhealthy"},
		{[]string{"running", "done"}, "running"},
		{nil, ""},
	} {
		if got := fold(c.tiles...); got != c.want {
			t.Errorf("%v: %q, want %q", c.tiles, got, c.want)
		}
	}
}

// A promote that is running tags the overlap; the same job still queued does not.
func TestGenerationsJobs(t *testing.T) {
	cs := []docker.Container{{ID: "a", Created: 1}, {ID: "b", Created: 2}}
	for _, c := range []struct {
		kind, state string
		tagged      bool
	}{
		{"deploy", job.Running, true},
		{"promote", job.Running, true},
		{"env-sync", job.Running, true},
		{"pr", job.Running, true},
		{"promote", job.Queued, false},
		{"deploy", job.Queued, false},
		{"backup", job.Running, false},
	} {
		_, tags := Generations(cs, 1, store.Job{Kind: c.kind, State: c.state}, true)
		if (tags != nil) != c.tagged {
			t.Errorf("%s %s: tags %v, want tagged=%v", c.kind, c.state, tags, c.tagged)
		}
	}
}

func TestParkedElsewhere(t *testing.T) {
	param := "park.key"
	parked := store.Job{Kind: "promote", State: "waiting", WaitingParam: &param}
	reader := store.Tile{Slug: "app", EnvJSON: `{"K":"${{ params.park.key }}"}`}
	other := store.Tile{Slug: "web", EnvJSON: `{}`}
	if parkedElsewhere(reader, parked) {
		t.Error("the tile that reads the param waits")
	}
	if !parkedElsewhere(other, parked) {
		t.Error("a tile that does not read the param ignores the parked job")
	}
	if parkedElsewhere(other, store.Job{Kind: "deploy", State: "failed", WaitingParam: &param}) {
		t.Error("only a waiting job is ignored")
	}
}

// A promote that stopped marks the failed tile and the ones never deployed,
// but never hides a container word (unhealthy, offline, degraded) under a
// milder one. The job layer's error and failed are not worse: a failed first
// promote makes every locked tile one of them.
func TestStoppedKeepsWorseWords(t *testing.T) {
	v := &View{Nodes: []Node{
		{Slug: "a", Status: "running"},
		{Slug: "b", Status: "unhealthy"},
		{Slug: "c", Status: "error"},
		{Slug: "d", Status: "running"},
		{Slug: "e", Status: "offline"},
	}}
	(&Flow{}).stopped(v, Stopped{Tile: "d", Pending: []string{"a", "b", "c", "e"}})
	want := map[string]string{"a": "notdeployed", "b": "unhealthy", "c": "notdeployed", "d": "failed", "e": "offline"}
	for _, n := range v.Nodes {
		if n.Status != want[n.Slug] {
			t.Errorf("%s = %q, want %q", n.Slug, n.Status, want[n.Slug])
		}
	}
	// failed first promote: the job layer made every tile error or failed
	v = &View{Nodes: []Node{{Slug: "x", Status: "error"}, {Slug: "y", Status: "failed"}, {Slug: "z", Status: "error"}}}
	(&Flow{}).stopped(v, Stopped{Tile: "x", Error: "boom", JobID: "j", Pending: []string{"y"}})
	if n := v.Nodes[0]; n.Status != "failed" || n.Fail != "boom" {
		t.Errorf("failed tile = %q %q", n.Status, n.Fail)
	}
	if n := v.Nodes[1]; n.Status != "notdeployed" || n.Stop != "x" || n.StopJob != "j" {
		t.Errorf("pending tile = %q %q %q", n.Status, n.Stop, n.StopJob)
	}
	if v.Nodes[2].Status != "error" {
		t.Errorf("tile outside the stop = %q", v.Nodes[2].Status)
	}
	// a tile that crashed (container word) keeps it
	v = &View{Nodes: []Node{{Slug: "x", Status: "unhealthy"}}}
	(&Flow{}).stopped(v, Stopped{Tile: "x"})
	if v.Nodes[0].Status != "unhealthy" {
		t.Errorf("failed tile hid unhealthy: %q", v.Nodes[0].Status)
	}
}

// Dropping a slice locks its instance too; the instance must not read removing.
func TestDeleteJobOfAnotherTile(t *testing.T) {
	j := store.Job{Kind: "delete", State: "running", LockSet: store.StringList{"slice", "instance"}, Payload: `{"tile_id":"slice"}`}
	if onlyLocks(j, "slice") || !onlyLocks(j, "instance") {
		t.Error("the delete job is not read as the slice's alone")
	}
	j.Kind = "restore"
	if onlyLocks(j, "instance") {
		t.Error("a restore is the instance's too")
	}
}
