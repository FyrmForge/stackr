package service

import (
	"context"
	"encoding/json"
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
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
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

// MoveEnvLine is one env a move takes along.
type MoveEnvLine struct {
	Path     string
	Volumes  int
	Tiles    int
	Bytes    int64  // -1 = unknown
	Downtime string // "about 20 s"
	Storage  string
	DNS      DNSMove
}

// PlacementMovePlan is the checks and impact of a move before it runs.
type PlacementMovePlan struct {
	Placement, From, To string // node names (admin) or placement names (env pin change)
	Restore             bool   // the source was forgotten: restore from backups
	Envs                []MoveEnvLine
	Checks              []planfile.Check
	OK                  bool
	review              repointReview
	Review              string
	backup              *plannedBackupMove
	revision            string
	// DNS is the hosts the move sends to another ingress node (not looked up;
	// see CheckDNS).
	DNS DNSMove
}

// PlacementMoveStatus is a running or finished repoint. Envs is every env
// of the placement, named by path, with its move when it has one.
type PlacementMoveStatus struct {
	State     string // running | failed | done
	From, To  string
	Done, All int
	Error     string
	Restore   bool // a rebuild from backups off a forgotten node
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

// pmDowntime is the heuristic shown in plans: 5 s plus 5 s per tile for a
// live move (it stops the env for the last sync and the start).
// ponytail: an estimate, not a measurement; weigh it by volume size if it misleads.
func pmDowntime(tiles int) string { return fmt.Sprintf("about %d s", 5+5*tiles) }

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

func hasAssignedMover(movers []store.Environment) bool {
	return slices.ContainsFunc(movers, func(e store.Environment) bool { return e.NodeID != "" })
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
	plan.review = repointReview{Placement: p.ID, From: p.NodeID, To: to.ID}
	for _, e := range es {
		plan.review.Envs = append(plan.review.Envs, e.ID)
	}
	slices.Sort(plan.review.Envs)
	slices.SortFunc(movers, func(a, b store.Environment) int { return strings.Compare(a.ID, b.ID) })
	restoreNode := ""
	if forgotten {
		restoreNode = p.NodeID
	}
	sizes, err := o.pmSizes(ctx, movers, restoreNode)
	if err != nil {
		return plan, err
	}
	ids := make([]string, 0, len(movers))
	for _, e := range movers {
		ids = append(ids, e.ID)
	}
	extra, err := o.pmOverrideNeeds(ctx, p.ID)
	if err != nil {
		return plan, err
	}
	plan.Checks, err = o.pmChecks(ctx, ids, p.NodeID, to.ID, extra, nm, sizes)
	if err != nil {
		return plan, err
	}
	live := p.NodeID != "" && !forgotten && hasAssignedMover(movers)
	// Live copies travel through backup storage, independently of mesh.
	if live {
		plan.Checks = slices.DeleteFunc(plan.Checks, func(c planfile.Check) bool { return c.Name == "mesh link" })
	}
	fits := pmOK(plan.Checks)
	for _, e := range movers {
		l, err := o.pmLine(ctx, e, forgotten && e.NodeID == p.NodeID, sizes)
		if err != nil {
			return plan, err
		}
		switch {
		case e.NodeID == "":
			// A waiting environment has no data on the source.
		case forgotten && e.NodeID != p.NodeID:
			plan.Checks = append(plan.Checks, planfile.Check{Name: l.Path, Detail: "A repoint cannot mix forgotten-node restores with live backup moves."})
		case live && fits:
			move, err := o.planRepointEnv(ctx, p, to.ID, e.ID, sizes)
			if err != nil {
				plan.Checks = append(plan.Checks, planfile.Check{Name: l.Path, Detail: err.Error()})
			} else {
				plan.review.Moves = append(plan.review.Moves, move)
				l.Storage, l.DNS, l.Downtime = o.moveStorageLabel(ctx, move), move.DNS, backupMoveDowntime
			}
		}
		plan.Envs = append(plan.Envs, l)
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
func (o *Orchestrator) MovePlacement(ctx context.Context, by *Principal, placement, toNode, confirm string, startEmpty bool, review ...string) (Job, error) {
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
	if len(plan.review.Moves) == 0 && len(review) > 0 && review[0] != "" {
		return Job{}, errs.Conflictf("The reviewed environments changed. Review the placement again.")
	}
	acks := pmAcks(plan.Checks)
	switch {
	case plan.OK:
	case acks == nil:
		return Job{}, errs.Conflictf("the checks failed: %s", pmFailedChecks(plan.Checks))
	case !startEmpty:
		return Job{}, errs.Invalidf("start_empty", "%s; acknowledge it to restore anyway", strings.Join(acks, "; "))
	}
	r := plan.review
	if r.From == "" {
		return Job{}, o.placementNodeSet(ctx, by, r.Placement, r.To)
	}
	if len(r.Moves) > 0 {
		if err := o.acceptRepoint(ctx, by, r, review); err != nil {
			return Job{}, err
		}
		return o.beginReviewedRepoint(ctx, by, plan)
	}
	if plan.Restore {
		return o.restorePlacement(ctx, by, r.Placement, r.To, acks)
	}
	p, err := o.store.Placements.Get(ctx, r.Placement)
	if err != nil {
		return Job{}, err
	}
	envs, err := o.store.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return Job{}, err
	}
	if p.NodeID != r.From || hasAssignedMover(pmMovers(envs, r.To)) {
		return Job{}, errs.Conflictf("The placement move changed. Review it again.")
	}
	pm, err := o.pmBegin(ctx, by, p, r.To, false)
	if err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditPlacementMove, "placement", p.ID, fmt.Sprintf("%s: %s -> %s", p.Name, plan.From, plan.To))
	return o.pmRun(ctx, by, pm)
}

func (o *Orchestrator) pmBegin(ctx context.Context, by *Principal, p store.Placement, toNode string, restore bool) (store.PlacementMove, error) {
	pm := store.PlacementMove{
		ID: uuid.NewString(), PlacementID: p.ID, FromNode: p.NodeID, ToNode: toNode, Restore: restore,
		State: pmRunning, By: by.User.ID, KeyID: by.KeyID, StartedAt: time.Now().UTC(),
	}
	return pm, o.store.Tx(ctx, func(tx store.Tx) error {
		if err := noConcurrentPlacementMove(ctx, tx.Tables, pm.ID, []string{p.ID}); err != nil {
			return err
		}
		return tx.PlacementMoves.Create(ctx, pm)
	})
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
	pm, err := o.pmBegin(ctx, by, p, toNodeID, true)
	if err != nil {
		return Job{}, err
	}
	detail := fmt.Sprintf("%s: restore onto %s", p.Name, o.nodeName(ctx, toNodeID))
	if len(acks) > 0 {
		detail += "; acknowledged: " + strings.Join(acks, "; ")
	}
	o.pmAudit(ctx, by, auditPlacementMove, "placement", p.ID, detail)
	return o.pmRun(ctx, by, pm)
}

// pmRun starts the env moves of a repoint that are still to do and returns
// the first job. An env that cannot start ends the repoint failed; the ones
// already queued carry on, and Retry takes the rest.
func (o *Orchestrator) pmRun(ctx context.Context, by *Principal, pm store.PlacementMove) (Job, error) {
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

// pmStartEnv restores an environment of a forgotten node. A planned move of
// an available environment requires an explicit backup move review.
func (o *Orchestrator) pmStartEnv(ctx context.Context, by *Principal, pm store.PlacementMove, e store.Environment, warn *[]error) (Job, error) {
	if forgotten, err := o.pmForgotten(ctx, e.NodeID); err != nil {
		return Job{}, err
	} else if forgotten {
		return o.pmRestoreEnv(ctx, by, e, pm.ToNode, warn)
	}
	return Job{}, errs.Conflictf("Review this environment's backup move before moving it.")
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
	if err := o.store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.Volumes.PinKept(ctx, e.ID, e.NodeID); err != nil {
			return err
		}
		if err := tx.Environments.SetNode(ctx, e.ID, toNode); err != nil {
			return err
		}
		// the new server holds none of the data yet: a live volume with no record waits
		live, err := tx.Volumes.ListByScope(ctx, "env", e.ID)
		if err != nil {
			return err
		}
		for _, v := range live {
			_, has, err := getVolVerdict(ctx, tx.Settings, v.ID)
			if err != nil {
				return err
			}
			if has || v.OrphanedAt != nil {
				continue
			}
			if _, err := setVolVerdict(ctx, tx.Settings, v.ID, volVerdict{State: volWaiting}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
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
	var notes, why []string      // why: what stops every deploy of the env
	var errl, readErr []error
	var queued []string // restore jobs queued so far: a deploy waits for them
	for _, v := range vs {
		if v.OrphanedAt != nil {
			continue
		}
		c, err := o.volumes.ReadContents(ctx, v)
		if c == volume.ContentsUnknown {
			why = append(why, "Could not read "+v.Slug+".")
			readErr = append(readErr, fmt.Errorf("read %s: %w", v.Slug, err))
			continue
		}
		rec, has, err := getVolVerdict(ctx, o.store.Settings, v.ID)
		if err != nil {
			return Job{}, notes, err
		}
		if c == volume.ContentsData {
			// a restore that failed part way leaves data too
			rs, err := o.jobRows.Restores(ctx, v.ID)
			if err != nil {
				return Job{}, notes, err
			}
			if len(rs) > 0 || has && rec.State != volWaiting { // running, or left half written
				why = append(why, "The last restore of "+v.Slug+" did not finish.")
				readErr = append(readErr, errs.Refusedf("the last restore of %s did not finish", v.Slug))
				continue
			}
			if !rec.Dump {
				if err := clearVolVerdict(ctx, o.store.Settings, v.ID); err != nil {
					return Job{}, notes, err
				}
				notes = append(notes, v.Slug+" holds data; not restored from a backup")
				continue
			}
			// waiting with a dump: the engine started and its dump never came
		}
		// empty here: what was half written is not on it
		if err := o.wipedRestores(ctx, v.ID); err != nil {
			return Job{}, notes, err
		}
		newest, err := o.newestBackup(ctx, v.ID)
		if errors.Is(err, errOnlyHalfBackups) {
			why = append(why, "Every backup of "+v.Slug+" was taken while it was half restored.")
			readErr = append(readErr, err)
			if !has {
				if err := volWaits(ctx, o.store.Settings, v.ID, false); err != nil {
					return Job{}, notes, err
				}
			}
			continue
		}
		if err != nil {
			return Job{}, notes, err
		}
		if newest == nil {
			notes = append(notes, "no backup for "+v.Slug+"; it starts empty")
			if err := clearVolVerdict(ctx, o.store.Settings, v.ID); err != nil {
				return Job{}, notes, err
			}
			continue
		}
		if strings.HasSuffix(newest.ObjectKey, ".sql.gz.age") && v.InstanceID != nil {
			it, err := o.instanceTile(ctx, *v.InstanceID)
			if err != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, err))
				why = append(why, notQueued(v.Slug))
				continue
			}
			if err := volWaits(ctx, o.store.Settings, v.ID, true); err != nil {
				return Job{}, notes, err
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
				why = append(why, notQueued(v.Slug))
				continue
			}
			if rerr := o.pitrReset(ctx, m); rerr != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, rerr))
				why = append(why, notQueued(v.Slug))
				continue
			}
			notes = append(notes, v.Slug+": point-in-time recovery starts over from a new base backup")
		}
		// the pre-restore backup mounts it; made here, it carries stackr's label
		if _, err := o.volumes.Ensure(ctx, v); err != nil {
			errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, err))
			why = append(why, notQueued(v.Slug))
			continue
		}
		if err := volWaits(ctx, o.store.Settings, v.ID, false); err != nil {
			return Job{}, notes, err
		}
		j, err := o.queueRestore(ctx, newest.ID, v, v, hold...)
		if err != nil {
			errl = append(errl, fmt.Errorf("restore %s: %w", v.Slug, err))
			why = append(why, notQueued(v.Slug))
			continue
		}
		queued = append(queued, j.ID)
	}
	if len(why) > 0 {
		// no deploy of the env is queued
		o.rebuildProblem(ctx, envID, ts, why)
		return Job{}, notes, errors.Join(append(readErr, errl...)...)
	}
	note := strings.Join(notes, "\n")
	var first Job
	order := deployOrder(ts)
	for i, t := range order {
		j, err := o.deployAfter(ctx, t.ID, note, slices.Clone(queued))
		var down *NodeDownError
		switch {
		case errors.As(err, &down):
			slog.Warn("restore: deploy waits for the node", "tile", t.Slug, "node", down.Name)
		case err != nil:
			errl = append(errl, fmt.Errorf("deploy %s: %w", t.Slug, err))
		case first.ID == "":
			first = j
		}
		var lost []string
		for _, d := range dumps[t.ID] {
			dj, err := o.queueRestore(ctx, d.run, d.v, d.v, hold...)
			if err != nil {
				errl = append(errl, fmt.Errorf("restore %s: %w", d.v.Slug, err))
				lost = append(lost, notQueued(d.v.Slug))
				continue
			}
			queued = append(queued, dj.ID)
		}
		delete(dumps, t.ID)
		if len(lost) > 0 {
			// a later deploy would not know to wait for this dump
			o.rebuildProblem(ctx, envID, order[i+1:], lost)
			break
		}
	}
	for _, ds := range dumps {
		for _, d := range ds {
			notes = append(notes, d.v.Slug+": its instance is not deployed, so its dump was not restored")
		}
	}
	return first, notes, errors.Join(errl...)
}

