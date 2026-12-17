package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// switchTS is Tailscale's API for several clients: each client belongs to a
// tailnet, each tailnet has its own split DNS.
type switchTS struct {
	mu      sync.Mutex
	url     string
	nets    map[string]map[string][]string // tailnet -> split DNS
	client  map[string]string              // client id -> tailnet
	tokNet  map[string]string              // token -> tailnet
	failNet map[string]bool                // tailnet whose reads and writes fail
	patches []string
}

func newSwitchTS(t *testing.T, clients map[string]string, nets map[string]map[string][]string) *switchTS {
	f := &switchTS{nets: nets, client: clients, tokNet: map[string]string{}, failNet: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		net, ok := f.client[r.Form.Get("client_id")]
		if !ok {
			w.WriteHeader(401)
			return
		}
		f.tokNet["tok-"+net] = net
		_, _ = w.Write([]byte(`{"access_token":"tok-` + net + `","expires_in":3600}`))
	})
	mux.HandleFunc("/api/v2/tailnet/-/dns/split-dns", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		net := f.tokNet[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if net == "" || f.failNet[net] {
			w.WriteHeader(500)
			return
		}
		if r.Method == "PATCH" {
			b, _ := io.ReadAll(r.Body)
			f.patches = append(f.patches, net+" "+string(b))
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			for k := range m {
				delete(f.nets[net], k)
			}
		}
		_ = json.NewEncoder(w).Encode(f.nets[net])
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *switchTS) has(net, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.nets[net][name]
	return ok
}

const (
	swPanel = "panel.example.com"
	swSite  = "a1.example.com"
	swIP    = "100.64.0.5"
)

func swSettings(mode, client string) Settings {
	s := Settings{Mode: mode, Tag: "tag:stackr", DeviceName: "d"}
	if mode == modeTailscale {
		s.OAuthClientID, s.OAuthSecret = client, "s3cret-"+client
	} else {
		s.ControlURL = "https://hs.example.com"
	}
	return s
}

// switchRT is a runtime whose old node (old) was replaced by a new one (cur) and waits in retire.
func switchRT(t *testing.T, f *switchTS, old, cur Settings, written map[string][]string) (*Runtime, *delStack) {
	t.Helper()
	box := &delStack{memBox: newMemBox()}
	if written != nil {
		must(t, saveJSON(context.Background(), ledger(box, old.OAuthClientID), keyWritten, written))
	}
	r := &Runtime{St: box, Log: quietLog, API: NewTSAPI()}
	r.API.Base = f.url
	logouts := 0
	r.node, r.pending = stubNode(t, old, "nOLD", &logouts), stubNode(t, cur, "nNEW", new(int))
	must(t, r.adopt(context.Background(), testKey, cur))
	return r, box
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ours() map[string][]string {
	return map[string][]string{swPanel: {swIP}, swSite: {swIP}}
}

func (r *Runtime) retireAndPost(t *testing.T) Status {
	t.Helper()
	r.retire(context.Background())
	r.post(context.Background(), Status{Phase: "joined"})
	return r.St.(*delStack).last
}

// Tailscale to Headscale: our entries go from the old tailnet, an entry someone changed stays, the written list goes with it.
func TestSwitchToHeadscaleCleansOldTailnet(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA"}, map[string]map[string][]string{"netA": {swPanel: {swIP}, swSite: {"9.9.9.9"}, "other.example.com": {"1.1.1.1"}}})
	r, box := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeHeadscale, ""), ours())
	st := r.retireAndPost(t)
	if f.has("netA", swPanel) || !f.has("netA", swSite) || !f.has("netA", "other.example.com") {
		t.Fatalf("old tailnet = %v", f.nets["netA"])
	}
	if st.RetiredNote != "" {
		t.Fatalf("note = %q", st.RetiredNote)
	}
	if b, _ := ledger(box, "A").Get(context.Background(), keyWritten); b != nil {
		t.Fatalf("written list kept: %s", b)
	}
}

