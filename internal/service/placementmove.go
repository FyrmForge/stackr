package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// Placement moves: repointing a placement moves every env on it to the new
// node, after CI-style checks; a pin change that moves an existing env goes
// through the same flow. The env moves are the ones in move.go (live, one
// job per env); a placement_moves row ties them together, and the placement
// keeps its old node until every env is on the new one.

const (
	auditPlacementMove = "placement.move"
	auditPlacementNode = "placement.node"

	pmRunning = "running"
	pmFailed  = "failed"
	pmDone    = "done"
)

// placementMoveMu serialises placementMoveSettle: the env moves of one
// repoint end on different jobs.
// ponytail: one global lock, a per-placement one if settles ever queue up.
var placementMoveMu sync.Mutex

// pmQueued counts the pmRun calls still queueing the env moves of a repoint
// (under placementMoveMu): an env not begun yet is no leftover.
var pmQueued = map[string]int{}

func pmQueueing(id string) (end func()) {
	placementMoveMu.Lock()
	pmQueued[id]++
	placementMoveMu.Unlock()
	return sync.OnceFunc(func() { // ended twice: by pmRun, then by its caller's defer
		placementMoveMu.Lock()
		defer placementMoveMu.Unlock()
		if pmQueued[id]--; pmQueued[id] <= 0 {
			delete(pmQueued, id)
		}
	})
}

// MoveEnvLine is one env a move takes along.
type MoveEnvLine struct {
	Path     string
	Volumes  int
	Tiles    int
	Bytes    int64  // -1 = unknown
	Downtime string // "about 20 s"
}

// PlacementMovePlan is the checks and impact of a move before it runs.
type PlacementMovePlan struct {
	Placement, From, To string // node names (admin) or placement names (env pin change)
	Restore             bool   // the source was forgotten: restore from backups
	Envs                []MoveEnvLine
	Checks              []planfile.Check
	OK                  bool
	// DNS is the hosts the move sends to another ingress node (not looked up;
	// see CheckDNS).
	DNS DNSMove
	// Warnings are facts the owner should see that never fail a check: one
	// per host path an env mounts, which is not copied.
	Warnings []string
}

// PlacementMoveStatus is a running or finished repoint. Envs is every env
// of the placement, named by path, with its move when it has one.
type PlacementMoveStatus struct {
	State     string // running | failed | done
	From, To  string
	Done, All int
	Error     string
	Envs      []MoveStatus
}

// MoveNeeded is SetPin's refusal when the pin change moves envs: one plan
// per env, each's Placement its path.
type MoveNeeded struct{ Plans []PlacementMovePlan }

func (e *MoveNeeded) Error() string {
	paths := make([]string, len(e.Plans))
	for i, p := range e.Plans {
		paths[i] = p.Placement
	}
	return "this pin change moves " + strings.Join(paths, ", ") + "; confirm the move"
}

// ---- checks ----

// pmNames says how a check names a node: admins see node names, an org's
// owners see the placement the node stands for.
type pmNames struct {
	label func(nodeID string) string
	admin bool
}

func (o *Orchestrator) pmNodeNames(ctx context.Context) pmNames {
	name := o.nodeNamer(ctx)
	fs, _ := o.store.ForgottenNodes.List(ctx)
	return pmNames{admin: true, label: func(id string) string {
		if i := slices.IndexFunc(fs, func(f store.ForgottenNode) bool { return f.ID == id }); i >= 0 {
			return fs[i].Name
		}
		return name(id)
	}}
}

// pmForgotten: the node id is in forgotten_nodes.
func (o *Orchestrator) pmForgotten(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	fs, err := o.store.ForgottenNodes.List(ctx)
	return slices.ContainsFunc(fs, func(f store.ForgottenNode) bool { return f.ID == id }), err
}

// envForgotten: the env's node is forgotten, so nothing of it runs and a
// Docker call for it can only fail; edits to it are record-only.
func (o *Orchestrator) envForgotten(ctx context.Context, envID string) bool {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return false
	}
	f, _ := o.pmForgotten(ctx, e.NodeID)
	return f
}

// moveChecks are the CI-style checks of moving the envs from one node to
// another. fromNode "" is no node yet; a forgotten fromNode is a restore.
func (o *Orchestrator) moveChecks(ctx context.Context, envIDs []string, fromNode, toNode string) ([]planfile.Check, error) {
	return o.pmChecks(ctx, envIDs, fromNode, toNode, Needs{}, o.pmNodeNames(ctx), nil)
}

// pmVolumes are the env's volumes, orphans excluded, read from the rows
// alone: a waiting env has no node to ask.
func (o *Orchestrator) pmVolumes(ctx context.Context, envID string) ([]store.Volume, error) {
	vs, err := o.store.Volumes.ListByScope(ctx, "env", envID)
	return slices.DeleteFunc(vs, func(v store.Volume) bool { return v.OrphanedAt != nil }), err
}

// pmEnvNeeds is what the envs ask of the node they land on (envNeeds, per
// env) plus what extra adds, with the volumes and tiles the checks size.
func (o *Orchestrator) pmEnvNeeds(ctx context.Context, envIDs []string, extra Needs) (needs Needs, vols []store.Volume, tiles []store.Tile, err error) {
	needs = extra
	for _, id := range envIDs {
		n, err := o.envNeeds(ctx, id)
		if err != nil {
			return needs, nil, nil, err
		}
		needs.Storage = needs.Storage || n.Storage
		vs, err := o.pmVolumes(ctx, id)
		if err != nil {
			return needs, nil, nil, err
		}
		ts, err := o.store.Tiles.ListByEnv(ctx, id)
		if err != nil {
			return needs, nil, nil, err
		}
		vols, tiles = append(vols, vs...), append(tiles, ts...)
	}
	return needs, vols, tiles, nil
}

