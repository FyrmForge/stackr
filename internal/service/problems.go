package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Problems: every check reconciles an open-problem row, problem.<key> (the
// alert row's key less "alert."), on each conclusive observation: failing
// keeps it, healthy deletes it. The alert row only debounces the webhook.
// The admin banner reads them, so a failing backup shows with no webhook
// set. An offline worker is read off its node row, never stored.

const problemPrefix = "problem."

// ProblemsHref is where the banner's "and N more" goes.
const ProblemsHref = "/-/admin/overview"

// Problem is one open problem. Link and LinkText are where it is fixed.
type Problem struct {
	Key      string
	Severity string // SevCritical, SevWarning or SevInfo
	Message  string // one line
	Since    time.Time
	Link     string
	LinkText string
	// Do is what the admin can do about it in place: "dismiss" (a change's
	// notice, On is the change id) or "keep" (a typed address, On is the
	// node id); "" = nothing.
	Do, On string

	Name       string    // member label inside a group; "" for a plain problem
	Members    []Problem // a group's problems, sorted by Name
	NextTry    time.Time // next automatic retry; zero when none is armed
	Trying     bool      // a backup job of this problem is queued or running (from the jobs table)
	Waiting    bool      // a retry is due now but not started: another job holds the volume, or the pass has not reached it
	CanRetry   bool      // Retry does something for this problem
	CanDismiss bool      // false for computed problems
}

// problemRow is a problem.<key> row's value. The link is built on read
// (problemLink), so a moved page never leaves a stale one in a row.
type problemRow struct {
	Severity string    `json:"severity"`
	Message  string    `json:"message"`
	Since    time.Time `json:"since"` // RFC3339

	// Cause groups rows that fail for one reason ("backup|<dest id>|unreachable");
	// "" is never grouped. CauseText is its words ("cannot reach s3.example.com").
	Cause     string `json:"cause,omitempty"`
	CauseText string `json:"cause_text,omitempty"`
	// NextAt is the next automatic try (Due) or, when not Due, only the
	// schedule's own next firing, for display. Tries counts attempts made.
	NextAt    time.Time `json:"next_at,omitzero"`
	Due       bool      `json:"due,omitempty"`
	Tries     int       `json:"tries,omitempty"`
	Dismissed bool      `json:"dismissed,omitempty"`
	// DismissedAt is when it was dismissed; a stale row is hidden for one
	// schedule interval from then.
	DismissedAt time.Time `json:"dismissed_at,omitzero"`
}

func problemKey(alertKey string) string {
	return problemPrefix + strings.TrimPrefix(alertKey, "alert.")
}

// openProblem opens (or rewords) the problem behind alertKey. An open one
// keeps its since and every field it does not set (cause, next try,
// dismissal); an unchanged one is not written again.
func (o *Orchestrator) openProblem(ctx context.Context, alertKey, sev, msg string) {
	o.updateProblem(ctx, alertKey, sev, msg, nil)
}

// updateProblem is openProblem that lets set edit the carried row first. A
// dismissed problem stays dismissed unless its severity rises.
func (o *Orchestrator) updateProblem(ctx context.Context, alertKey, sev, msg string, set func(*problemRow)) {
	o.problemMu.Lock()
	defer o.problemMu.Unlock()
	old, had, _ := o.store.Settings.Get(ctx, problemKey(alertKey))
	var r problemRow
	if had {
		_ = json.Unmarshal([]byte(old), &r)
	}
	if r.Since.IsZero() {
		r.Since = time.Now().UTC()
	}
	if sevRank(sev) > sevRank(r.Severity) {
		r.Dismissed, r.DismissedAt = false, time.Time{}
	}
	r.Severity, r.Message = sev, oneLine(msg)
	if set != nil {
		set(&r)
	}
	b, _ := json.Marshal(r)
	if string(b) == old {
		return
	}
	if err := o.store.Settings.Set(ctx, problemKey(alertKey), string(b)); err != nil {
		slog.Warn("problems: not kept", "key", alertKey, "err", err)
	}
}

func (o *Orchestrator) hasProblem(ctx context.Context, alertKey string) bool {
	_, ok, err := o.store.Settings.Get(ctx, problemKey(alertKey))
	return err == nil && ok
}

// clearProblem deletes the problem behind alertKey; a healthy check runs
// it every time, so it only writes when there is one.
func (o *Orchestrator) clearProblem(ctx context.Context, alertKey string) {
	o.problemMu.Lock()
	defer o.problemMu.Unlock()
	if o.hasProblem(ctx, alertKey) {
		_ = o.store.Settings.Delete(ctx, problemKey(alertKey))
	}
}

// sweep deletes the alert and problem rows under alert.<kind> whose rest
// keep says no to; only after a read that saw every subject.
func (o *Orchestrator) sweep(ctx context.Context, kind string, keep func(rest string) bool) {
	for _, prefix := range []string{"alert." + kind, problemPrefix + kind} {
		rows, err := o.store.Settings.ListPrefix(ctx, prefix)
		if err != nil {
			continue
		}
		for k := range rows {
			if rest := strings.TrimPrefix(k, prefix); !keep(rest) {
				_ = o.store.Settings.Delete(ctx, "alert."+kind+rest)
				o.clearProblem(ctx, "alert."+kind+rest)
			}
		}
	}
}

// Problems (admin) is every open problem, critical first, then oldest first.
// A row whose node, app or backup schedule is gone is deleted, with its
// alert row.
func (o *Orchestrator) Problems(ctx context.Context) ([]Problem, error) {
	ns, err := o.nodeLeaf().List(ctx)
	if err != nil {
		return nil, err
	}
	nodes := map[string]bool{}
	var out []Problem
	for _, n := range ns {
		nodes[n.ID] = true
		if n.Role == node.Worker && n.Status == node.StatusOffline {
			p := Problem{Key: "node." + n.ID, Severity: SevCritical, Message: o.nodeDown(ctx, n.ID).Detail() + ".",
				Since: o.lastSeen(n.ID)}
			if p.Since.IsZero() {
				p.Since = n.CreatedAt
			}
			p.Link, p.LinkText, _ = o.problemLink(ctx, p.Key, nodes)
			out = append(out, p)
		}
	}
	if _, unsaved := o.RecoveryStatus(); unsaved {
		since := time.Now().UTC()
		if fi, err := os.Stat(filepath.Join(o.cfg.DataDir, installspec.RecoveryPendingFile)); err == nil {
			since = fi.ModTime().UTC()
		}
		out = append(out, Problem{Key: "recovery.unsaved", Severity: SevCritical, Since: since,
			Message: "The recovery key is not saved. Without it the panel backups cannot be opened.",
			Link:    "/-/admin/backups", LinkText: "Open backups"})
	}
	rows, err := o.store.Settings.ListPrefix(ctx, problemPrefix)
	if err != nil {
		return nil, err
	}
	var stored []storedProblem
	for k, v := range rows {
		var r problemRow
		if json.Unmarshal([]byte(v), &r) != nil {
			continue
		}
		p := Problem{Key: strings.TrimPrefix(k, problemPrefix), Severity: r.Severity, Message: r.Message, Since: r.Since}
		p.Do, p.On = addressDo(p.Key)
		var ok bool
		if p.Link, p.LinkText, ok = o.problemLink(ctx, p.Key, nodes); ok {
			stored = append(stored, storedProblem{Problem: p, row: r})
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err // a lookup that failed on a dead context is no proof the subject is gone
		}
		_ = o.store.Settings.Delete(ctx, k)
		_ = o.store.Settings.Delete(ctx, "alert."+p.Key)
	}
	out = append(out, o.groupProblems(ctx, stored)...)
	if err := ctx.Err(); err != nil {
		return nil, err // reads that failed on it were swallowed above
	}
	slices.SortFunc(out, func(a, b Problem) int {
		if c := cmp.Compare(sevRank(b.Severity), sevRank(a.Severity)); c != 0 {
			return c
		}
		return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.Key, b.Key))
	})
	return out, nil
}