// A failed cleanup ends in a note that names the entries and where to delete them; no secret in it.
func TestSwitchCleanupFailureIsANote(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA"}, map[string]map[string][]string{"netA": {swPanel: {swIP}, swSite: {swIP}}})
	f.failNet["netA"] = true
	r, box := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeHeadscale, ""), ours())
	st := r.retireAndPost(t)
	for _, want := range []string{swPanel, swSite, "could not be removed", "Tailscale admin console", "DNS"} {
		if !strings.Contains(st.RetiredNote, want) {
			t.Fatalf("note %q lacks %q", st.RetiredNote, want)
		}
	}
	if strings.Contains(st.RetiredNote, "s3cret") || strings.Contains(st.RetiredNote, "—") {
		t.Fatalf("note = %q", st.RetiredNote)
	}
	if r.retired.note != "" {
		t.Fatal("note kept after it landed")
	}
	if b, _ := ledger(box, "A").Get(context.Background(), keyWritten); b != nil {
		t.Fatal("written list kept after the note landed")
	}
}

// The connector restarts between adopt and cleanup: the old credentials are gone, so the next pass in Headscale mode tells.
func TestSwitchRestartBeforeCleanupIsTold(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA"}, map[string]map[string][]string{"netA": {swPanel: {swIP}}})
	box := &delStack{memBox: newMemBox()}
	must(t, saveJSON(context.Background(), ledger(box, "A"), keyWritten, ours()))
	r := &Runtime{St: box, Log: quietLog, API: NewTSAPI()} // a fresh process: no retiring node
	r.API.Base = f.url
	r.orphanSplit(context.Background(), swSettings(modeHeadscale, ""))
	r.post(context.Background(), Status{Phase: "joined"})
	n := box.last.RetiredNote
	if !strings.Contains(n, swPanel) || !strings.Contains(n, swSite) || !strings.Contains(n, "may be left") || !strings.Contains(n, "Tailscale admin console") {
		t.Fatalf("note = %q", n)
	}
	if len(f.patches) != 0 {
		t.Fatal("deleted without credentials")
	}
	r.orphanSplit(context.Background(), swSettings(modeHeadscale, ""))
	if r.retired.note != "" {
		t.Fatal("told twice")
	}
}

// Tailscale to another tailnet: the old one is cleaned, the new one is not touched.
func TestSwitchToOtherTailnetCleansOldOnly(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA", "B": "netB"}, map[string]map[string][]string{"netA": ours(), "netB": {"x.example.com": {"2.2.2.2"}}})
	r, _ := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeTailscale, "B"), ours())
	st := r.retireAndPost(t)
	if f.has("netA", swPanel) || f.has("netA", swSite) || !f.has("netB", "x.example.com") || st.RetiredNote != "" {
		t.Fatalf("A=%v B=%v note=%q", f.nets["netA"], f.nets["netB"], st.RetiredNote)
	}
	for _, p := range f.patches {
		if strings.HasPrefix(p, "netB") {
			t.Fatalf("new tailnet written: %s", p)
		}
	}
}

// The same client again keeps its entries for the sync to move. Another client, even of the same tailnet, is a
// replaced connection: its entries are taken out with its own credentials and the new client's sync writes its own.
func TestSwitchSameClientKeepsAnotherClientIsCleaned(t *testing.T) {
	for name, c := range map[string]struct {
		client string
		kept   bool
	}{"new client": {"B", false}, "same client": {"A", true}} {
		t.Run(name, func(t *testing.T) {
			f := newSwitchTS(t, map[string]string{"A": "net1", "B": "net1"}, map[string]map[string][]string{"net1": ours()})
			r, box := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeTailscale, c.client), ours())
			st := r.retireAndPost(t)
			if f.has("net1", swPanel) != c.kept || f.has("net1", swSite) != c.kept || st.RetiredNote != "" {
				t.Fatalf("entries: %v %v note=%q", f.nets, f.patches, st.RetiredNote)
			}
			if b, _ := ledger(box, "A").Get(context.Background(), keyWritten); (b != nil) != c.kept {
				t.Fatalf("written list kept=%v want %v", b != nil, c.kept)
			}
		})
	}
}

// The new tailnet being unreadable no longer matters: the old client's entries are its own ledger's, and are removed.
func TestSwitchNewTailnetUnreadableStillCleansOld(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA", "B": "netB"}, map[string]map[string][]string{"netA": ours(), "netB": {}})
	f.failNet["netB"] = true
	r, _ := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeTailscale, "B"), ours())
	st := r.retireAndPost(t)
	if f.has("netA", swPanel) || st.RetiredNote != "" {
		t.Fatalf("A=%v note=%q", f.nets["netA"], st.RetiredNote)
	}
}

