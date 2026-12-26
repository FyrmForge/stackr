package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/handler/tile"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// lsFrame is the part of a socket frame these tests read.
type lsFrame struct {
	Op     string `json:"op"`
	ID     uint64 `json:"id"`
	Event  string `json:"event"`
	Data   string `json:"data"`
	Status int    `json:"status"`
}

func lsFrames(t *testing.T, frames []string) []lsFrame {
	t.Helper()
	out := make([]lsFrame, 0, len(frames))
	for _, f := range frames {
		var o lsFrame
		if err := json.Unmarshal([]byte(f), &o); err != nil {
			t.Fatalf("frame %s: %v", f, err)
		}
		out = append(out, o)
	}
	return out
}

// lsEvents is the names of sub id's event frames, in order.
func lsEvents(t *testing.T, frames []string, id uint64) []string {
	t.Helper()
	var names []string
	for _, f := range lsFrames(t, frames) {
		if f.Op == "event" && f.ID == id {
			names = append(names, f.Event)
		}
	}
	return names
}

// lsOpened says sub id got its open frame.
func lsOpened(t *testing.T, frames []string, id uint64) bool {
	t.Helper()
	for _, f := range lsFrames(t, frames) {
		if f.Op == "open" && f.ID == id {
			return true
		}
	}
	return false
}

// lsWaitClosed polls until sub id is closed and returns its status, within
// the fake time given.
func lsWaitClosed(t *testing.T, k *webtest.Socket, id uint64, within time.Duration) int {
	t.Helper()
	start := time.Now()
	for time.Since(start) <= within {
		if st := closedStatus(t, k.Frames(), id); st != -1 {
			return st
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("sub %d not closed within %s: %q", id, within, k.Frames())
	return 0
}

// The tile drawer's regions come on connect: the header's and, with tab=status,
// the Status tab's. word goes out only once the status word moves, so it is
// not in the connect burst.
func TestLiveStreamTileDrawerRegions(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	lsFastDrawers(t)
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(sub(1, "/acme/shop/dev/-/tiles/api/live?tab=status"))
		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		got := lsEvents(t, k.Frames(), 1)
		for _, want := range []string{"actions", "held", "status", "lastjob", "urls", "access"} {
			if !slices.Contains(got, want) {
				t.Errorf("connect sent %v, want %q among them", got, want)
			}
		}
		if slices.Contains(got, "word") {
			t.Errorf("connect sent word: %v", got)
		}
	})
}

// A job's stream sends update while it runs, then end, then closes 0 once the
// job has finished.
func TestLiveStreamJobEndsWithStatusZero(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		id := s.QueuedJob(t, s.Org, s.Tile.ID)
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(sub(1, "/acme/-/jobs/"+id+"/events"))
		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		if got := lsEvents(t, k.Frames(), 1); !slices.Contains(got, "update") {
			t.Fatalf("before the end: events %v, want update", got)
		}
		s.EndJob(t, id, "done", "", "")
		synctest.Wait()
		if st := lsWaitClosed(t, k, 1, 5*time.Second); st != 0 {
			t.Fatalf("closed %d, want 0", st)
		}
		got := lsFrames(t, k.Frames())
		var names []string
		for _, f := range got {
			if f.Op == "event" && f.ID == 1 {
				names = append(names, f.Event)
			}
		}
		if n := len(names); n < 2 || names[n-1] != "end" || !slices.Contains(names, "update") {
			t.Errorf("events %v, want update ... end", names)
		}
	})
}

// An outside connector's drawer whose viewer loses the connector right gets
// gone, then end, then closes 0.
func TestLiveStreamConnectorDrawerLosingAccess(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	lsFastDrawers(t)
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		inst := s.Install(t, servicetest.InstallSpec{Org: &s.Org})
		victim := s.User(t, "victim@acme.test", false)
		s.Member(t, s.Org, victim, "owner")
		k := s.SocketAs(t, s.Session(t, victim))
		defer endSocket(k)
		k.Send(sub(1, "/acme/-/xconnectors/"+inst+"/live?tab=status"))
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		if !lsOpened(t, k.Frames(), 1) {
			t.Fatalf("drawer not open: %q", k.Frames())
		}
		must(t, s.Orch.RemoveMember(context.Background(), s.Org, victim))
		if st := lsWaitClosed(t, k, 1, 5*time.Second); st != 0 {
			t.Fatalf("closed %d, want 0", st)
		}
		got := lsEvents(t, k.Frames(), 1)
		if !slices.Contains(got, "gone") || got[len(got)-1] != "end" {
			t.Errorf("events %v, want gone then end", got)
		}
	})
}