// sevRank orders critical over warning over info (and anything else).
func sevRank(s string) int {
	switch s {
	case SevCritical:
		return 2
	case SevWarning:
		return 1
	}
	return 0
}

// Info says the problem is a notice: it never counts as something wrong
// (badges, the banner's count), it only sits in the list.
func (p Problem) Info() bool { return p.Severity == SevInfo }

// problemLink is the one place a problem's key becomes where it is fixed.
// ok is false when the node, app or schedule it is about is gone.
func (o *Orchestrator) problemLink(ctx context.Context, key string, nodes map[string]bool) (href, text string, ok bool) {
	kind, rest, _ := strings.Cut(key, ".")
	onNode := func(id string) (string, string, bool) {
		return "?drawer=node:" + id, "Open node", nodes[id]
	}
	switch kind {
	case "backup": // backup.panel, backup.schedule.<id>, backup.stale.<volume id>
		vid, stale := strings.CutPrefix(rest, "stale.")
		if stale {
			v, err := o.volumes.Get(ctx, vid)
			if errors.Is(err, errs.ErrNotFound) || (err == nil && v.OrphanedAt != nil) {
				return "", "", false
			}
			if ss, err := o.backups.Schedules(ctx, vid); err == nil && len(ss) == 0 {
				return "", "", false // the last schedule went: nothing is overdue
			}
			return o.volumeLink(ctx, v)
		}
		id, ok := strings.CutPrefix(rest, "schedule.")
		if !ok {
			return "/-/admin/backups", "Open backups", true
		}
		return o.scheduleLink(ctx, id)
	case "pitr": // pitr.lag.<instance id>, pitr.disk.<instance id>
		_, id, _ := strings.Cut(rest, ".")
		m, err := o.operated.Get(ctx, id)
		if err != nil {
			return "", "", false
		}
		t, err := o.tiles.Get(ctx, m.TileID)
		if err != nil {
			return "", "", false
		}
		return "/" + o.scopePath(ctx, ScopeEnv, t.EnvironmentID) + "?drawer=" + t.ID + "&tab=backups", "Open backups", true
	case "pgmon": // pgmon.<kind>.<instance id>
		sub, id, _ := strings.Cut(rest, ".")
		m, err := o.operated.Get(ctx, id)
		if err != nil {
			return "", "", false
		}
		t, err := o.tiles.Get(ctx, m.TileID)
		if err != nil {
			return "", "", false
		}
		if sub == "primarydown" { // the promote is on the drawer's overview
			return "/" + o.scopePath(ctx, ScopeEnv, t.EnvironmentID) + "?drawer=" + t.ID, "Promote a standby", true
		}
		return "/" + o.scopePath(ctx, ScopeEnv, t.EnvironmentID) + "?drawer=" + t.ID + "&tab=database", "Open database", true
	case "node", "disk", "diskmissing", "diskfull", "clock", "mem", "oomkill", "proxy":
		return onNode(strings.TrimPrefix(rest, "private.")) // proxy.private.<node>: its Tailscale listener
	case "certfail": // certfail.<node>.<host>
		id, _, _ := strings.Cut(rest, ".")
		return onNode(id)
	case "cert": // cert.root, cert.controller, cert.node.<id>
		if id, isNode := strings.CutPrefix(rest, "node."); isNode {
			return onNode(id)
		}
		return "/-/admin/keys", "Open keys", true
	case "conn": // conn.<connector id>, conn.<connector id>.<zone>, conn.<connector id>.ranges
		id, _, _ := strings.Cut(rest, ".")
		c, err := o.store.Connectors.Get(ctx, id)
		if err != nil {
			return "", "", false
		}
		if c.OrgID != nil {
			return "/" + o.scopePath(ctx, ScopeOrg, *c.OrgID), "Open org", true
		}
		return "/-/admin/connectors", "Open connectors", true
	case "xconn": // xconn.<install id>.run (run loop) and xconn.<install id>.<name> (set by the connector)
		id, name, _ := strings.Cut(rest, ".")
		in, err := o.extconn.Get(ctx, id)
		if err != nil {
			return "", "", false
		}
		if in.OrgID != nil {
			return "/" + o.scopePath(ctx, ScopeOrg, *in.OrgID), "Open org", true
		}
		if name == "headscale_dns" { // the records file and its Applied button are in the connection's dialog
			if href := o.TailscaleDialogHref(ctx); href != "" {
				return href, "Open Tailscale", true
			}
		}
		return "/-/admin/connectors", "Open connectors", true
	case "dns", "mail": // dns.records, mail.failed
		return "/-/admin/connectors", "Open connectors", true
	case "exitgone": // exitgone.<env id>, exitgone.default: the env has no exit left, or the default exit is gone
		if rest == "default" {
			return "/-/admin/traffic", "Open traffic", true
		}
		return o.envLink(ctx, rest)
	case "exitstale": // the default exit is stale: fixed on the traffic screen
		return "/-/admin/traffic", "Open traffic", true
	case "legacymove": // legacymove.<move id>
		m, err := o.store.Moves.Get(ctx, rest)
		if err != nil {
			return "/-/admin/alerts", "Open alerts", !errors.Is(err, errs.ErrNotFound)
		}
		return o.envLink(ctx, m.EnvID)
	case "restore": // restore.<volume id>
		v, err := o.volumes.Get(ctx, rest)
		if err != nil {
			return "/-/admin/alerts", "Open alerts", !errors.Is(err, errs.ErrNotFound)
		}
		return "/" + o.scopePath(ctx, v.ScopeKind, v.ScopeID) + "?drawer=" + v.ID + "&tab=backups", "Open backups", true
	case "rebuildfailed": // rebuildfailed.<env id>
		return o.envLink(ctx, rest)
	case "ingress": // ingress.blocked.<host>
		// a host closed because Tailscale has no connection: connecting it fixes that
		if b, bound, err := o.tsBindingOf(ctx); err == nil && (!bound || b.State == tsActive && b.ConnectorID == "") {
			return "/-/admin/connectors", "Connect Tailscale", true
		}
		return "/-/admin/domains", "Open domains", true
	case "cutover": // cutover.<host>: public answers that survive a move to private
		return "/-/admin/domains", "Open domains", true
	case "upgrade": // upgrade.direct_open: one-off, dismissed by hand
		return "/-/admin/domains", "Open domains", true
	case "panel": // panel.address, panel.resolve, panel.reach, panel.tailscale
		if rest == "tailscale" {
			return "/-/admin/connectors", "Connect Tailscale", true
		}
		return "/-/admin/domains", "Open domains", true
	case "config": // config.invalid.server, config.drift.server, ....<org id>
		if strings.HasSuffix(rest, ".server") {
			return "/-/admin/config", "Open config", true
		}
		_, id, _ := strings.Cut(rest, ".")
		if _, err := o.orgs.Get(ctx, id); errors.Is(err, errs.ErrNotFound) {
			return "", "", false
		}
		return "/" + o.scopePath(ctx, ScopeOrg, id) + "?drawer=org:" + id + "&tab=config", "Open config", true
	case "address": // address.<kind>[.<node id or change id>]
		return o.addressLink(ctx, rest, nodes)
	case "observe":
		return "/-/admin/metrics", "Open metrics and logs", true
	case "crash", "down", "allow", "oomapp", "route", "fwdaddr": // allow.<tile id>: port sources that do not resolve
		t, err := o.store.Tiles.Get(ctx, rest)
		if errors.Is(err, errs.ErrNotFound) {
			return "", "", false
		}
		// the tile URL itself is a placeholder; its drawer opens over the env canvas
		return "/" + o.scopePath(ctx, ScopeEnv, t.EnvironmentID) + "?drawer=" + rest + "&tab=status", "Open app", true
	}
	return "/-/admin/alerts", "Open alerts", true
}