func (o *Orchestrator) pmChecks(ctx context.Context, envIDs []string, from, to string, extra Needs, nm pmNames, sizes map[string]int64) ([]planfile.Check, error) {
	toNode, err := o.store.Nodes.Get(ctx, to)
	if err != nil {
		return nil, err
	}
	forgotten, err := o.pmForgotten(ctx, from)
	if err != nil {
		return nil, err
	}
	needs, vols, tiles, err := o.pmEnvNeeds(ctx, envIDs, extra)
	if err != nil {
		return nil, err
	}
	toName := nm.label(to)
	noSource := from == "" || forgotten
	toFacts := o.reportedFacts(ctx, toNode)
	var fromFacts *worker.Facts
	if !noSource {
		if fn, err := o.store.Nodes.Get(ctx, from); err == nil {
			fromFacts = o.reportedFacts(ctx, fn)
		}
	}

	var out []planfile.Check
	add := func(name string, ok bool, detail string) {
		out = append(out, planfile.Check{Name: name, OK: ok, Detail: detail})
	}

	// target online
	toUp := o.nodeUp(ctx, to) == nil
	if !toUp {
		add("target online", false, toName+" is offline")
	} else {
		add("target online", true, toName+" is online")
	}

	// mesh link: a measure of a link with an end down is stale
	switch {
	case noSource:
		add("mesh link", true, "no source node to reach")
	case !toUp:
		add("mesh link", false, "needs "+toName+" online")
	case o.nodeUp(ctx, from) != nil:
		add("mesh link", false, "needs "+nm.label(from)+" online")
	case o.mesh == nil:
		add("mesh link", true, "mesh not running")
	default:
		direct, judged := o.mesh.Direct(from, to)
		via := o.mesh.Via(from, to)
		switch {
		case !judged:
			add("mesh link", true, "link not measured yet")
		case direct:
			add("mesh link", true, "direct")
		case via != "":
			add("mesh link", true, "relayed through "+nm.label(via))
		default:
			add("mesh link", false, "no link between "+nm.label(from)+" and "+toName)
		}
	}

	// tags
	if miss := planfile.Fits(node.Tags(toNode), needs); len(miss) > 0 {
		add("tags", false, toName+" "+strings.Join(miss, ", "))
	} else {
		add("tags", true, "tags fit")
	}

	// disk
	restore := map[string]bool{}
	if forgotten {
		for _, id := range envIDs {
			e, err := o.store.Environments.Get(ctx, id)
			if err != nil {
				return nil, err
			}
			if e.NodeID != from {
				continue
			}
			vs, err := o.pmVolumes(ctx, id)
			if err != nil {
				return nil, err
			}
			for _, v := range vs {
				restore[v.ID] = true
			}
		}
	}
	out = append(out, o.pmDisk(ctx, from, to, from == "", restore, vols, nm, sizes))

	// memory
	ok, detail := pmMemory(toName, toFacts, tiles)
	add("memory", ok, detail)

	// cpu arch
	switch {
	case noSource || fromFacts == nil || toFacts == nil || fromFacts.Arch == "" || toFacts.Arch == "":
		add("cpu arch", true, "arch not compared")
	case fromFacts.Arch != toFacts.Arch:
		add("cpu arch", false, fmt.Sprintf("%s is %s, %s is %s", nm.label(from), fromFacts.Arch, toName, toFacts.Arch))
	default:
		add("cpu arch", true, toFacts.Arch)
	}

	// source online
	switch {
	case from == "":
		add("source online", true, "no source node")
	case forgotten:
		add("source online", true, nm.label(from)+" is forgotten: restore from backups")
	default:
		if _, err := o.store.Nodes.Get(ctx, from); err != nil {
			add("source online", false, "the source node is gone")
		} else if o.nodeUp(ctx, from) != nil {
			msg := nm.label(from) + " is offline"
			if nm.admin {
				msg += ": wait for it, or forget it to restore from backups"
			} else {
				msg += ": wait for it"
			}
			add("source online", false, msg)
		} else {
			add("source online", true, nm.label(from)+" is online")
		}
	}

	// standby: an instance's standby never shares a node with its primary
	// (listed only when it fails)
	if detail, err := o.pmStandbys(ctx, envIDs, to, toName); err != nil {
		return nil, err
	} else if detail != "" {
		add("standby", false, detail)
	}

	// version: a node on another build may order its firewall differently; a
	// move that copies nothing (no volumes, or no source) never opens it
	if len(vols) > 0 && !noSource {
		if msg := o.versionMismatch(ctx, []string{to, from}, nm, false); msg != "" { // listed only when it fails
			add("version", false, msg)
		}
	}
	return out, nil
}

// pmStandbys is the conflict when a postgres instance of envs has a standby
// on node to, else "".
func (o *Orchestrator) pmStandbys(ctx context.Context, envIDs []string, to, toName string) (string, error) {
	for _, id := range envIDs {
		if err := o.noStandbyOn(ctx, id, to); err != nil {
			if _, ok := errs.IsConflict(err); ok {
				return toName + ": " + err.Error(), nil
			}
			return "", err
		}
	}
	return "", nil
}

// pmDisk: the target's free disk against the volumes' sizes plus 10%. A
// restored volume (one on the forgotten node) is sized by its newest backup; a volume with none would
// start empty, which fails the check overridably (MovePlacement's
// startEmpty). A size or a disk that cannot be read is a detail, never a
// failure.
func (o *Orchestrator) pmDisk(ctx context.Context, from, to string, waiting bool, restore map[string]bool, vols []store.Volume, nm pmNames, sizes map[string]int64) planfile.Check {
	c := planfile.Check{Name: "disk", OK: true}
	switch {
	case len(vols) == 0:
		c.Detail = "no volumes"
		return c
	case waiting:
		c.Detail = "no data yet: the envs wait for a node"
		return c
	}
	var total uint64
	unknown := 0
	var bare []string
	if sizes == nil {
		var live []store.Volume
		for _, v := range vols {
			if !restore[v.ID] {
				live = append(live, v)
			}
		}
		sizes = o.volumes.SizesFresh(ctx, live)
	}
	for _, v := range vols {
		if restore[v.ID] {
			r, err := o.newestBackup(ctx, v.ID)
			switch {
			case err != nil:
				c.OK, c.Detail = false, err.Error()
				return c
			case r == nil:
				bare = append(bare, v.Slug)
			case r.SizeBytes > 0:
				total += uint64(r.SizeBytes)
			default:
				unknown++
			}
			continue
		}
		sz := pmSize(v, sizes)
		if sz < 0 {
			unknown++
			continue
		}
		total += uint64(sz)
	}
	free, disk, err := o.dataDiskOf(ctx, to)
	if err != nil {
		c.OK, c.Detail = false, nm.label(to)+": "+err.Error()
		return c
	}
	if free == 0 && disk == 0 {
		c.Detail = nm.label(to) + " does not report its disk"
	} else {
		c.OK = free >= total+total/10
		c.Detail = fmt.Sprintf("%s free %s, needs %s + 10%%", nm.label(to), gb(free), gb(total))
		if unknown > 0 {
			c.Detail += fmt.Sprintf(" (%d sizes unknown)", unknown)
		}
	}
	if len(bare) > 0 {
		note := "no backup for " + strings.Join(bare, ", ") + "; they start empty"
		if len(bare) == 1 {
			note = "no backup for " + bare[0] + "; it starts empty"
		}
		c.Detail = note + " (" + c.Detail + ")"
		c.Overridable, c.OK = c.OK, false // a short disk stays a hard fail
	}
	return c
}

// pmMemory: the target's free memory against the tiles' limits. Tiles with
// no limit are a detail line.
func pmMemory(toName string, f *worker.Facts, tiles []store.Tile) (bool, string) {
	var mb uint64
	unlimited := 0
	for _, t := range tiles {
		if t.MemLimitMB > 0 {
			mb += uint64(t.MemLimitMB)
		} else {
			unlimited++
		}
	}
	note := ""
	if unlimited > 0 {
		note = fmt.Sprintf(" (%d tiles have no limit)", unlimited)
		if unlimited == 1 {
			note = " (1 tile has no limit)"
		}
	}
	switch {
	case mb == 0:
		return true, "no memory limits set" + note
	case f == nil || f.MemFree == 0:
		return true, toName + " does not report its memory" + note
	}
	need := mb << 20
	return f.MemFree >= need, fmt.Sprintf("%s free %s, needs %s%s", toName, gb(f.MemFree), gb(need), note)
}