// A move stream ends with its session: the session is deleted, the stream
// closes 0, and a new subscription with the same cookie gets 401.
func TestLiveStreamMoveEndsWithSession(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		victim := s.User(t, "victim@acme.test", false)
		s.Member(t, s.Org, victim, "owner")
		sess := s.Session(t, victim)
		k := s.SocketAs(t, sess)
		defer endSocket(k)
		// view=placement opens with no move running; the bare move stream ends
		// at once with no move (see the report: it answers 500).
		k.Send(sub(1, "/acme/shop/dev/-/placement/move/events?view=placement"))
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		if !lsOpened(t, k.Frames(), 1) {
			t.Fatalf("move stream not open: %q", k.Frames())
		}
		must(t, s.Orch.Logout(context.Background(), sess))
		if st := lsWaitClosed(t, k, 1, 5*time.Second); st != 0 {
			t.Fatalf("closed %d, want 0", st)
		}
		k.Send(sub(2, "/acme/shop/dev/-/placement/move/events?view=placement"))
		synctest.Wait()
		if got := closedStatus(t, k.Frames(), 2); got != http.StatusUnauthorized {
			t.Errorf("resub closed %d, want 401", got)
		}
	})
}

// A metrics stream opens on the socket and any points it sends pass the wire's
// shape (checkKind). No sampler round is driven here: the round is the
// orchestrator's 30 s scheduler tick, and its points reach a tile's scope only
// with a worker's samples, which the web package cannot feed.
func TestLiveStreamMetricsOpens(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(sub(1, "/acme/shop/dev/-/tiles/api/metrics/events?after=0"))
		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		if !lsOpened(t, k.Frames(), 1) {
			t.Fatalf("metrics stream not open: %q", k.Frames())
		}
		checkKind(t, wire.Metrics, k.Frames())
	})
}

// A flip stream sends one event when its mark moves, and none while it does
// not. The first read with no was is the base.
func TestLiveStreamFlipOnMarkMove(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		admin := s.User(t, "admin@acme.test", true)
		k := s.SocketAs(t, s.Session(t, admin))
		defer endSocket(k)
		k.Send(sub(1, "/-/admin/connectors/live"))
		synctest.Wait()
		time.Sleep(5 * time.Second)
		if got := lsEvents(t, k.Frames(), 1); len(got) != 0 {
			t.Fatalf("events %v before the mark moved", got)
		}
		s.ServerConnector(t, "flip-probe", "secret")
		time.Sleep(5 * time.Second)
		if got := lsEvents(t, k.Frames(), 1); len(got) != 1 || got[0] != "connectors" {
			t.Fatalf("events %v after the mark moved, want one connectors", got)
		}
		time.Sleep(10 * time.Second)
		if got := lsEvents(t, k.Frames(), 1); len(got) != 1 {
			t.Errorf("events %v with no further change, want still one", got)
		}
	})
}