// envLink is an env's problem link: the env page. ok is false once the env
// is gone; a failed read keeps the row, since some are raised only once.
func (o *Orchestrator) envLink(ctx context.Context, envID string) (href, text string, ok bool) {
	if _, err := o.store.Environments.Get(ctx, envID); err != nil {
		return "/-/admin/alerts", "Open alerts", !errors.Is(err, errs.ErrNotFound)
	}
	return "/" + o.scopePath(ctx, ScopeEnv, envID), "Open env", true
}

// scheduleLink is a volume schedule's problem link: the Storage row of the
// first tile that mounts the volume, else its env. ok is false once the
// schedule or its volume is gone.
func (o *Orchestrator) scheduleLink(ctx context.Context, id string) (href, text string, ok bool) {
	s, err := o.backups.GetSchedule(ctx, id)
	if errors.Is(err, errs.ErrNotFound) {
		return "", "", false
	}
	v, err := o.volumes.Get(ctx, s.VolumeID)
	if errors.Is(err, errs.ErrNotFound) || (err == nil && v.OrphanedAt != nil) {
		return "", "", false // a volume dropped from its stack file has no problem
	}
	return o.volumeLink(ctx, v)
}

// volumeLink is where a volume is fixed: the Storage row of the first tile
// that mounts it, else its env.
func (o *Orchestrator) volumeLink(ctx context.Context, v Volume) (href, text string, ok bool) {
	if ts, _ := o.mounters(ctx, v); len(ts) > 0 {
		// the tile URL itself is a placeholder; its drawer opens over the env canvas
		return "/" + o.scopePath(ctx, ScopeEnv, ts[0].EnvironmentID) + "?drawer=" + ts[0].ID + "&tab=settings&open=storage", "Open storage", true
	}
	return "/" + o.scopePath(ctx, v.ScopeKind, v.ScopeID), "Open env", true
}

