package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/imgcopy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/regfront"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Moving an env between nodes: flow/move does the phases, this file gives it
// its hands. Flows may not call flows, so deploy is reached through moveEnv,
// built here from the leaves and the orchestrator's own deploy and proxy sync.

// EnvMove is a row of env_moves.
type EnvMove = store.EnvMove

type moveJob struct {
	MoveID  string `json:"move_id"`
	EnvID   string `json:"env_id"`
	OrgID   string `json:"org_id,omitempty"`
	StackID string `json:"stack_id,omitempty"`
	By      string `json:"by,omitempty"`
	KeyID   string `json:"key_id,omitempty"`
}

// moveFlow is the flow wired to this orchestrator; it holds no state of its
// own (the rows are the state), so it is cheap to build per call.
func (o *Orchestrator) moveFlow() *move.Flow {
	return &move.Flow{Moves: o.store.Moves, Nodes: moveNodes{o}, Env: moveEnv{o}, EnsureRsync: o.helperReady}
}

// rsyncDockerfile is the live-move helper. The controller builds it once
// (its own internet only) and pushes it to the cluster registry; nodes pull
// it loaded from there. The label is how uninstall --purge finds it.
const rsyncDockerfile = "FROM alpine:3\nLABEL stackr.image=rsync\nRUN apk add --no-cache rsync\n"

// rsyncSteps puts move.RsyncImage in the registry: there already = done,
// else push the controller's local copy, building it first if missing.
type rsyncSteps struct {
	inRegistry func(context.Context) (bool, error)
	local      func(context.Context) bool
	build      func(context.Context) error
	push       func(context.Context) error
}

func (s rsyncSteps) ensure(ctx context.Context) error {
	if ok, err := s.inRegistry(ctx); err != nil || ok {
		return err
	}
	if !s.local(ctx) {
		if err := s.build(ctx); err != nil {
			return fmt.Errorf("build: %w", err)
		}
	}
	return s.push(ctx)
}

func (o *Orchestrator) rsyncSteps() rsyncSteps {
	ref := move.RsyncImage
	repo, tag, _ := strings.Cut(strings.TrimPrefix(ref, "localhost:"+installspec.RegistryPort+"/"), ":")
	return rsyncSteps{
		inRegistry: func(ctx context.Context) (bool, error) {
			dg, err := o.regs.Resolve(ctx, repo, tag)
			if err != nil {
				return false, fmt.Errorf("registry: %w", err)
			}
			return dg != "", nil
		},
		local: func(ctx context.Context) bool {
			ctx, err := o.withController(ctx)
			if err != nil {
				return false
			}
			_, err = o.docker.LocalDigest(ctx, ref)
			return err == nil
		},
		build: func(ctx context.Context) error {
			dir, err := os.MkdirTemp(o.cfg.DataDir, "rsync-build-")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(dir) }()
			df := filepath.Join(dir, "Dockerfile")
			if err := os.WriteFile(df, []byte(rsyncDockerfile), 0o644); err != nil {
				return err
			}
			ctx, err = o.withController(ctx)
			if err != nil {
				return err
			}
			_, err = o.images.Build(ctx, image.System, dir, df, ref, nil, io.Discard)
			return err
		},
		push: func(ctx context.Context) error {
			leave, err := o.regs.Hold(ctx)
			if err != nil {
				return err
			}
			defer leave()
			cctx, err := o.withController(ctx)
			if err != nil {
				return err
			}
			if _, err := o.pushLocal(cctx, ref); err != nil {
				return err
			}
			// the push went past the front, so write the system row here
			o.registryPushed(ctx, regfront.Pushed{Repo: repo, Reference: tag, Kind: regfront.KindNode})
			return nil
		},
	}
}