// ---- plans ----

// pmDowntime is the heuristic shown in plans before sizes are known: 5 s plus
// 5 s per tile for a live move (it stops the env for the last sync and the
// start). With sizes it is pmDowntimeBytes (movesafety.go).
func pmDowntime(tiles int) string { return pmDowntimeBytes(tiles, 0) }

func (o *Orchestrator) pmEnvPath(ctx context.Context, e store.Environment) (string, error) {
	st, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return "", err
	}
	og, err := o.store.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return "", err
	}
	return og.Slug + "/" + st.Slug + "/" + e.Slug, nil
}

// pmSizes measures the volumes of the envs once, fresh: one helper run per
// node for the whole plan, handed to pmLine and pmDisk. Envs on restoreNode
// (the placement's forgotten node, "" for none) read sizes from backups and
// measure nothing; every other env is measured even then. SizesFresh fills
// -1 for a volume it cannot read, so a plan never measures a volume alone.
func (o *Orchestrator) pmSizes(ctx context.Context, es []store.Environment, restoreNode string) (map[string]int64, error) {
	var vs []store.Volume
	for _, e := range es {
		if e.NodeID == "" || e.NodeID == restoreNode {
			continue
		}
		v, err := o.pmVolumes(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		vs = append(vs, v...)
	}
	return o.volumes.SizesFresh(ctx, vs), nil
}

// pmSize is the volume's size from sizes, -1 when it was not measured: a plan
// never decides on the cache's unknown.
func pmSize(v store.Volume, sizes map[string]int64) int64 {
	if sz, ok := sizes[v.ID]; ok {
		return sz
	}
	return -1
}

// pmLine is one env's row of a plan; sizes are read on the env's node.
func (o *Orchestrator) pmLine(ctx context.Context, e store.Environment, restore bool, sizes map[string]int64) (MoveEnvLine, error) {
	path, err := o.pmEnvPath(ctx, e)
	if err != nil {
		return MoveEnvLine{}, err
	}
	vols, err := o.pmVolumes(ctx, e.ID)
	if err != nil {
		return MoveEnvLine{}, err
	}
	ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
	if err != nil {
		return MoveEnvLine{}, err
	}
	l := MoveEnvLine{Path: path, Volumes: len(vols), Tiles: len(ts), Downtime: pmDowntime(len(ts))}
	switch {
	case e.NodeID == "":
		l.Downtime = "none, it is waiting for a node"
	case restore:
		l.Bytes, l.Downtime = -1, "until restored from backups"
	default:
		if sizes == nil {
			sizes = o.volumes.SizesFresh(ctx, vols)
		}
		for _, v := range vols {
			sz := pmSize(v, sizes)
			if sz < 0 {
				l.Bytes = -1
				break
			}
			l.Bytes += sz
		}
		l.Downtime = pmDowntimeBytes(len(ts), l.Bytes)
	}
	return l, nil
}

// pmIdle says the plans move nothing that runs or holds data: no tile
// stops and no volume moves, so the move needs no typed confirm.
func pmIdle(ps []PlacementMovePlan) bool {
	for _, p := range ps {
		if p.Restore {
			return false
		}
		for _, e := range p.Envs {
			if e.Tiles > 0 || e.Volumes > 0 {
				return false
			}
		}
	}
	return true
}

// MovesIdle is pmIdle for the dialog: no typed confirm is needed.
func MovesIdle(ps []PlacementMovePlan) bool { return pmIdle(ps) }

// pmAsks says the move needs a confirm: it stops something or moves data, or
// it changes a host's ingress, whose DNS the owner must see first.
func pmAsks(ps []PlacementMovePlan) bool {
	return !pmIdle(ps) || slices.ContainsFunc(ps, func(p PlacementMovePlan) bool { return !p.DNS.Empty() })
}

// Asks says this move needs a confirm (pmAsks).
func (p PlacementMovePlan) Asks() bool { return pmAsks([]PlacementMovePlan{p}) }

func pmOK(cs []planfile.Check) bool {
	return !slices.ContainsFunc(cs, func(c planfile.Check) bool { return !c.OK })
}

// pmAcks are the details of the failed checks an acknowledgement overrides;
// nil when another check failed too, or none did.
func pmAcks(cs []planfile.Check) []string {
	var out []string
	for _, c := range cs {
		switch {
		case c.OK:
		case !c.Overridable:
			return nil
		default:
			out = append(out, c.Detail)
		}
	}
	return out
}

// pmFailedChecks is the failed checks, one line.
func pmFailedChecks(cs []planfile.Check) string {
	var out []string
	for _, c := range cs {
		if !c.OK {
			out = append(out, c.Name+": "+c.Detail)
		}
	}
	return strings.Join(out, "; ")
}

// pmMovers are the placement's envs that a repoint to nodeID touches: the
// ones not on it already (a nodeless env is given the node).
func pmMovers(es []store.Environment, nodeID string) []store.Environment {
	return slices.DeleteFunc(slices.Clone(es), func(e store.Environment) bool { return e.NodeID == nodeID })
}

// PlanPlacementMove is the checks and envs of repointing a placement (admin).
func (o *Orchestrator) PlanPlacementMove(ctx context.Context, placement, toNode string) (PlacementMovePlan, error) {
	p, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return PlacementMovePlan{}, err
	}
	to, err := o.nodeByRef(ctx, toNode)
	if err != nil {
		return PlacementMovePlan{}, err
	}
	if p.NodeID == to.ID {
		return PlacementMovePlan{}, errs.Conflictf("%s is already on %s", p.Name, to.Name)
	}
	es, err := o.store.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return PlacementMovePlan{}, err
	}
	forgotten, err := o.pmForgotten(ctx, p.NodeID)
	if err != nil {
		return PlacementMovePlan{}, err
	}
	nm := o.pmNodeNames(ctx)
	plan := PlacementMovePlan{Placement: p.Name, To: to.Name, Restore: forgotten}
	if p.NodeID != "" {
		plan.From = nm.label(p.NodeID)
	}
	movers := pmMovers(es, to.ID)
	restoreNode := ""
	if forgotten {
		restoreNode = p.NodeID
	}
	sizes, err := o.pmSizes(ctx, movers, restoreNode)
	if err != nil {
		return plan, err
	}
	var ids []string
	for _, e := range movers {
		l, err := o.pmLine(ctx, e, forgotten && e.NodeID == p.NodeID, sizes)
		if err != nil {
			return plan, err
		}
		plan.Envs = append(plan.Envs, l)
		ids = append(ids, e.ID)
	}
	if plan.Warnings, err = o.pmHostWarnings(ctx, ids, to.Name); err != nil {
		return plan, err
	}
	extra, err := o.pmOverrideNeeds(ctx, p.ID)
	if err != nil {
		return plan, err
	}
	if plan.Checks, err = o.pmChecks(ctx, ids, p.NodeID, to.ID, extra, nm, sizes); err != nil {
		return plan, err
	}
	plan.OK = pmOK(plan.Checks)
	return plan, nil
}