// restoreEnded keeps a volume's problem as a restore or wipe job ends.
func (o *Orchestrator) restoreEnded(j store.Job) {
	var p struct {
		Target string `json:"target_volume_id"`
		Wiped  string `json:"volume_id"`
	}
	if j.Kind != string(kindRestore) && j.Kind != string(kindVolumeWipe) || json.Unmarshal([]byte(j.Payload), &p) != nil {
		return
	}
	o.restoreProblem(context.Background(), cmp.Or(p.Target, p.Wiped))
}

// restoreProblem opens or clears the problem of the volume's record. One that
// cannot be read, or is being written, leaves it as it is.
func (o *Orchestrator) restoreProblem(ctx context.Context, volumeID string) {
	key := "alert.restore." + volumeID
	rec, has, err := getVolVerdict(ctx, o.store.Settings, volumeID)
	if err != nil || has && rec.State == volWriting {
		return
	}
	if !has || rec.State != volIncomplete {
		o.clearProblem(ctx, key)
		return
	}
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return
	}
	ts, _ := o.holderRows(ctx, v) // the names are best effort
	cs, _ := o.consumers(ctx, v)
	where := v.Slug + " in " + o.scopePath(ctx, v.ScopeKind, v.ScopeID)
	msg := "The restore of " + where + " failed part way. Its data is incomplete. Restore it again"
	switch {
	case rec.FromBackup:
		msg = where + " was restored from a backup of incomplete data. Restore an older backup"
	case rec.Wipe:
		msg = "The wipe of " + where + " failed part way. Its data is incomplete. Wipe it again, or restore it"
	}
	if ts = append(ts, cs...); len(ts) > 0 {
		var apps []string
		for _, t := range ts {
			apps = append(apps, t.Slug)
		}
		msg += " before you start " + strings.Join(apps, ", ")
	}
	o.updateProblem(ctx, key, SevCritical, msg+".", func(r *problemRow) {
		if rec.Since.After(r.DismissedAt) { // a newer half write
			r.Since, r.Dismissed, r.DismissedAt = rec.Since, false, time.Time{}
		}
	})
}