// pushLocal copies a localhost:5000/<repo>:<tag> image from the Docker of
// ctx's node into the cluster registry over the registry's socket: the
// node's Docker saves it (a worker's over its link), the controller writes
// it. No node ever writes to the registry itself. The caller holds the gate
// (Hold). Returns what the registry now holds.
func (o *Orchestrator) pushLocal(ctx context.Context, ref string) (imgcopy.Result, error) {
	// One at a time: each sizes its cap from the disk free now.
	// ponytail: serial pushes; a shared byte budget if builds queue on it.
	pushMu.Lock()
	defer pushMu.Unlock()
	t, err := name.NewTag(ref, name.Insecure)
	if err != nil {
		return imgcopy.Result{}, err
	}
	f, err := os.CreateTemp(o.cfg.DataDir, "push-*.tar")
	if err != nil {
		return imgcopy.Result{}, err
	}
	path := f.Name()
	defer func() { _ = os.Remove(path) }()
	// Into a file: the tarball reader opens it once per layer. At most half
	// the controller's free disk: the registry's copy needs the rest, and a
	// tenant's build must not fill the disk the cluster runs on.
	var w io.Writer = f
	if free, _ := o.dataDirDisk(); free > 0 {
		w = &capped{w: f, left: int64(free / 2)} //nolint:gosec // a disk size, never near the limit
	}
	err = o.docker.Save(ctx, ref, w)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return imgcopy.Result{}, err
	}
	img, err := tarball.ImageFromPath(path, &t)
	if err != nil {
		return imgcopy.Result{}, fmt.Errorf("read %s: %w", ref, err)
	}
	dg, err := o.regs.Write(ctx, t.RepositoryStr(), t.TagStr(), img)
	if err != nil {
		return imgcopy.Result{}, fmt.Errorf("push %s: %w", ref, err)
	}
	res := imgcopy.Result{Digest: dg}
	if cf, err := img.ConfigFile(); err == nil {
		res.Platforms = []string{cf.Architecture}
	}
	if m, err := img.Manifest(); err == nil {
		res.Size = m.Config.Size
		for _, l := range m.Layers {
			res.Size += l.Size
		}
	}
	return res, nil
}

// enqueueMove locks the env and every tile it has, like a promote.
func (o *Orchestrator) enqueueMove(ctx context.Context, m EnvMove, by, keyID string) (Job, error) {
	if m.Format == store.EnvMoveBackup {
		return Job{}, jobs.ErrPauseChanged
	}
	ts, err := o.tiles.List(ctx, m.EnvID)
	if err != nil {
		return Job{}, err
	}
	return o.enqueue(ctx, kindMoveEnv, moveJob{MoveID: m.ID, EnvID: m.EnvID, By: by, KeyID: keyID}, moveLocks(m, ts)...)
}

// moveLocks is a move's job locks: its env and tiles, and for a live move
// the target node, whose rsync helpers publish fixed host ports
// (move.RsyncPort up), so two live moves onto one node run one at a time.
func moveLocks(m EnvMove, ts []Tile) []string {
	lock := []string{"env:" + m.EnvID}
	for _, t := range ts {
		lock = append(lock, t.ID)
	}
	if m.Live {
		lock = append(lock, "rsync-target:"+m.ToNode)
	}
	return lock
}

// An unrelated legacy failure must not strand a reviewed batch at startup.
func (o *Orchestrator) resumeMoves(ctx context.Context) error {
	return errors.Join(o.resumeLegacyMoves(ctx), o.resumeReviewedRepoints(ctx))
}