// pmOverrideNeeds: a placement named as an ingress override needs an ingress
// node; one named in an exit ladder needs an egress node.
func (o *Orchestrator) pmOverrideNeeds(ctx context.Context, placementID string) (Needs, error) {
	var n Needs
	picks, err := o.store.IngressPicks.ListByPlacement(ctx, placementID)
	if err != nil {
		return n, err
	}
	rungs, err := o.store.ExitLadders.ListByTarget(ctx, placementID)
	if err != nil {
		return n, err
	}
	n.Ingress, n.Egress = len(picks) > 0, len(rungs) > 0
	return n, nil
}

// ---- repoint ----

// MovePlacement (admin) repoints a placement: confirm is its name. The checks
// run again; the job is not awaited. A placement with no node is given one
// (its waiting envs deploy), one on a forgotten node is restored from
// backups, one with no envs repoints at once; those return no job.
// startEmpty acknowledges a restore's volumes that have no backup: they
// start empty. Without it such a restore is refused.
func (o *Orchestrator) MovePlacement(ctx context.Context, by *Principal, placement, toNode, confirm string, startEmpty bool) (Job, error) {
	if by == nil {
		return Job{}, errs.ErrRefused
	}
	if confirm != placement {
		return Job{}, errs.Invalidf("confirm", "type %s to confirm the move", placement)
	}
	plan, err := o.PlanPlacementMove(ctx, placement, toNode)
	if err != nil {
		return Job{}, err
	}
	acks := pmAcks(plan.Checks)
	switch {
	case plan.OK:
	case acks == nil:
		return Job{}, errs.Conflictf("the checks failed: %s", pmFailedChecks(plan.Checks))
	case !startEmpty:
		return Job{}, errs.Invalidf("start_empty", "%s; acknowledge it to restore anyway", strings.Join(acks, "; "))
	}
	p, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return Job{}, err
	}
	to, err := o.nodeByRef(ctx, toNode)
	if err != nil {
		return Job{}, err
	}
	if p.NodeID == "" {
		return Job{}, o.placementNodeSet(ctx, by, p.ID, to.ID)
	}
	if last, err := o.store.PlacementMoves.Latest(ctx, p.ID); err == nil && last.State == pmRunning {
		return Job{}, errs.Conflictf("a move of %s is already running", p.Name)
	} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return Job{}, err
	}
	if plan.Restore {
		return o.restorePlacement(ctx, by, p.ID, to.ID, acks)
	}
	pm, end, err := o.pmBegin(ctx, by, p, to.ID, false)
	defer end()
	if err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditPlacementMove, "placement", p.ID, fmt.Sprintf("%s: %s -> %s", p.Name, plan.From, plan.To))
	return o.pmRun(ctx, by, pm, end)
}

// pmBegin writes the running row. It counts as queueing before it can be
// seen, until end (pmRun's, safe to repeat): a settle in between ends nothing.
func (o *Orchestrator) pmBegin(ctx context.Context, by *Principal, p store.Placement, toNode string, restore bool) (pm store.PlacementMove, end func(), err error) {
	pm = store.PlacementMove{
		ID: uuid.NewString(), PlacementID: p.ID, FromNode: p.NodeID, ToNode: toNode, Restore: restore,
		State: pmRunning, By: by.User.ID, KeyID: by.KeyID, StartedAt: time.Now().UTC(),
	}
	return pm, pmQueueing(pm.ID), o.store.PlacementMoves.Create(ctx, pm)
}

// restorePlacement is a repoint off a forgotten node (D8): MovePlacement
// calls it when the source is in forgotten_nodes. Each env is rehomed,
// deployed and restored from backups. acks are the acknowledged checks (the
// volumes that start empty), for the security log.
func (o *Orchestrator) restorePlacement(ctx context.Context, by *Principal, placementID, toNodeID string, acks []string) (Job, error) {
	p, err := o.store.Placements.Get(ctx, placementID)
	if err != nil {
		return Job{}, err
	}
	if forgotten, err := o.pmForgotten(ctx, p.NodeID); err != nil {
		return Job{}, err
	} else if !forgotten {
		return Job{}, errs.Conflictf("%s is not on a forgotten node", p.Name)
	}
	pm, end, err := o.pmBegin(ctx, by, p, toNodeID, true)
	defer end()
	if err != nil {
		return Job{}, err
	}
	detail := fmt.Sprintf("%s: restore onto %s", p.Name, o.nodeName(ctx, toNodeID))
	if len(acks) > 0 {
		detail += "; acknowledged: " + strings.Join(acks, "; ")
	}
	o.pmAudit(ctx, by, auditPlacementMove, "placement", p.ID, detail)
	return o.pmRun(ctx, by, pm, end)
}

// pmRun starts the env moves of a repoint that are still to do and returns
// the first job. An env that cannot start ends the repoint failed; the ones
// already queued carry on, and Retry takes the rest. endQueue is pmQueueing's,
// taken before the row turned running.
func (o *Orchestrator) pmRun(ctx context.Context, by *Principal, pm store.PlacementMove, endQueue func()) (Job, error) {
	es, err := o.store.Environments.ListByPlacement(ctx, pm.PlacementID)
	if err != nil {
		return Job{}, err
	}
	var first Job
	var warn []error
	for _, e := range pmMovers(es, pm.ToNode) {
		if e.NodeID == "" {
			continue
		}
		j, err := o.pmStartEnv(ctx, by, pm, e, &warn)
		if err != nil {
			now := time.Now().UTC()
			_ = o.store.PlacementMoves.SetState(ctx, pm.ID, pmFailed, err.Error(), &now)
			return first, err
		}
		if first.ID == "" {
			first = j
		}
	}
	endQueue()
	if err := o.placementMoveSettle(ctx, pm.ID, nil); err != nil {
		return first, err
	}
	if len(warn) > 0 {
		cur, err := o.store.PlacementMoves.Get(ctx, pm.ID)
		if err == nil {
			err = o.store.PlacementMoves.SetState(ctx, pm.ID, cur.State, errors.Join(warn...).Error(), cur.FinishedAt)
		}
		if err != nil {
			slog.Warn("placement move: restore notes not kept", "move", pm.ID, "err", err)
		}
	}
	return first, nil
}

// pmStartEnv restores an env of a forgotten node, or begins and queues the
// live move of any other.
func (o *Orchestrator) pmStartEnv(ctx context.Context, by *Principal, pm store.PlacementMove, e store.Environment, warn *[]error) (Job, error) {
	if forgotten, err := o.pmForgotten(ctx, e.NodeID); err != nil {
		return Job{}, err
	} else if forgotten {
		return o.pmRestoreEnv(ctx, by, e, pm.ToNode, warn)
	}
	if err := o.erroringDiskGate(ctx, pm.ToNode); err != nil {
		return Job{}, err
	}
	if err := o.moveAccessGate(ctx, e.ID); err != nil { // before anything stops
		return Job{}, err
	}
	m, err := o.moveFlow().Begin(ctx, move.Request{EnvID: e.ID, From: e.NodeID, To: pm.ToNode, Live: true})
	if err != nil {
		return Job{}, err
	}
	m.PlacementMoveID = &pm.ID
	if err := o.store.Moves.Update(ctx, m); err != nil {
		return Job{}, err
	}
	return o.enqueueMove(ctx, m, by.User.ID, by.KeyID)
}