// Each kind with an id in its path, as a user of org A: org B's own path is
// open for B's owner (the proof the refusal means something), and A's owner
// is refused on both the B id under A's path and B's own path, with no open
// and no event.
func TestLiveStreamCrossOrgRefused(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	lsFastDrawers(t)
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		globex := s.Env.Org(t, "globex")
		gOwner := s.User(t, "owner@globex.test", false)
		s.Member(t, globex, gOwner, "owner")
		gt := s.Env.Tile(t, globex)
		gJob := s.QueuedJob(t, globex, gt.ID)
		gInst := s.Install(t, servicetest.InstallSpec{Org: &globex})
		gPG, err := s.Orch.CreateOperatedTile(context.Background(), service.Tile{EnvironmentID: gt.Env, Name: "pg"}, "postgres", 0)
		must(t, err)

		rows := []struct {
			name         string
			own, foreign string
		}{
			{"job", "/globex/-/jobs/" + gJob + "/events", "/acme/-/jobs/" + gJob + "/events"},
			{"tile drawer", "/globex/shop/dev/-/tiles/api/live", "/acme/shop/dev/-/tiles/" + gt.ID + "/live"},
			{"instance", "/globex/shop/dev/-/instances/pg/live", "/acme/shop/dev/-/instances/" + gPG.ID + "/live"},
			{"slice", "/globex/shop/dev/-/slices/api/live", "/acme/shop/dev/-/slices/" + gt.ID + "/live"},
			{"metrics", "/globex/shop/dev/-/tiles/api/metrics/events", "/acme/shop/dev/-/tiles/" + gt.ID + "/metrics/events"},
			{"connector install", "/globex/-/xconnectors/" + gInst + "/live", "/acme/-/xconnectors/" + gInst + "/live"},
		}
		gk := s.SocketAs(t, s.Session(t, gOwner))
		defer endSocket(gk)
		ak := s.Socket(t)
		defer endSocket(ak)
		for i, r := range rows {
			gk.Send(sub(i+1, r.own))
		}
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		for i, r := range rows {
			if !lsOpened(t, gk.Frames(), uint64(i+1)) {
				t.Errorf("%s: owner of globex not open on %s: %q", r.name, r.own, gk.Frames())
			}
		}
		for i, r := range rows {
			ak.Send(sub(2*i+1, r.foreign))
			ak.Send(sub(2*i+2, r.own))
		}
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		frames := ak.Frames()
		for i, r := range rows {
			for j, u := range []string{r.foreign, r.own} {
				id := uint64(2*i + j + 1)
				if st := closedStatus(t, frames, id); st != http.StatusForbidden && st != http.StatusNotFound {
					t.Errorf("%s: acme on %s closed %d, want 403 or 404", r.name, u, st)
				}
				if lsOpened(t, frames, id) {
					t.Errorf("%s: acme on %s opened", r.name, u)
				}
			}
		}
		for _, f := range lsFrames(t, frames) {
			if f.Op == "event" {
				t.Errorf("acme got event %q on sub %d", f.Event, f.ID)
			}
		}
	})
}

// Two subs of two orgs on one socket: each event belongs to its own sub's org
// and carries nothing of the other's.
func TestLiveStreamTwoOrgsOneSocket(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	lsFastDrawers(t)
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		globex := s.Env.Org(t, "globex")
		both := s.User(t, "both@x.test", false)
		s.Member(t, s.Org, both, "owner")
		s.Member(t, globex, both, "owner")
		gt := s.Env.Tile(t, globex)
		aJob := s.QueuedJob(t, s.Org, s.Tile.ID)
		gJob := s.QueuedJob(t, globex, gt.ID)
		k := s.SocketAs(t, s.Session(t, both))
		defer endSocket(k)
		k.Send(sub(1, "/acme/-/jobs/"+aJob+"/events"))
		k.Send(sub(2, "/globex/-/jobs/"+gJob+"/events"))
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		frames := k.Frames()
		for _, f := range lsFrames(t, frames) {
			if f.Op != "event" {
				continue
			}
			mine, other := aJob, gJob
			org, foreign := "acme", "globex"
			if f.ID == 2 {
				mine, other = gJob, aJob
				org, foreign = "globex", "acme"
			}
			if !strings.Contains(f.Data, mine) || strings.Contains(f.Data, other) || strings.Contains(f.Data, "/"+foreign+"/") {
				t.Errorf("sub %d (%s) event %q carries the wrong org or job: %.160s", f.ID, org, f.Event, f.Data)
			}
		}
		if !lsOpened(t, frames, 1) || !lsOpened(t, frames, 2) {
			t.Errorf("subs not both open: %q", frames)
		}
		if len(lsEvents(t, frames, 1)) == 0 || len(lsEvents(t, frames, 2)) == 0 {
			t.Errorf("a sub sent no event: %q", frames)
		}
	})
}