// volWaits sets the volume's record to waiting. One that already says so is
// left alone, so its rev stays.
func volWaits(ctx context.Context, s store.SettingStore, volID string, dump bool) error {
	r, _, err := getVolVerdict(ctx, s, volID)
	if err != nil || r.State == volWaiting && r.Dump == dump {
		return err
	}
	_, err = setVolVerdict(ctx, s, volID, volVerdict{State: volWaiting, Dump: dump})
	return err
}

// rebuildProblem says where, which apps were not started and why. The
// problem is dismissed by hand, like the other ones.
func (o *Orchestrator) rebuildProblem(ctx context.Context, envID string, ts []store.Tile, why []string) {
	apps := make([]string, 0, len(ts))
	for _, t := range ts {
		apps = append(apps, t.Slug)
	}
	msg := "In " + o.scopePath(ctx, ScopeEnv, envID)
	if len(apps) > 0 {
		msg = "Not started in " + o.scopePath(ctx, ScopeEnv, envID) + ": " + strings.Join(apps, ", ")
	}
	o.rebuildFailed(ctx, envID, msg+". "+strings.Join(why, " ")+" Restore the volumes, then deploy.")
}

func notQueued(volume string) string { return "The restore of " + volume + " could not be queued." }

// rebuildFailed opens the env's problem anew, in one write: a dismissed one
// must not hide the next failure.
func (o *Orchestrator) rebuildFailed(ctx context.Context, envID, msg string) {
	o.updateProblem(ctx, "alert.rebuildfailed."+envID, SevWarning, msg, func(r *problemRow) {
		r.Since, r.Dismissed, r.DismissedAt = time.Now().UTC(), false, time.Time{}
	})
}