// pmRestoreEnv rehomes a lost env on toNode, then restores its volumes from
// their newest backups and deploys its tiles (restoreThenDeploy). Failures
// and volumes that start empty are collected in warn: the env is on its node
// by then.
func (o *Orchestrator) pmRestoreEnv(ctx context.Context, by *Principal, e store.Environment, toNode string, warn *[]error) (Job, error) {
	// before the node changes: a refusal must not leave an env rehomed and empty
	vs, err := o.store.Volumes.ListByScope(ctx, "env", e.ID)
	if err != nil {
		return Job{}, err
	}
	if err := o.noLiveMembers(ctx, vs); err != nil {
		return Job{}, err
	}
	if err := o.store.Environments.SetNode(ctx, e.ID, toNode); err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditEnvRestore, "env", e.ID, "to node "+o.nodeName(ctx, toNode))
	o.kickMesh()
	ts, err := o.tiles.List(ctx, e.ID)
	if err != nil {
		return Job{}, err
	}
	first, notes, err := o.restoreThenDeploy(ctx, e.ID, ts)
	if len(notes) > 0 {
		o.pmAudit(ctx, by, auditEnvRestore, "env", e.ID, "restore: "+strings.Join(notes, "; "))
	}
	for _, n := range notes {
		*warn = append(*warn, errors.New(n))
	}
	if err != nil {
		*warn = append(*warn, err)
	}
	return first, nil
}

// noLiveMembers refuses a restore of postgres volumes while a member of their
// instance may be alive: a second primary on restored data would fork it.
// Nothing is queued, deploys included, which would start the instance on an
// empty volume. A standby counts unless positively stopped.
func (o *Orchestrator) noLiveMembers(ctx context.Context, vs []store.Volume) error {
	for _, v := range vs {
		if v.InstanceID == nil || v.OrphanedAt != nil {
			continue
		}
		if r, ok, err := o.members.LiveReplica(ctx, *v.InstanceID); err != nil {
			return err
		} else if ok {
			return errs.Conflictf("instance has a standby that may be running on node %s: stop or remove it first", o.nodeName(ctx, r.NodeID))
		}
	}
	return nil
}

// restoreThenDeploy brings an env's lost volumes back from their newest
// finished backups and queues a deploy of each of ts, so no app starts on an
// empty volume. The runner starts jobs whose locks overlap in the order they
// were queued, so the queue order is the mechanism: the tar restores first,
// each holding every tile of ts; then the deploys, dependencies first, with
// an operated instance's dump restore queued right after the instance's own
// deploy (a dump loads into a running engine; the restore holds the
// instance's consumers, which deploy after it). Only a volume that holds no
// data is restored, so one that kept its data is never rolled back. notes
// name the volumes that start empty or were left alone; every deploy's job
// log opens with them.
func (o *Orchestrator) restoreThenDeploy(ctx context.Context, envID string, ts []store.Tile) (Job, []string, error) {
	return o.restoreSomeThenDeploy(ctx, envID, ts, nil)
}

// restoreSomeThenDeploy is restoreThenDeploy limited to the volumes only
// accepts (nil = all): a caller that holds just some of the env's tiles must
// not restore a volume whose mounters it did not hold.
func (o *Orchestrator) restoreSomeThenDeploy(ctx context.Context, envID string, ts []store.Tile, only func(store.Volume) bool) (Job, []string, error) {
	vs, err := o.store.Volumes.ListByScope(ctx, "env", envID)
	if err != nil {
		return Job{}, nil, err
	}
	if only != nil {
		vs = slices.DeleteFunc(vs, func(v store.Volume) bool { return !only(v) })
	}
	if err := o.noLiveMembers(ctx, vs); err != nil {
		return Job{}, nil, err
	}
	hold := make([]string, 0, len(ts))
	for _, t := range ts {
		hold = append(hold, t.ID)
	}
	type dump struct {
		run string
		v   store.Volume
	}
	dumps := map[string][]dump{} // instance tile id -> its dump restores
	var notes []string
	var errl []error
	for _, v := range vs {
		if v.OrphanedAt != nil {
			continue
		}
		if o.volumes.HoldsData(ctx, v) {
			notes = append(notes, v.Slug+" holds data (or its node did not answer); not restored from a backup")
			continue
		}
		newest, err := o.newestBackup(ctx, v.ID)
		if err != nil {
			return Job{}, notes, err
		}
		if newest == nil {
			notes = append(notes, "no backup for "+v.Slug+"; it starts empty")
			continue
		}
		if strings.HasSuffix(newest.ObjectKey, ".sql.gz.age") && v.InstanceID != nil {
			it, err := o.instanceTile(ctx, *v.InstanceID)
			if err != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, err))
				continue
			}
			dumps[it.ID] = append(dumps[it.ID], dump{newest.ID, v})
			continue
		}
		if err := o.pitrVolumeRestoreOK(ctx, newest.ID, v); err != nil {
			// the data comes back all the same; the archive starts over, as
			// the restored data writes WAL under names it already holds
			m, merr := o.operated.Get(ctx, *v.InstanceID)
			if !errors.Is(err, errs.ErrRefused) || merr != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, errors.Join(err, merr)))
				continue
			}
			if rerr := o.pitrReset(ctx, m); rerr != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, rerr))
				continue
			}
			notes = append(notes, v.Slug+": point-in-time recovery starts over from a new base backup")
		}
		// the pre-restore backup mounts it; made here, it carries stackr's label
		if _, err := o.volumes.Ensure(ctx, v); err != nil {
			errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, err))
			continue
		}
		if _, err := o.queueRestore(ctx, newest.ID, v, v, hold...); err != nil {
			errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, err))
		}
	}
	note := strings.Join(notes, "\n")
	var first Job
	for _, t := range deployOrder(ts) {
		j, err := o.deployNoted(ctx, t.ID, note)
		var down *NodeDownError
		switch {
		case errors.As(err, &down):
			slog.Warn("restore: deploy waits for the node", "tile", t.Slug, "node", down.Name)
		case err != nil:
			errl = append(errl, fmt.Errorf("deploy %s: %w", t.Slug, err))
		case first.ID == "":
			first = j
		}
		for _, d := range dumps[t.ID] {
			if _, err := o.queueRestore(ctx, d.run, d.v, d.v, hold...); err != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", d.v.Slug, err))
			}
		}
		delete(dumps, t.ID)
	}
	for _, ds := range dumps {
		for _, d := range ds {
			notes = append(notes, d.v.Slug+": its instance is not deployed, so its dump was not restored")
		}
	}
	return first, notes, errors.Join(errl...)
}