// resumeLegacyMoves closes every unfinished format 1 row at boot. Old rows
// are never resumed; one that fails to close does not stop the others.
func (o *Orchestrator) resumeLegacyMoves(ctx context.Context) error {
	ms, err := o.moveFlow().Unfinished(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, m := range ms {
		if m.Format != store.EnvMoveLegacy {
			continue
		}
		if err := o.closeLegacyMove(ctx, m.ID); err != nil {
			failed = append(failed, fmt.Errorf("close move %s: %w", m.ID, err))
		}
	}
	return errors.Join(failed...)
}

// legacyMoveMu keeps a boot pass and a queued job from closing one row twice.
var legacyMoveMu sync.Mutex

// legacyMoveText is a closed row's error. The phase is the one the row kept.
const legacyMoveText = "Left unfinished by an older version at phase %s. Not resumed."

// closeLegacyMove ends an old format 1 row without running it. A finished row
// is left alone. Order: problem, parent, then the row. A crash before the row
// is written leaves it open, so the next boot repeats every step.
func (o *Orchestrator) closeLegacyMove(ctx context.Context, id string) error {
	legacyMoveMu.Lock()
	defer legacyMoveMu.Unlock()
	m, err := o.store.Moves.Get(ctx, id)
	if err != nil {
		return err
	}
	if m.Format != store.EnvMoveLegacy || m.FinishedAt != nil || m.Phase == move.Done || m.Phase == move.RolledBack {
		return nil
	}
	text := fmt.Sprintf(legacyMoveText, m.Phase)
	o.openProblem(ctx, "legacymove."+m.ID, SevWarning, o.legacyMoveProblem(ctx, m))
	if m.PlacementMoveID != nil {
		// The stored row keeps its phase; the copy only tells the placement why it failed.
		failed := m
		failed.Phase, failed.Error = move.RolledBack, text
		if err := o.placementMoveSettle(ctx, *m.PlacementMoveID, &failed); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	m.FinishedAt, m.Error = &now, text
	return o.store.Moves.Update(ctx, m)
}

// legacyMoveProblem words an old row for the admin: the env, the server it is
// on now and the phase. The stop is named only when the phase shows it.
func (o *Orchestrator) legacyMoveProblem(ctx context.Context, m EnvMove) string {
	label := o.envLabel(ctx, m.EnvID)
	if label == "" {
		label = m.EnvID
	}
	nodeID := m.FromNode
	if e, err := o.store.Environments.Get(ctx, m.EnvID); err == nil {
		nodeID = e.NodeID
	}
	msg := fmt.Sprintf("A move of %s on %s was left at phase %s by an older version and was not resumed.", label, o.nodeName(ctx, nodeID), m.Phase)
	switch {
	case stoppedByMove(m):
		msg += " The app was stopped by the move. Start it from its page."
	case m.Phase == move.Stopping || m.Phase == move.Starting:
		msg += " Check that the app is running."
	}
	return msg
}

// stoppedByMove is true only where the phase shows the app stopped on its
// source and not yet started on the target: cold after the copy starts,
// live after the final pass. Stopping and Starting leave the state open.
func stoppedByMove(m EnvMove) bool {
	return m.Phase == move.Copying && !m.Live || m.Phase == move.Final && m.Live
}

// runMove is the "move-env" job. A live move admits the source node to the
// target's rsync ports for as long as it runs.
func (o *Orchestrator) runMove(ctx context.Context, r *jobs.Run, p moveJob) error {
	ctx, err := o.withController(ctx)
	if err != nil {
		return err
	}
	f := o.moveFlow()
	m, err := o.store.Moves.Get(ctx, p.MoveID)
	if err != nil {
		return err
	}
	if m.Format == store.EnvMoveLegacy {
		// A job queued before the upgrade ends here, before any work.
		return o.closeLegacyMove(ctx, p.MoveID)
	}
	if m.Format == store.EnvMoveBackup {
		return o.runBackupMoveStep(ctx, r, m)
	}
	if m.Phase == move.Queued {
		o.auditMove(ctx, securitylog.MoveStart, p, m, "")
	}
	if m.Live {
		closeFW, err := o.openRsync(ctx, m)
		if err != nil {
			return err
		}
		defer closeFW()
	}
	m, err = f.Run(context.WithValue(ctx, moveLogKey{}, r.Log), p.MoveID, r.Log)
	if m.Phase == move.Done || m.Phase == move.RolledBack {
		cause := ""
		if err != nil {
			cause = err.Error()
		}
		o.auditMove(ctx, securitylog.MoveFinish, p, m, cause)
	}
	if err == nil && m.Phase == move.Done {
		err = o.relinkMoved(ctx, m.EnvID, m.FromNode, m.ToNode)
	}
	if m.PlacementMoveID != nil && (m.Phase == move.Done || m.Phase == move.RolledBack) {
		if serr := o.placementMoveSettle(ctx, *m.PlacementMoveID, &m); serr != nil {
			slog.Warn("move: placement move not settled", "move", m.ID, "err", serr)
		}
	}
	return err
}

func (o *Orchestrator) auditMove(ctx context.Context, action string, p moveJob, m EnvMove, cause string) {
	detail := fmt.Sprintf("%s -> %s live=%t phase=%s", m.FromNode, m.ToNode, m.Live, m.Phase)
	if cause != "" {
		detail += " error=" + cause
	}
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		return audit(tx).Append(ctx, securitylog.Event{
			Action: action, ActorID: p.By, KeyID: p.KeyID,
			TargetKind: "env", TargetID: m.EnvID, Detail: detail,
		})
	})
	if err != nil {
		slog.Warn("move: audit row not written", "move", m.ID, "err", err)
	}
}

// portAllower is a node's firewall table (vip.Table; a worker's remote one).
type portAllower interface {
	AllowTCP(ctx context.Context, src string, lo, hi int, on bool) error
}