// wipedRestores ends the half written state of a wiped volume. The time stays
// on the row: a backup taken before it still holds that data.
func (o *Orchestrator) wipedRestores(ctx context.Context, volumeID string) error {
	js, err := o.jobRows.Restores(ctx, volumeID)
	for _, j := range js {
		if job.HalfWritten(j) {
			var m map[string]any
			_ = json.Unmarshal([]byte(j.Payload), &m) // HalfWritten read it
			m[job.HalfWrittenKey] = time.Now().UTC()
			b, _ := json.Marshal(m)
			j.Payload = string(b)
			err = errors.Join(err, o.jobRows.SetLock(ctx, j)) // writes the row
		}
	}
	o.restoreProblem(ctx, volumeID)
	return err
}

// bootRestores is restoreProblem for every record: the boot may have written
// it, or the panel died before the problem was.
func (o *Orchestrator) bootRestores(ctx context.Context) {
	recs, err := o.store.Settings.ListPrefix(ctx, volVerdictKey)
	if err != nil {
		slog.Warn("problems: volume records not read", "err", err)
		return
	}
	for key := range recs {
		o.restoreProblem(ctx, strings.TrimPrefix(key, volVerdictKey))
	}
}

// downAlertKey is the problem of a tile whose deploy failed and left it with
// no container: after a restore that lost its image, or a first deploy that
// never came up. A deploy that works or a stop clears it; a deleted tile
// drops it (problemLink).
func downAlertKey(tileID string) string { return "alert.down." + tileID }