// auditEnvRestoreFailed is the row a refused deploy leaves when its restore failed.
const auditEnvRestoreFailed = "env.restore.failed"

// restoresRefused stops a deploy whose restore jobs did not all end done. The
// app is not started on the empty volume: the problem and the security log name
// the app and the volumes. A write that fails is logged and does not start it.
func (o *Orchestrator) restoresRefused(ctx context.Context, tileID string, restores []string) error {
	vols, said := o.notRestored(ctx, restores)
	if len(vols) == 0 {
		return nil
	}
	app := tileID
	if t, err := o.tiles.Get(ctx, tileID); err == nil {
		app = t.Slug
	}
	envID := o.tileEnvID(ctx, tileID)
	why := strings.Join(said, " ") + " Restore the " + map[bool]string{true: "volume", false: "volumes"}[len(vols) == 1] + ", then deploy."
	o.rebuildFailed(ctx, envID, fmt.Sprintf("%s in %s was not started. %s", app, o.scopePath(ctx, ScopeEnv, envID), why))
	_ = o.noted(ctx, nil, auditEnvRestoreFailed, "env", envID, "restore failed: "+strings.Join(vols, ", ")+"; "+app+" not started")
	return errs.Refusedf("%s was not started. %s", app, why)
}

// notRestored is each of the restore jobs that did not end done: its volume,
// and one sentence with what became of it.
func (o *Orchestrator) notRestored(ctx context.Context, restores []string) (vols, said []string) {
	for _, id := range restores {
		j, err := o.jobs.Get(ctx, id)
		if err == nil && j.State == job.Done {
			continue
		}
		vol, what := "a volume", "did not finish"
		if err == nil && o.restoredSince(ctx, j) {
			continue
		}
		if err == nil {
			switch j.State {
			case job.Failed:
				what = "failed"
			case job.Superseded:
				what = "was replaced by a newer job"
			case job.Cancelled:
				what = "was cancelled"
			}
			var rj restoreJob
			if json.Unmarshal([]byte(j.Payload), &rj) == nil {
				if v, verr := o.volumes.Get(ctx, rj.TargetVolumeID); verr == nil {
					vol = v.Slug
				}
			}
		}
		vols = append(vols, vol)
		said = append(said, "The restore of "+vol+" "+what+".")
	}
	return vols, said
}