// Two tailnets that both hold the same name with the same value: the entry in the new one is the administrator's,
// the sync of the new client never takes it over, and it is never overwritten or deleted.
func TestSwitchNeverTouchesTheNewTailnetsOwnEntry(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA", "B": "netB"}, map[string]map[string][]string{"netA": ours(), "netB": {swPanel: {swIP}}})
	r, _ := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeTailscale, "B"), ours())
	ctx := context.Background()
	r.retire(ctx)
	tok, err := r.API.Token(ctx, "B", "s3cret-B")
	must(t, err)
	res, err := SyncSplit(ctx, r.API, tok, ledger(r.St, "B"), map[string][]string{swPanel: {"100.64.0.9"}, swSite: {"100.64.0.9"}}, true)
	must(t, err)
	if len(res.Foreign) != 1 || res.Foreign[0] != swPanel || !f.has("netB", swPanel) {
		t.Fatalf("foreign=%v netB=%v", res.Foreign, f.nets["netB"])
	}
	if got := f.nets["netB"][swPanel]; len(got) != 1 || got[0] != swIP {
		t.Fatalf("the administrator's entry changed: %v", got)
	}
	// and removing the new connection later leaves it
	must(t, CleanupSplit(ctx, r.API, tok, ledger(r.St, "B")))
	if !f.has("netB", swPanel) {
		t.Fatal("the administrator's entry was deleted")
	}
}

// Headscale to Tailscale: the records file lines are named, when there were any.
func TestSwitchFromHeadscaleNamesRecordLines(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA"}, map[string]map[string][]string{"netA": {}})
	r, _ := switchRT(t, f, swSettings(modeHeadscale, ""), swSettings(modeTailscale, "A"), nil)
	r.hsHosts = []string{swPanel, swSite}
	st := r.retireAndPost(t)
	if !strings.Contains(st.RetiredNote, swPanel) || !strings.Contains(st.RetiredNote, "records file") {
		t.Fatalf("note = %q", st.RetiredNote)
	}
	r2, _ := switchRT(t, f, swSettings(modeHeadscale, ""), swSettings(modeTailscale, "A"), nil)
	if st := r2.retireAndPost(t); st.RetiredNote != "" {
		t.Fatalf("note without records: %q", st.RetiredNote)
	}
}

// A private listener that fails once is no verdict: no warning, the last good answer stands; the second failure warns in plain words and the raw error stays in the log.
func TestListenerProbeWarnsOnSecondFailure(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, _, raw := headscaleTagRuntime(t, "Running", []string{"tag:stackr"})
	rec := &addrRec{}
	r.St, r.Warn = rec, newWarner(rec)
	r.started = time.Now().Add(-time.Hour)
	r.node.served = true
	r.node.probeFn = func(context.Context, string) error { return nil }
	h := &Handoff{State: "run", Settings: raw, StateKey: key}
	r.run(context.Background(), h)
	if !rec.last.ListenerOK {
		t.Fatalf("not ok to begin with: %+v", rec.last)
	}
	r.node.probeFn = func(context.Context, string) error {
		return errors.New("dial tcp 10.208.4.254:8443: i/o timeout")
	}
	r.run(context.Background(), h)
	if _, has := rec.set[wListener]; has || !rec.last.ListenerOK {
		t.Fatalf("one failed pass: warn=%v status=%+v", rec.set, rec.last)
	}
	r.run(context.Background(), h)
	if m := rec.set[wListener]; m != "the private listener is not answering." || rec.last.ListenerOK {
		t.Fatalf("second failed pass: warn=%q status=%+v", m, rec.last)
	}
	r.node.probeFn = func(context.Context, string) error { return nil }
	r.run(context.Background(), h)
	if _, has := rec.set[wListener]; has || !rec.last.ListenerOK || r.probeFails != 0 {
		t.Fatalf("not cleared: %v", rec.set)
	}
}