// newestBackup is the volume's newest finished backup run, nil when it has
// none. A pre-restore run is skipped: on a lost volume it is the empty one
// the restore itself took, not data.
func (o *Orchestrator) newestBackup(ctx context.Context, volumeID string) (*store.BackupRun, error) {
	runs, err := o.store.BackupRuns.ListByVolume(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	var newest *store.BackupRun
	for i, r := range runs {
		if r.Status == backup.Done && r.Trigger != backup.PreRestore && (newest == nil || r.CreatedAt.After(newest.CreatedAt)) {
			newest = &runs[i]
		}
	}
	return newest, nil
}

// pmDeployEnv queues a deploy of every tile of the env, dependencies first,
// and returns the first job. A node that is down is not an error: the env
// waits there.
func (o *Orchestrator) pmDeployEnv(ctx context.Context, envID string) (Job, error) {
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	var first Job
	var errl []error
	for _, t := range deployOrder(ts) {
		j, err := o.Deploy(ctx, t.ID)
		var down *NodeDownError
		switch {
		case errors.As(err, &down):
			slog.Warn("placement move: deploy waits for the node", "tile", t.Slug, "node", down.Name)
		case err != nil:
			errl = append(errl, fmt.Errorf("deploy %s: %w", t.Slug, err))
		case first.ID == "":
			first = j
		}
	}
	return first, errors.Join(errl...)
}

// placementMoveSettle ends a repoint when every env is on the target node
// (the placement takes the node), or marks it failed when rolled is an env
// move that rolled back.
func (o *Orchestrator) placementMoveSettle(ctx context.Context, pmID string, rolled *EnvMove) error {
	switched, err := o.placementMoveSettleLocked(ctx, pmID, rolled)
	if err != nil || !switched {
		return err
	}
	// ingress picks on the placement now resolve to its new node: push the
	// routes there now, not at the next sync (outside the lock: a push can wait)
	return o.sync.Sync(ctx)
}

// placementMoveSettleLocked is placementMoveSettle under placementMoveMu;
// switched is true when the placement took the target node.
func (o *Orchestrator) placementMoveSettleLocked(ctx context.Context, pmID string, rolled *EnvMove) (switched bool, err error) {
	placementMoveMu.Lock()
	defer placementMoveMu.Unlock()
	pm, err := o.store.PlacementMoves.Get(ctx, pmID)
	if err != nil || pm.State == pmDone {
		return false, err
	}
	es, err := o.store.Environments.ListByPlacement(ctx, pm.PlacementID)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	pending := slices.ContainsFunc(es, func(e store.Environment) bool {
		if e.NodeID == "" {
			return false
		}
		// an env held by a copy back is named on the target but is going home
		_, held, err := o.heldCopyBack(ctx, e.ID)
		if e.NodeID != pm.ToNode || held || err != nil {
			return true
		}
		// Start names the target before any tile starts: a move that has not
		// ended may still fall back to the old node; cleaning is leftovers only
		ms, err := o.store.Moves.ListByEnv(ctx, e.ID)
		return err != nil || slices.ContainsFunc(ms, func(m EnvMove) bool { return !moveEnded(m) && m.Phase != move.Cleaning })
	})
	switch {
	case !pending:
		if err := o.store.Placements.SetNode(ctx, pm.PlacementID, pm.ToNode); err != nil {
			return false, err
		}
		o.kickMesh()
		return true, o.store.PlacementMoves.SetState(ctx, pm.ID, pmDone, "", &now)
	case rolled != nil && rolled.Phase == move.RolledBack && pm.State == pmRunning:
		return false, o.store.PlacementMoves.SetState(ctx, pm.ID, pmFailed, rolled.Error, &now)
	case pm.State == pmRunning && pmQueued[pm.ID] == 0:
		if msg := o.pmLeftover(ctx, pm, es); msg != "" {
			return false, o.store.PlacementMoves.SetState(ctx, pm.ID, pmFailed, msg, &now)
		}
	}
	return false, nil
}

// pmLeftover: once no env of the placement has a move to wait for, an env still
// on the old node (it landed in the placement meanwhile) is what is left. The
// sentence is the repoint's failure, so Try again moves it.
func (o *Orchestrator) pmLeftover(ctx context.Context, pm store.PlacementMove, es []store.Environment) string {
	var left *store.Environment
	for i, e := range es {
		ms, err := o.store.Moves.ListByEnv(ctx, e.ID)
		if err != nil || slices.ContainsFunc(ms, func(m EnvMove) bool { return !moveEnded(m) }) {
			return "" // a move is still to end: it settles again
		}
		if e.NodeID == pm.FromNode && left == nil {
			left = &es[i]
		}
	}
	if left == nil {
		return ""
	}
	path, err := o.pmEnvPath(ctx, *left)
	if err != nil {
		return ""
	}
	_, path, _ = strings.Cut(path, "/") // stack/env
	return fmt.Sprintf("%s still runs on %s. Try again to move it.", path, o.pmNodeNames(ctx).label(pm.FromNode))
}

// healPlacementMoves settles the repoints a restart left running (v0.8.62
// left some with nothing to do).
func (o *Orchestrator) healPlacementMoves(ctx context.Context) {
	ps, err := o.store.Placements.List(ctx)
	if err != nil {
		slog.Warn("placement move: boot settle skipped", "err", err)
		return
	}
	for _, p := range ps {
		if pm, err := o.store.PlacementMoves.Latest(ctx, p.ID); err == nil && pm.State == pmRunning {
			if err := o.placementMoveSettle(ctx, pm.ID, nil); err != nil {
				slog.Warn("placement move: boot settle failed", "move", pm.ID, "err", err)
			}
		}
	}
}

// RetryPlacementMove (admin) moves the envs a failed repoint left behind.
func (o *Orchestrator) RetryPlacementMove(ctx context.Context, by *Principal, placement string) (Job, error) {
	if by == nil {
		return Job{}, errs.ErrRefused
	}
	p, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return Job{}, err
	}
	pm, err := o.store.PlacementMoves.Latest(ctx, p.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return Job{}, errs.Conflictf("%s has no move to retry", p.Name)
	}
	if err != nil {
		return Job{}, err
	}
	if pm.State != pmFailed {
		return Job{}, errs.Conflictf("the last move of %s is %s; nothing to retry", p.Name, pm.State)
	}
	es, err := o.store.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return Job{}, err
	}
	var ids []string
	for _, e := range pmMovers(es, pm.ToNode) {
		if e.NodeID != "" {
			ids = append(ids, e.ID)
		}
	}
	extra, err := o.pmOverrideNeeds(ctx, p.ID)
	if err != nil {
		return Job{}, err
	}
	cs, err := o.pmChecks(ctx, ids, pm.FromNode, pm.ToNode, extra, o.pmNodeNames(ctx), nil)
	if err != nil {
		return Job{}, err
	}
	if !pmOK(cs) {
		return Job{}, errs.Conflictf("the checks failed: %s", pmFailedChecks(cs))
	}
	end := pmQueueing(pm.ID) // before it reads running
	defer end()
	if err := o.store.PlacementMoves.SetState(ctx, pm.ID, pmRunning, "", nil); err != nil {
		return Job{}, err
	}
	pm.State = pmRunning
	return o.pmRun(ctx, by, pm, end)
}