// openRsync admits the source node's address to the target's rsync ports and
// returns the undo. A table without a firewall (a test stub) admits nothing.
func (o *Orchestrator) openRsync(ctx context.Context, m EnvMove) (func(), error) {
	vols, err := moveEnv{o}.Volumes(ctx, m.EnvID)
	if err != nil {
		return nil, err
	}
	src, err := moveNodes{o}.Addr(ctx, m.FromNode)
	if err != nil {
		return nil, err
	}
	tctx := docker.WithNode(ctx, m.ToNode)
	t, err := o.vipFor(tctx)
	if err != nil {
		return nil, err
	}
	fw, ok := t.(portAllower)
	if !ok || len(vols) == 0 {
		return func() {}, nil
	}
	hi := move.RsyncPort + len(vols) - 1
	if err := fw.AllowTCP(tctx, src, move.RsyncPort, hi, true); err != nil {
		return nil, fmt.Errorf("open rsync ports on the target: %w", err)
	}
	return func() {
		if err := fw.AllowTCP(context.WithoutCancel(tctx), src, move.RsyncPort, hi, false); err != nil {
			slog.Warn("move: rsync ports left open on the target", "node", m.ToNode, "err", err)
		}
	}, nil
}

// moveNodes is move.Nodes over the router.
type moveNodes struct{ o *Orchestrator }

func (n moveNodes) Docker(nodeID string) (move.Docker, error) {
	return nodeDocker{n.o.docker, nodeID, n.o.volumes.EnsureNamed}, nil
}

// Addr is the node's WireGuard address, without a mask.
func (n moveNodes) Addr(ctx context.Context, nodeID string) (string, error) {
	nd, err := n.o.store.Nodes.Get(ctx, nodeID)
	if err != nil {
		return "", err
	}
	if t := transitOf(nd); t.IsValid() {
		return t.String(), nil
	}
	return "", errs.Conflictf("node %s has no WireGuard address", nd.Name)
}

// nodeDocker is one node's slice of the router: every call carries the node.
type nodeDocker struct {
	d      Docker
	id     string
	ensure func(ctx context.Context, nodeID, name string, labels map[string]string) error // the volume leaf's EnsureNamed
}

func (n nodeDocker) c(ctx context.Context) context.Context { return docker.WithNode(ctx, n.id) }

func (n nodeDocker) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	return n.ensure(ctx, n.id, name, labels)
}
func (n nodeDocker) InspectVolume(ctx context.Context, name string) (docker.VolumeInfo, error) {
	return n.d.InspectVolume(n.c(ctx), name)
}
func (n nodeDocker) VolumeDevice(ctx context.Context, name string) (bool, string, error) {
	return n.d.VolumeDevice(n.c(ctx), name)
}
func (n nodeDocker) EnsureTool(ctx context.Context) error { return n.d.EnsureTool(n.c(ctx)) }
func (n nodeDocker) TarVolume(ctx context.Context, name string, w io.Writer, live bool) error {
	return n.d.TarVolume(n.c(ctx), name, w, live)
}
func (n nodeDocker) UntarVolume(ctx context.Context, name string, src io.Reader) error {
	return n.d.UntarVolume(n.c(ctx), name, src)
}
func (n nodeDocker) Pull(ctx context.Context, ref, auth string, w io.Writer) error {
	return n.d.Pull(n.c(ctx), ref, auth, w)
}
func (n nodeDocker) LocalDigest(ctx context.Context, ref string) (string, error) {
	return n.d.LocalDigest(n.c(ctx), ref)
}
func (n nodeDocker) Run(ctx context.Context, spec docker.ContainerSpec) (string, error) {
	return n.d.Run(n.c(ctx), spec)
}
func (n nodeDocker) Wait(ctx context.Context, id string) (int, error) { return n.d.Wait(n.c(ctx), id) }
func (n nodeDocker) StopRemove(ctx context.Context, id string) error {
	return n.d.StopRemove(n.c(ctx), id)
}

// moveLogKey carries the job's log to the env adapter (move.Env has no log).
type moveLogKey struct{}

func moveLog(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(moveLogKey{}).(io.Writer); ok {
		return w
	}
	return io.Discard
}

// moveEnv is move.Env over the tile and environment leaves and flow/deploy.
type moveEnv struct{ o *Orchestrator }

func (e moveEnv) Volumes(ctx context.Context, envID string) ([]store.Volume, error) {
	vs, err := e.o.volumes.List(ctx, volume.Scope{Kind: "env", ID: envID})
	return slices.DeleteFunc(vs, func(v store.Volume) bool { return v.OrphanedAt != nil }), err
}