// downAfterFailedDeploy opens the down problem when a deploy failed for real
// (not parked on approval or an unset param, not cancelled) and the tile has
// no container left. A failed deploy with the old container still up is the
// canvas's "degraded", not a banner line.
func (o *Orchestrator) downAfterFailedDeploy(ctx context.Context, tileID string, err error) {
	_, unset := errs.IsUnset(err)
	_, approval := errs.IsNeedsApproval(err)
	if unset || approval || ctx.Err() != nil {
		return
	}
	t, terr := o.store.Tiles.Get(ctx, tileID)
	if terr != nil || t.Kind == tile.Slice || tile.RunToCompletion(t.Kind) {
		return // no containers to be down
	}
	if cs, rerr := o.tiles.Replicas(ctx, t); rerr != nil || len(cs) > 0 {
		return
	}
	env := ""
	if e, eerr := o.store.Environments.Get(ctx, t.EnvironmentID); eerr == nil {
		env = " in " + e.Name
	}
	o.openProblem(ctx, downAlertKey(tileID), SevCritical, t.Name+env+" is down: its deploy failed.")
}

// routeAlertKey is the problem of a tile with a domain the proxy holds.
func routeAlertKey(tileID string) string { return "alert.route." + tileID }

// leftOutBuilt keeps the held record and the route problems to what a build
// judged: a tile with held rows opens its problem, a tile that built clears
// it. whole says the build finished, so a tile it did not judge is gone and
// its problem goes too.
func (o *Orchestrator) leftOutBuilt(ctx context.Context, judged map[string][]domain.Held, whole bool) {
	verdict := make(map[string][]domain.Held, len(judged))
	freed := o.freedBy(ctx, judged, whole)
	for id, hs := range judged {
		if len(hs) == 0 {
			verdict[id] = nil
			// the problem ends when the proxy has taken the change (HeldCount, pruneFreed)
			if len(freed[id]) == 0 && len(o.domApply.freedOf(id)) == 0 {
				o.clearProblem(ctx, routeAlertKey(id))
			}
			continue
		}
		hs = slices.SortedFunc(slices.Values(hs), func(a, b domain.Held) int { return cmp.Compare(a.Addr, b.Addr) })
		for i := range hs {
			hs[i].Why = whySentence(hs[i].Addr, hs[i].Why)
		}
		verdict[id] = hs
		many := len(hs) > 1
		if ds, derr := o.domains.ListByTile(ctx, id); derr == nil && len(ds) > 1 {
			many = true // the tile has others: say which one
		}
		o.openProblem(ctx, routeAlertKey(id), SevWarning, o.tileLabel(ctx, id)+heldText(hs, many))
	}
	o.domApply.judged(verdict, whole, freed)
	o.settleFreed(ctx) // rows the proxy has taken already end their problem now
	if whole {
		o.sweep(ctx, "route.", func(rest string) bool { return len(judged[rest]) > 0 || len(o.domApply.freedOf(rest)) > 0 })
	}
}