// PlacementMove is the placement's latest move; nil = none.
func (o *Orchestrator) PlacementMove(ctx context.Context, placement string) (*PlacementMoveStatus, error) {
	p, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return nil, err
	}
	pm, err := o.store.PlacementMoves.Latest(ctx, p.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	nm := o.pmNodeNames(ctx)
	s := &PlacementMoveStatus{State: pm.State, From: nm.label(pm.FromNode), To: nm.label(pm.ToNode), Error: pm.Error}
	es, err := o.store.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.NodeID == "" {
			continue
		}
		s.All++
		if e.NodeID == pm.ToNode {
			s.Done++
		}
		ms, err := o.EnvMoveStatus(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		if ms == nil || ms.Move.PlacementMoveID == nil || *ms.Move.PlacementMoveID != pm.ID {
			// restored from backups, or not started: no move row of this repoint
			ms = &MoveStatus{Active: e.NodeID != pm.ToNode}
			ms.Path, _ = o.pmEnvPath(ctx, e)
		}
		s.Envs = append(s.Envs, *ms)
	}
	return s, nil
}

// ---- env pins (D4) ----

// pmPlacementNames labels nodes by the placements an org's owner may see.
func pmPlacementNames(fromID, fromName, toID, toName string) pmNames {
	return pmNames{label: func(id string) string {
		switch id {
		case fromID:
			return fromName
		case toID:
			return toName
		}
		return "another placement"
	}}
}

// PlanEnvPin is the move pinning an env to placement would cause; ""
// is the pin the env inherits. A pin that leaves the env on its node comes
// back with no Envs. Member-facing: it names placements, never nodes.
func (o *Orchestrator) PlanEnvPin(ctx context.Context, envID, placement string) (PlacementMovePlan, error) {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return PlacementMovePlan{}, err
	}
	var p store.Placement
	if placement == "" {
		p, err = o.resolveWith(ctx, envLikeOf(e), &scopeChange{Kind: ScopeEnv, ID: e.ID, SetPin: true})
	} else {
		p, err = o.store.Placements.GetByName(ctx, placement)
	}
	if err != nil {
		return PlacementMovePlan{}, err
	}
	if p.NodeID == "" {
		return PlacementMovePlan{}, errs.Conflictf("placement %s has no node yet", p.Name)
	}
	path, err := o.pmEnvPath(ctx, e)
	if err != nil {
		return PlacementMovePlan{}, err
	}
	fromName := "the current placement"
	if e.PlacementID != "" {
		if cur, err := o.store.Placements.Get(ctx, e.PlacementID); err == nil {
			fromName = cur.Name
		}
	}
	plan := PlacementMovePlan{Placement: path, From: fromName, To: p.Name, OK: true}
	if e.NodeID == p.NodeID {
		return plan, nil
	}
	if plan.Restore, err = o.pmForgotten(ctx, e.NodeID); err != nil {
		return plan, err
	}
	restoreNode := ""
	if plan.Restore {
		restoreNode = e.NodeID
	}
	sizes, err := o.pmSizes(ctx, []store.Environment{e}, restoreNode)
	if err != nil {
		return plan, err
	}
	l, err := o.pmLine(ctx, e, plan.Restore, sizes)
	if err != nil {
		return plan, err
	}
	if !plan.Restore && e.NodeID != "" && o.envEmpty(ctx, e.ID) { // nothing runs or is held: it takes the pin and node, no move, no confirm
		l.Tiles, l.Volumes, l.Bytes, l.Downtime = 0, 0, 0, "none, nothing runs on it"
	}
	plan.Envs = []MoveEnvLine{l}
	if plan.Warnings, err = o.pmHostWarnings(ctx, []string{e.ID}, p.Name); err != nil {
		return plan, err
	}
	nm := pmPlacementNames(e.NodeID, fromName, p.NodeID, p.Name)
	if plan.Checks, err = o.pmChecks(ctx, []string{e.ID}, e.NodeID, p.NodeID, Needs{}, nm, sizes); err != nil {
		return plan, err
	}
	plan.OK = pmOK(plan.Checks)
	plan.DNS, err = o.envMoveDNS(ctx, e.ID, p.NodeID)
	return plan, err
}

// envMoveDNS are the env's hosts whose ingress node changes when the env
// runs on node toNode.
func (o *Orchestrator) envMoveDNS(ctx context.Context, envID, toNode string) (DNSMove, error) {
	ts, err := o.store.Tiles.ListByEnv(ctx, envID)
	if err != nil {
		return DNSMove{}, err
	}
	to := map[string]string{}
	for _, t := range ts {
		if to[t.ID], err = o.ingressWith(ctx, t.ID, &ingressOver{envNode: toNode}); err != nil {
			return DNSMove{}, err
		}
	}
	return o.DNSForMove(ctx, to)
}

// MoveEnvToPlacement pins an env and moves it: confirm is the env slug. A
// pin that leaves the env on its node just records it. An env with no node
// is given the target's and deployed; one on a forgotten node is restored
// from backups; any other is moved live as a job.
func (o *Orchestrator) MoveEnvToPlacement(ctx context.Context, by *Principal, envID, placement, confirm string) (Job, error) {
	if by == nil {
		return Job{}, errs.ErrRefused
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	plan, err := o.PlanEnvPin(ctx, envID, placement)
	if err != nil {
		return Job{}, err
	}
	p, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return Job{}, err
	}
	if len(plan.Envs) == 0 {
		if err := o.promoteBusy(ctx, e.ID, false, false); err != nil { // a placement written beside an unfinished move would lie
			return Job{}, err
		}
		return Job{}, o.store.Environments.SetPlacement(ctx, e.ID, p.ID)
	}
	if e.NodeID != "" && !plan.Restore && o.envEmpty(ctx, e.ID) && o.promoteBusy(ctx, e.ID, true, true) == nil {
		// Nothing runs on it and no data is on it: it takes the placement and
		// node in one step, like a re-home, and nothing is started there.
		_, err := o.rehomeEnvBy(ctx, by, e.ID, promote.PlacementWrite{Refs: []string{placement}})
		return Job{}, err
	}
	if confirm != e.Slug && e.NodeID != "" { // an env waiting for a node moves nothing
		return Job{}, errs.Invalidf("confirm", "type %s to confirm the move", e.Slug)
	}
	if !plan.OK {
		return Job{}, errs.Conflictf("the checks failed: %s", pmFailedChecks(plan.Checks))
	}
	if e.NodeID != "" && !plan.Restore {
		if err := o.moveAccessGate(ctx, e.ID); err != nil { // before anything stops
			return Job{}, err
		}
	}
	if err := o.keepManaged(ctx, plan.DNS); err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditPlacementMove, "env", e.ID, fmt.Sprintf("pin %s: %s -> %s restore=%t", plan.Placement, plan.From, plan.To, plan.Restore))
	switch {
	case e.NodeID == "":
		if err := o.store.Environments.SetPlacement(ctx, e.ID, p.ID); err != nil {
			return Job{}, err
		}
		return o.pmEnvNodeSet(ctx, e.ID, p.NodeID)
	case plan.Restore:
		if err := o.store.Environments.SetPlacement(ctx, e.ID, p.ID); err != nil {
			return Job{}, err
		}
		var warn []error
		j, err := o.pmRestoreEnv(ctx, by, e, p.NodeID, &warn)
		return j, errors.Join(append([]error{err}, warn...)...)
	}
	if err := o.erroringDiskGate(ctx, p.NodeID); err != nil {
		return Job{}, err
	}
	m, err := o.moveFlow().Begin(ctx, move.Request{EnvID: e.ID, From: e.NodeID, To: p.NodeID, Live: true})
	if err != nil {
		return Job{}, err
	}
	if err := o.store.Environments.SetPlacement(ctx, e.ID, p.ID); err != nil {
		return Job{}, err
	}
	was := e.PlacementID // a rollback puts it back
	return o.enqueueMoveWas(ctx, m, by.User.ID, by.KeyID, &was)
}