// Stop stops every replica of the env on the node it is on now.
func (e moveEnv) Stop(ctx context.Context, envID string) error {
	ts, err := e.o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	for _, t := range ts {
		cs, err := e.o.tiles.Replicas(ctx, t)
		if err != nil {
			return err
		}
		for _, c := range cs {
			if c.State != "running" {
				continue
			}
			if err := e.o.tiles.Stop(ctx, t.ID, c.ID); err != nil {
				return fmt.Errorf("stop %s: %w", t.Slug, err)
			}
		}
	}
	return nil
}

// Start makes nodeID the env's node (a fresh /24 from its range) and deploys
// every tile there, dependencies first, then re-publishes the proxy config
// and rebuilds every node's VIP table, which rewires links, ingress routes
// and exits. A repeat redeploys.
func (e moveEnv) Start(ctx context.Context, envID, nodeID string) error {
	o := e.o
	if cur, err := o.envNode(ctx, envID); err != nil {
		return err
	} else if cur != nodeID {
		if err := o.noStandbyOn(ctx, envID, nodeID); err != nil {
			return err
		}
		if err := o.store.Environments.SetNode(ctx, envID, nodeID); err != nil {
			return err
		}
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	log := moveLog(ctx)
	// the job's ctx names the node it started on; the deploy (image pulls
	// included) runs on the target
	ctx = docker.WithNode(ctx, nodeID)
	var done []string
	for _, t := range deployOrder(ts) {
		_, _ = fmt.Fprintf(log, "deploying %s on the new node\n", t.Slug)
		if err := o.deploy.Redeploy(ctx, t.ID, log, nil); err != nil {
			return fmt.Errorf("deploy %s: %w", t.Slug, err)
		}
		done = append(done, t.ID)
	}
	if err := o.afterDeploy(ctx, done, true); err != nil {
		return err
	}
	if err := o.sync.Sync(ctx); err != nil {
		return fmt.Errorf("proxy sync: %w", err)
	}
	// The old copy is removed next: an ingress worker must route to the new
	// one first.
	o.waitProxyLanded(ctx, 15*time.Second)
	return o.rebuildVIPs(ctx)
}

// Remove drops the env's containers (and VIP rules) on nodeID, never its
// volumes; a node the env no longer lives on loses its network too.
func (e moveEnv) Remove(ctx context.Context, envID, nodeID string) error {
	o := e.o
	env, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return err
	}
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	nctx := docker.WithNode(ctx, nodeID)
	// No Node on this leaf: it must act on nodeID, not on the env's node.
	leaf := tile.New(o.store.Tiles, o.docker, o.vip)
	for _, t := range ts {
		if err := leaf.Teardown(nctx, t, env.Network); err != nil {
			return fmt.Errorf("remove %s: %w", t.Slug, err)
		}
	}
	if cur, _ := o.envNode(ctx, envID); cur != nodeID {
		if err := o.docker.RemoveNetwork(nctx, env.Network); err != nil {
			slog.Warn("move: old network kept", "env", env.Slug, "node", nodeID, "err", err)
		}
	}
	return nil
}

// deployOrder is the env's tiles operated first, then slices, then the rest,
// each group with depends_on first (a cycle keeps the stored order).
func deployOrder(ts []store.Tile) []store.Tile {
	pass := func(t store.Tile) int {
		switch t.Kind {
		case tile.Operated:
			return 0
		case tile.Slice:
			return 1
		}
		return 2
	}
	bySlug := map[string]store.Tile{}
	for _, t := range ts {
		bySlug[t.Slug] = t
	}
	var out []store.Tile
	seen := map[string]bool{}
	var visit func(t store.Tile)
	visit = func(t store.Tile) {
		if seen[t.Slug] {
			return
		}
		seen[t.Slug] = true
		for _, l := range tile.Lines(t.DependsOn) {
			if s, _, err := tile.ParseDep(l); err == nil {
				if d, ok := bySlug[s]; ok {
					visit(d)
				}
			}
		}
		out = append(out, t)
	}
	for p := range 3 {
		for _, t := range ts {
			if pass(t) == p {
				visit(t)
			}
		}
	}
	return out
}

// pushMu serialises pushLocal.
var pushMu sync.Mutex

// capped is a writer that refuses past left bytes.
type capped struct {
	w    io.Writer
	left int64
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		return 0, errors.New("the image is larger than the controller's free disk allows")
	}
	c.left -= int64(len(p))
	return c.w.Write(p)
}