// A network error never reaches the screen as it is.
func TestPlainErrHidesNetworkErrors(t *testing.T) {
	if g := plainErr(errors.New("Get x: dial tcp 10.0.0.1:443: i/o timeout")); strings.Contains(g, "dial") || strings.Contains(g, "10.0.0.1") {
		t.Fatalf("plainErr = %q", g)
	}
	if g := plainErr(errors.New("tailscale answered 403: no scope")); g != "tailscale answered 403: no scope" {
		t.Fatalf("plainErr = %q", g)
	}
}

// Another tailnet with a failing cleanup: the new tailnet's entries (written by the sync before the note lands) stay ours.
func TestSwitchFailedCleanupKeepsTheNewListWhenThePostLandsLate(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA", "B": "netB"}, map[string]map[string][]string{"netA": ours(), "netB": {}})
	f.failNet["netA"] = true
	r, box := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeTailscale, "B"), ours())
	ctx := context.Background()
	r.retire(ctx)
	if r.retired.note == "" || len(r.retired.dropLedgers) != 1 {
		t.Fatalf("retired = %+v", r.retired)
	}
	tok, err := r.API.Token(ctx, "B", "s3cret-B")
	must(t, err)
	want := map[string][]string{swPanel: {"100.64.0.9"}, swSite: {"100.64.0.9"}}
	_, err = SyncSplit(ctx, r.API, tok, ledger(r.St, "B"), want, true) // the same tick, before the post
	must(t, err)
	notes := 0
	for range 3 { // the post lands late, syncs go on
		r.post(ctx, Status{Phase: "joined"})
		if box.last.RetiredNote != "" {
			notes++
		}
		res, err := SyncSplit(ctx, r.API, tok, ledger(r.St, "B"), want, true)
		must(t, err)
		if len(res.Foreign) != 0 {
			t.Fatalf("own entries read as foreign: %v", res.Foreign)
		}
	}
	if notes != 1 {
		t.Fatalf("note posted %d times", notes)
	}
	if b, _ := ledger(box, "B").Get(ctx, keyWritten); !strings.Contains(string(b), "100.64.0.9") {
		t.Fatalf("written list = %s", b)
	}
}

// The tailnet was cleaned but the box refused to forget our lists: no note (nothing is left), the lists go on a later pass, and no orphan note comes from them.
func TestSwitchRefusedBookkeepingIsNoLeftover(t *testing.T) {
	f := newSwitchTS(t, map[string]string{"A": "netA"}, map[string]map[string][]string{"netA": ours()})
	r, box := switchRT(t, f, swSettings(modeTailscale, "A"), swSettings(modeHeadscale, ""), ours())
	box.failDel = true
	ctx := context.Background()
	st := r.retireAndPost(t)
	if f.has("netA", swPanel) || f.has("netA", swSite) {
		t.Fatalf("old tailnet = %v", f.nets["netA"])
	}
	hs := swSettings(modeHeadscale, "")
	if st.RetiredNote != "" || r.staleLedger == "" {
		t.Fatalf("note %q stale=%v", st.RetiredNote, r.staleLedger)
	}
	r.orphanSplit(ctx, hs) // still refused: no note from the old list
	r.post(ctx, Status{Phase: "joined"})
	if box.last.RetiredNote != "" || r.staleLedger == "" {
		t.Fatalf("false note %q", box.last.RetiredNote)
	}
	box.failDel = false
	r.orphanSplit(ctx, hs)
	if r.staleLedger != "" || r.retired.note != "" {
		t.Fatalf("stale=%v note=%q", r.staleLedger, r.retired.note)
	}
	if b, _ := ledger(box, "A").Get(ctx, keyWritten); b != nil {
		t.Fatal("written list kept")
	}
}

// stackr's rate limit (429) is waited out inside the client, with Retry-After, and gives up with the 429 after the cap.
func TestStackrClientRetriesRateLimit(t *testing.T) {
	calls, refuse := 0, 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls <= refuse {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := newStackr(srv.URL, "tok")
	if err := c.Put(context.Background(), "k", []byte("v")); err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	calls, refuse = 0, 1000
	if err := c.Delete(context.Background(), "k"); err == nil || !strings.Contains(err.Error(), "429") || calls != retries429+1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	if err := c.Delete(ctx, "k"); err == nil || calls > 1 {
		t.Fatalf("a cancelled call went on: calls=%d", calls)
	}
}