// errMovesChanged is a confirmed move that is no longer the one the plan showed.
func errMovesChanged() error {
	return errs.Conflictf("What moves has changed. Look at the plan again.")
}

// confirmedMove is a live move of a filled env that passed every gate.
type confirmedMove struct {
	e    store.Environment
	p    store.Placement
	plan PlacementMovePlan
}

// gateConfirmedMove reads the rows of one listed move again and asks every
// gate a live move asks, writing nothing. The env, both nodes and both
// placements must still make the mark the plan showed.
func (o *Orchestrator) gateConfirmedMove(ctx context.Context, pm promote.PlanMove) (confirmedMove, error) {
	e, err := o.store.Environments.Get(ctx, pm.EnvID)
	if errors.Is(err, errs.ErrNotFound) {
		return confirmedMove{}, errMovesChanged()
	}
	if err != nil {
		return confirmedMove{}, err
	}
	p, err := o.store.Placements.Get(ctx, pm.ToID)
	if errors.Is(err, errs.ErrNotFound) {
		return confirmedMove{}, errMovesChanged()
	}
	if err != nil {
		return confirmedMove{}, err
	}
	plan, err := o.PlanEnvPin(ctx, e.ID, p.Name)
	if errors.Is(err, errs.ErrNotFound) {
		return confirmedMove{}, errMovesChanged()
	}
	if err != nil {
		return confirmedMove{}, err
	}
	if pm.Mark == "" || e.NodeID == "" || plan.Restore || len(plan.Envs) == 0 || plan.To != p.Name ||
		moveMark(e.ID, e.NodeID, p.NodeID, plan.From, p.Name) != pm.Mark || o.envEmpty(ctx, e.ID) {
		return confirmedMove{}, errMovesChanged()
	}
	if !plan.OK {
		return confirmedMove{}, errs.Conflictf("the checks failed: %s", pmFailedChecks(plan.Checks))
	}
	if err := o.moveAccessGate(ctx, e.ID); err != nil { // before anything stops
		return confirmedMove{}, err
	}
	if err := o.erroringDiskGate(ctx, p.NodeID); err != nil {
		return confirmedMove{}, err
	}
	return confirmedMove{e: e, p: p, plan: plan}, nil
}

// queueConfirmedMove queues the move gateConfirmedMove passed: the env, its
// node and the target are the ones confirmed, never a second plan by name.
func (o *Orchestrator) queueConfirmedMove(ctx context.Context, by *Principal, c confirmedMove) (Job, error) {
	if cur, err := o.store.Environments.Get(ctx, c.e.ID); err != nil {
		return Job{}, err
	} else if cur.NodeID != c.e.NodeID || cur.PlacementID != c.e.PlacementID {
		return Job{}, errMovesChanged()
	}
	if err := o.keepManaged(ctx, c.plan.DNS); err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditPlacementMove, "env", c.e.ID, fmt.Sprintf("pin %s: %s -> %s", c.plan.Placement, c.plan.From, c.plan.To))
	m, err := o.moveFlow().Begin(ctx, move.Request{EnvID: c.e.ID, From: c.e.NodeID, To: c.p.NodeID, Live: true})
	if err != nil {
		return Job{}, err
	}
	if err := o.store.Environments.SetPlacement(ctx, c.e.ID, c.p.ID); err != nil {
		return Job{}, err
	}
	was := c.e.PlacementID // a rollback puts it back
	return o.enqueueMoveWas(ctx, m, by.User.ID, by.KeyID, &was)
}

// ---- nodeless placements (D6) ----

// pmEnvNodeSet makes nodeID a waiting env's node and queues its deploys.
func (o *Orchestrator) pmEnvNodeSet(ctx context.Context, envID, nodeID string) (Job, error) {
	if err := o.store.Environments.SetNode(ctx, envID, nodeID); err != nil {
		return Job{}, err
	}
	o.kickMesh()
	return o.pmDeployEnv(ctx, envID)
}

// placementNodeSet gives a nodeless placement a node and deploys its waiting envs (D6).
func (o *Orchestrator) placementNodeSet(ctx context.Context, by *Principal, placementID, nodeID string) error {
	p, err := o.store.Placements.Get(ctx, placementID)
	if err != nil {
		return err
	}
	if p.NodeID != "" {
		return errs.Conflictf("%s already has a node; move it instead", p.Name)
	}
	n, err := o.store.Nodes.Get(ctx, nodeID)
	if err != nil {
		return err
	}
	if err := o.store.Placements.SetNode(ctx, p.ID, n.ID); err != nil {
		return err
	}
	o.pmAudit(ctx, by, auditPlacementNode, "placement", p.ID, p.Name+" on "+n.Name)
	o.kickMesh()
	if err := o.sync.Sync(ctx); err != nil { // ingress picks on it resolve to n now
		slog.Warn("placement node: route push", "placement", p.Name, "err", err)
	}
	es, err := o.store.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return err
	}
	var errl []error
	for _, e := range es {
		if e.NodeID != "" {
			continue
		}
		if _, err := o.pmEnvNodeSet(ctx, e.ID, n.ID); err != nil {
			errl = append(errl, err)
		}
	}
	o.kickMesh()
	return errors.Join(errl...)
}

func (o *Orchestrator) pmAudit(ctx context.Context, by *Principal, action, kind, id, detail string) {
	var actor, key string
	if by != nil {
		actor, key = by.User.ID, by.KeyID
	}
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		return audit(tx).Append(ctx, securitylog.Event{Action: action, ActorID: actor, KeyID: key, TargetKind: kind, TargetID: id, Detail: detail})
	})
	if err != nil {
		slog.Warn("placement move: audit row not written", "action", action, "target", id, "err", err)
	}
}