// freedBy is, per tile, the rows verdict stops holding that the last verdict
// held, with the run that frees them and the nodes that must apply it. A
// finished build (whole) also frees the rows of a tile it did not judge: it
// has no route for them any more. The build runs inside the Syncer's current
// run, so Runs is that run's number.
func (o *Orchestrator) freedBy(ctx context.Context, verdict map[string][]domain.Held, whole bool) map[string][]freedHeld {
	out := map[string][]freedHeld{}
	gen := o.sync.Runs()
	ids := slices.Collect(maps.Keys(verdict))
	if whole {
		o.domApply.mu.Lock()
		ids = slices.AppendSeq(ids, maps.Keys(o.domApply.left))
		o.domApply.mu.Unlock()
	}
	for _, id := range ids {
		hs := verdict[id]
		var nodes []string
		for _, old := range o.domApply.leftHeld(id) {
			if slices.ContainsFunc(hs, func(h domain.Held) bool { return h.Addr == old.Addr }) || slices.ContainsFunc(out[id], func(f freedHeld) bool { return f.addr == old.Addr }) {
				continue
			}
			if nodes == nil {
				nodes, _ = o.servingNodes(ctx, id)
			}
			out[id] = append(out[id], freedHeld{addr: old.Addr, gen: gen, nodes: nodes})
		}
	}
	return out
}

// tileLabel starts a tile problem's text: "web in dev: " as the down problem
// names it, so three tiles never give three identical rows.
func (o *Orchestrator) tileLabel(ctx context.Context, tileID string) string {
	t, err := o.store.Tiles.Get(ctx, tileID)
	if err != nil {
		return ""
	}
	if e, err := o.store.Environments.Get(ctx, t.EnvironmentID); err == nil {
		return t.Name + " in " + e.Name + ": "
	}
	return t.Name + ": "
}

// heldText is the problem of a tile's held rows: each one's reason, with its
// address in front when the tile has several rows, unless the reason names it.
func heldText(hs []domain.Held, many bool) string {
	var text []string
	for _, h := range hs {
		switch {
		case strings.HasPrefix(h.Why, h.Addr+": "):
			text = append(text, h.Why) // names its address already: once is enough
		case many:
			text = append(text, "Domain "+h.Addr+": "+h.Why)
		default:
			text = append(text, h.Why)
		}
	}
	return strings.Join(text, " ")
}

// whySentence is sentence for the reason a row is held, which may start with
// the row's address: a host never gets a capital letter.
func whySentence(addr, why string) string {
	if strings.HasPrefix(why, addr+": ") {
		if !strings.HasSuffix(why, ".") {
			why += "."
		}
		return why
	}
	return sentence(why)
}

// sentence is s as one capitalised sentence with a full stop.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if r, n := utf8.DecodeRuneInString(s); unicode.IsLower(r) {
		s = string(unicode.ToUpper(r)) + s[n:]
	}
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

const bootRulesAlertKey = "alert.bootrules"

// saveBootRules raises a problem when the boot rules could not be kept, and
// clears it on the next good save. It hands err back to the caller unchanged.
func (o *Orchestrator) saveBootRules(err error) error {
	ctx := context.Background()
	if err != nil {
		o.openProblem(ctx, bootRulesAlertKey, SevWarning, "The firewall rules for boot could not be saved. They are active now but will not survive a reboot.")
		return err
	}
	o.clearProblem(ctx, bootRulesAlertKey)
	return nil
}