// restoredSince says the newest restore of the volume j was to restore ended
// done with good data: it may have replaced j.
func (o *Orchestrator) restoredSince(ctx context.Context, j store.Job) bool {
	var p restoreJob
	if json.Unmarshal([]byte(j.Payload), &p) != nil {
		return false
	}
	js, err := o.jobRows.History(ctx, []string{"volume:" + p.TargetVolumeID}, 20)
	i := slices.IndexFunc(js, func(n store.Job) bool { return n.Kind == string(kindRestore) })
	return err == nil && i >= 0 && js[i].State == job.Done && !job.HalfWritten(js[i])
}

var errOnlyHalfBackups = errs.Refusedf("every backup was taken while the volume was half restored")

// newestBackup is the volume's newest finished backup run, nil when it has
// none. A pre-restore run is skipped: on a lost volume it is the empty one
// the restore itself took, not data. So is one taken while the volume was half
// restored; with none but those the error is errOnlyHalfBackups.
func (o *Orchestrator) newestBackup(ctx context.Context, volumeID string) (*store.BackupRun, error) {
	runs, err := o.store.BackupRuns.ListByVolume(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	var newest *store.BackupRun
	bad := false
	for i, r := range runs {
		if r.Status == backup.Done && r.Trigger != backup.PreRestore && (newest == nil || r.CreatedAt.After(newest.CreatedAt)) {
			half, err := o.jobRows.HalfWrittenAt(ctx, volumeID, r.CreatedAt)
			if err != nil {
				return nil, err
			}
			marked, err := isBadBackup(ctx, o.store.Settings, r.ID)
			if err != nil {
				return nil, err
			}
			half = half || marked
			if bad = bad || half; !half {
				newest = &runs[i]
			}
		}
	}
	if newest == nil && bad {
		return nil, errOnlyHalfBackups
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
	pending := slices.ContainsFunc(es, func(e store.Environment) bool { return e.NodeID != "" && e.NodeID != pm.ToNode })
	switch {
	case !pending:
		if err := o.store.Placements.SetNode(ctx, pm.PlacementID, pm.ToNode); err != nil {
			return false, err
		}
		o.kickMesh()
		return true, o.store.PlacementMoves.SetState(ctx, pm.ID, pmDone, "", &now)
	case rolled != nil && rolled.Phase == move.RolledBack && pm.State == pmRunning:
		return false, o.store.PlacementMoves.SetState(ctx, pm.ID, pmFailed, rolled.Error, &now)
	}
	return false, nil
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
	if pm.Review != "" {
		if !by.Access.Admin || !o.adminActor(ctx, by.User.ID, by.KeyID) {
			return Job{}, errs.ErrRefused
		}
		return o.dispatchReviewedRepoint(ctx, pm.ID, true)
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
	if err := o.store.PlacementMoves.SetState(ctx, pm.ID, pmRunning, "", nil); err != nil {
		return Job{}, err
	}
	pm.State = pmRunning
	return o.pmRun(ctx, by, pm)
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
	s := &PlacementMoveStatus{State: pm.State, From: nm.label(pm.FromNode), To: nm.label(pm.ToNode), Error: pm.Error, Restore: pm.Restore}
	es, err := o.store.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	var reviewed repointReview
	if pm.Review != "" {
		if err := json.Unmarshal([]byte(pm.Review), &reviewed); err != nil {
			return nil, err
		}
	}
	for _, e := range es {
		if e.NodeID == "" || pm.Review != "" && !slices.Contains(reviewed.Envs, e.ID) {
			continue
		}
		s.All++
		child, err := latestRepointChild(ctx, o.store.Moves, pm.ID, e.ID)
		if err != nil {
			return nil, err
		}
		expectsChild := slices.ContainsFunc(reviewed.Moves, func(p plannedBackupMove) bool { return p.EnvID == e.ID })
		if e.NodeID == pm.ToNode && (child.Phase == move.Done || child.ID == "" && !expectsChild) {
			s.Done++
		}
		if child.ID == "" {
			path, _ := o.pmEnvPath(ctx, e)
			s.Envs = append(s.Envs, MoveStatus{Path: path, Active: expectsChild || e.NodeID != pm.ToNode})
			continue
		}
		ms, err := o.envMoveStatus(ctx, child)
		if err != nil {
			return nil, err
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
func (o *Orchestrator) ReviewEnvPin(ctx context.Context, by *Principal, envID, placement string) (PlacementMovePlan, error) {
	if placement != "" {
		_, og, err := o.chain(ctx, ScopeEnv, envID)
		if err != nil {
			return PlacementMovePlan{}, err
		}
		if _, err := o.offers(ctx, by, og.ID, placement); err != nil {
			return PlacementMovePlan{}, err
		}
	}
	plan, err := o.planEnvPin(ctx, envID, placement, false)
	if err == nil && plan.backup != nil {
		if placement == "" {
			plan.OK = false
			plan.Checks = append(plan.Checks, planfile.Check{Name: "backup move", Detail: "Choose an explicit placement to review this backup move."})
		} else if by != nil {
			plan.Review = o.backupMoveRevision(*plan.backup, by.User.ID, by.KeyID)
		}
	}
	return plan, err
}

func (o *Orchestrator) PlanEnvPin(ctx context.Context, envID, placement string) (PlacementMovePlan, error) {
	return o.planEnvPin(ctx, envID, placement, true)
}

func (o *Orchestrator) planEnvPin(ctx context.Context, envID, placement string, scopePin bool) (PlacementMovePlan, error) {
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
	if o.firstPlacementEmpty(ctx, e) {
		return plan, nil
	}
	if plan.Restore, err = o.pmForgotten(ctx, e.NodeID); err != nil {
		return plan, err
	}
	if !plan.Restore && e.NodeID != "" {
		st, err := o.store.Stacks.Get(ctx, e.StackID)
		if err != nil {
			return plan, err
		}
		move, err := o.planBackupMoveTo(ctx, e, st, p, BackupEnvMoveReview{KeepDNS: keepsDNS(ctx), Pin: !scopePin && placement != "", scopePin: scopePin}, "")
		l, lineErr := o.pmLine(ctx, e, false, nil)
		if lineErr != nil {
			return plan, lineErr
		}
		plan.Envs = []MoveEnvLine{l}
		if err != nil {
			plan.Checks = []planfile.Check{{Name: "backup move", Detail: err.Error()}}
			plan.OK = false
			return plan, nil
		}
		plan.Envs[0].Storage, plan.Envs[0].Downtime = o.moveStorageLabel(ctx, move), backupMoveDowntime
		plan.DNS, plan.Envs[0].DNS = move.DNS, move.DNS
		plan.backup, plan.revision = &move, o.backupMoveRevision(move, "", "")
		return plan, nil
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
	plan.Envs = []MoveEnvLine{l}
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
	return o.envMoveDNSWith(ctx, envID, toNode, "", false)
}

func (o *Orchestrator) envMoveDNSWith(ctx context.Context, envID, toNode, placementID string, repoint bool) (DNSMove, error) {
	over := &ingressOver{envNode: toNode}
	if repoint {
		over.repoint = placementID
	}
	ts, err := o.store.Tiles.ListByEnv(ctx, envID)
	if err != nil {
		return DNSMove{}, err
	}
	to := map[string]string{}
	for _, t := range ts {
		if to[t.ID], err = o.ingressWith(ctx, t.ID, over); err != nil {
			return DNSMove{}, err
		}
	}
	return o.DNSForMove(ctx, to)
}

// MoveEnvToPlacement pins an env and moves it: confirm is the env slug. A
// pin that leaves the env on its node just records it. An env with no node
// is given the target's and deployed; one on a forgotten node is restored
// from backups. A move from an available node needs a reviewed backup plan.
func (o *Orchestrator) MoveEnvToPlacement(ctx context.Context, by *Principal, envID, placement, confirm string) (Job, error) {
	if by == nil {
		return Job{}, errs.ErrRefused
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return Job{}, err
	}
	p, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return Job{}, err
	}
	if e.NodeID != p.NodeID && p.NodeID != "" && o.firstPlacementEmpty(ctx, e) {
		_, err := o.pinEnv(ctx, by, envID, p, false, confirm)
		return Job{}, err
	}
	if e.NodeID != "" && p.NodeID != "" && e.NodeID != p.NodeID {
		if confirm != e.Slug {
			return Job{}, errs.Invalidf("confirm", "type %s to confirm the move", e.Slug)
		}
		forgotten, err := o.pmForgotten(ctx, e.NodeID)
		if err != nil {
			return Job{}, err
		}
		if !forgotten {
			return Job{}, &BackupEnvMoveNeeded{Placement: p.Name}
		}
	}
	plan, err := o.PlanEnvPin(ctx, envID, placement)
	if err != nil {
		return Job{}, err
	}
	if len(plan.Envs) == 0 {
		return Job{}, o.store.Environments.SetPlacement(ctx, e.ID, p.ID)
	}
	if confirm != e.Slug {
		return Job{}, errs.Invalidf("confirm", "type %s to confirm the move", e.Slug)
	}
	if !plan.OK {
		return Job{}, errs.Conflictf("the checks failed: %s", pmFailedChecks(plan.Checks))
	}
	if e.NodeID != "" && !plan.Restore {
		return Job{}, errs.Conflictf("Review this environment's backup move before moving it.")
	}
	if err := o.keepManaged(ctx, plan.DNS); err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditPlacementMove, "env", e.ID, fmt.Sprintf("pin %s: %s -> %s restore=%t", plan.Placement, plan.From, plan.To, plan.Restore))
	if err := o.store.Environments.SetPlacement(ctx, e.ID, p.ID); err != nil {
		return Job{}, err
	}
	if e.NodeID == "" {
		return o.pmEnvNodeSet(ctx, e.ID, p.NodeID)
	}
	var warn []error
	j, err := o.pmRestoreEnv(ctx, by, e, p.NodeID, &warn)
	return j, errors.Join(append([]error{err}, warn...)...)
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