// A session swapped under an open socket: the cookie's session is deleted and
// a new one made for the same user. The open sub ends with 0, and a new sub
// with the old cookie is refused.
func TestLiveStreamSessionSwapped(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery)
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		victim := s.User(t, "victim@acme.test", false)
		s.Member(t, s.Org, victim, "member")
		old := s.Session(t, victim)
		k := s.SocketAs(t, old)
		defer endSocket(k)
		k.Send(sub(1, "/acme/-/events"))
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		if !lsOpened(t, k.Frames(), 1) {
			t.Fatalf("sub not open: %q", k.Frames())
		}
		must(t, s.Orch.Logout(context.Background(), old))
		_ = s.Session(t, victim)
		if st := lsWaitClosed(t, k, 1, 5*time.Second); st != 0 {
			t.Fatalf("closed %d, want 0", st)
		}
		k.Send(sub(2, "/acme/-/events"))
		synctest.Wait()
		if got := closedStatus(t, k.Frames(), 2); got != http.StatusUnauthorized {
			t.Errorf("resub with the old cookie closed %d, want 401", got)
		}
	})
}

// lsFastDrawers makes an open drawer read on every poll, as the tests' fake
// time needs, and puts the pace back when the test ends.
func lsFastDrawers(t *testing.T) {
	prev := tile.LiveEvery
	tile.LiveEvery = 0
	t.Cleanup(func() { tile.LiveEvery = prev })
}

// A stream with nothing to follow answers 204, not a server error: a native
// EventSource stops asking, and the socket's page counts as out of date.
func TestLiveStreamNothingToFollow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		const path = "/acme/shop/dev/-/placement/move/events"
		if w := s.Do(t, "GET", path, nil); w.Code != http.StatusNoContent {
			t.Errorf("GET = %d, want 204", w.Code)
		}
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(sub(1, path))
		if st := lsWaitClosed(t, k, 1, time.Second); st != http.StatusNoContent {
			t.Errorf("closed %d, want 204", st)
		}
	})
}

// An owner made member on an open socket: the views drawn with owner rights
// are cut and open again with member rights, the others never notice.
func TestLiveStreamOwnerMadeMember(t *testing.T) {
	lsFastDrawers(t)
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		pg, err := s.Orch.CreateOperatedTile(t.Context(), service.Tile{EnvironmentID: s.Tile.Env, Name: "pg"}, "postgres", 0)
		if err != nil {
			t.Fatal(err)
		}
		user := s.User(t, "boss@x", false)
		s.Member(t, s.Org, user, "owner")
		k := s.SocketAs(t, s.Session(t, user))
		defer endSocket(k)
		dev := "/acme/shop/dev/-/"
		cut := map[int]string{1: "/acme/-/events", 2: dev + "instances/" + pg.Slug + "/live", 3: dev + "events"}
		stay := map[int]string{4: dev + "tiles/api/live?tab=status", 5: dev + "tiles/api/metrics/events"}
		for id := 1; id <= 5; id++ {
			k.Send(sub(id, cut[id]+stay[id]))
			time.Sleep(time.Second)
			if !lsOpened(t, k.Frames(), uint64(id)) {
				t.Fatalf("%s did not open for the owner", cut[id]+stay[id])
			}
		}
		if err := s.Orch.SetRole(t.Context(), s.Org, user, "member"); err != nil {
			t.Fatal(err)
		}
		for id := 1; id <= 3; id++ { // in order: a sub id lower than the last ends the socket
			url := cut[id]
			if st := lsWaitClosed(t, k, uint64(id), 6*time.Second); st != 0 {
				t.Errorf("%s closed %d, want 0 so that the browser asks again", url, st)
			}
			k.Send(sub(id+10, url))
			time.Sleep(time.Second)
			if !lsOpened(t, k.Frames(), uint64(id+10)) {
				t.Errorf("%s does not open again for the member", url)
			}
		}
		time.Sleep(30 * time.Second)
		for _, id := range []int{4, 5, 11, 12, 13} {
			for _, f := range k.Frames() {
				if strings.Contains(f, `"op":"closed","id":`+strconv.Itoa(id)+`,`) {
					t.Errorf("sub %d was closed: %s", id, f)
				}
			}
		}
	})
}
