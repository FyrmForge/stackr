// Package deploy puts a tile's image into containers: resolve the tile's
// facts (params, volumes, networks, limits), build the spec, pull, then roll
// out. A tile without a mount or published port rolls with overlap (new
// replicas start and pass the gate before the old ones go); a tile with a
// mount or a published port, and every operated tile, stops then starts, one
// replica. A gate failure in the
// overlap keeps the old replicas serving.
//
// It runs inside a job: the orchestrator wraps Redeploy and Run into
// flow/jobs handlers (DECIDE 12), passing the job's log and swap marker.
package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/credential"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	lrun "github.com/FyrmForge/stackr/internal/service/internal/leaf/run"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Flow holds the leaves it sequences; it has no Docker handle of its own.
type Flow struct {
	// dialled is the approved address the last proxy build dialled for a tile
	// name's forward auth host and port that holds two or more usable
	// approvals (fwdDialKey), so a build while DNS is dead or names neither
	// keeps the address in use and the watch names the same one. In memory: after
	// a panel restart it is empty and the first address in order is dialled.
	dialMu  sync.Mutex
	dialled map[string]netip.Addr
	// Deployed is told when a deploy of a tile (any job's) has recreated it
	// successfully. nil means nobody listens.
	Deployed func(tileID string)
	// SystemReady waits until the boot copy of the system images (the pause
	// image) is over. nil means no wait.
	SystemReady func(ctx context.Context)
	// Remote reports an env running on a worker: its tiles are reached by
	// VIP over the tunnel, never by joining the controller's ingress
	// network. nil means every env runs on the controller.
	Remote func(ctx context.Context, e store.Environment) bool
	// LinkHost is the ExtraHosts line ("alias:vip") a consumer in env e uses
	// for an operated instance on another node; "" = same node, join its
	// network. nil means every instance is on the consumer's node.
	LinkHost func(ctx context.Context, e store.Environment, instanceID string) (string, error)
	// ReadTarget is what a consumer in env e on another node than the
	// instance reaches its read alias through: a hosts line to the primary's
	// VIP, or the network of a standby on the consumer's node. nil = none.
	ReadTarget func(ctx context.Context, e store.Environment, instanceID string) (host, network string, err error)

	// had is whether the last good listing of a tile on a node had a running
	// replica (tile id + node id); missed is the tiles the last proxy build
	// could not list. Both serve a build whose node does not answer.
	memMu  sync.Mutex
	had    map[string]bool
	missed map[string]error

	gateCache  sync.Map // domain id -> gateVerdict (Gates)
	allowCache sync.Map // domain id -> allowVerdict (AllowProblems)

	Tiles    *tile.Leaf
	Envs     *environment.Leaf
	Stacks   *stack.Leaf
	Orgs     *org.Leaf
	Volumes  *volume.Leaf
	Images   *image.Leaf
	Releases *release.Leaf
	Params   *params.Leaf
	Tiers    *tier.Leaf
	Operated *operated.Leaf
	Domains  *domain.Leaf
	Settings *settings.Leaf
	Jobs     *job.Leaf
	// Cred is the credential for an image ref (Orchestrator.pullCred, or
	// credential.Leaf.For); ok=false = anonymous.
	Cred func(ctx context.Context, orgID, ref string) (store.Credential, bool, error)
	// HostGrants is the stack's approved host access (host: mounts,
	// devices, privileged); nil = nothing is granted.
	HostGrants *hostgrant.Leaf
	// Closed says whether t runs without internet now (its effective value);
	// nil = every tile is open.
	Closed func(ctx context.Context, t store.Tile) (bool, error)
	// FwdLookup resolves a forward auth host; nil = the system resolver. A test
	// hands its own, so parallel ones need no shared global.
	FwdLookup func(ctx context.Context, host string) []netip.Addr

	// LookupHost resolves a share's server name; nil = the system resolver.
	LookupHost func(ctx context.Context, host string) ([]string, error)

	// Preflight, when set, runs first in Run and refuses a deploy to an env
	// whose node cannot take it (a full disk); nil = no check.
	Preflight func(ctx context.Context, e store.Environment, log io.Writer) error

	// DataDir is the data dir; the stack config clones live under it.
	// Set from Config.DataDir.
	DataDir string

	// VIPLock, when set, is the lock of the node in ctx, held while route
	// reads the grants and sets the VIP, so a revoke's rebuild (which holds
	// it) cannot be overwritten.
	VIPLock func(context.Context) sync.Locker

	// Import brings an outside image into the cluster registry on the
	// controller before a node pulls it (c is Cred's for ref, zero
	// anonymous). imported=false: pull ref as it is. run is the ref the
	// node pulls and the container starts with: an import's is the org's
	// registry copy at its digest. log is
	// the deploy log, for the warning when an unreachable upstream is answered
	// from the registry's own copy. nil = every pull goes outside.
	Import func(ctx context.Context, orgID, ref string, c store.Credential, log io.Writer) (run string, imported bool, err error)

	// Build builds commit of git tile t and returns the image row id: into
	// ref, the row a release pins (its id stays), or a new row when ref is
	// "". nil = a missing build is an error.
	Build func(ctx context.Context, t store.Tile, commit, ref string, log io.Writer) (string, error)

	// Head is the tip of git tile t's branch (its default when it names
	// none): the branch and its commit. nil = a git tile must be built by a
	// push before it deploys.
	Head func(ctx context.Context, t store.Tile) (branch, sha string, err error)

	// Sync re-pushes the proxy config (leaf/domain Syncer.Sync); nil = none.
	Sync func(context.Context) error
	// Engines is flow/operated (the deploy -> operated edge): an operated
	// tile's container and readiness, a slice tile's provision and every
	// consumer's binding; nil = no operated tiles here.
	Engines *mflow.Flow
	// PGExtDue is called after an operated tile's deploy has started it and
	// its pooler is up: it reconciles the extensions the instance owes after
	// an image or startup-list change. Its error is a "reconcile" phase
	// error. nil = none owed.
	PGExtDue func(ctx context.Context, t store.Tile, log io.Writer) error
	// RebuildOperated brings back the image of a recipe-built operated tile
	// whose image is missing from the cluster registry (a restore keeps no
	// builds): from the saved image in the backup destination, else by
	// building the recorded pins again. It returns an error wrapping
	// docker.ErrNoClusterImage when there is nothing to rebuild, and the
	// deploy then fails with the pull error as before. nil = none.
	RebuildOperated func(ctx context.Context, t store.Tile, log io.Writer) error

	// Runs reads a function or cron tile's runs for a `tile:completed`
	// dependency; RunFirst runs an on_deploy function (and fails when its
	// run does) before its dependent rolls. Nil = no wait on completion.
	Runs     *lrun.Leaf
	RunFirst func(ctx context.Context, tileID string, log io.Writer) error
	// DepSleep waits one poll of a dependency wait; nil = a ctx-aware timer.
	// Tests replace it so no wait takes real time.
	DepSleep func(ctx context.Context, d time.Duration) error
}

// Redeploy runs the tile on the image its env's current release pins (B34:
// never the branch head). Deploy and redeploy share Run, so one gate decides
// both (B29).
func (f *Flow) Redeploy(ctx context.Context, tileID string, log io.Writer, swap func() error) error {
	t, err := f.Tiles.Get(ctx, tileID)
	if err != nil {
		return err
	}
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	ref, pinned, err := f.Current(ctx, t, e)
	if _, conflict := errs.IsConflict(err); conflict && f.Head != nil && f.Build != nil && t.GitURL != "" && !tile.Pulls(t) {
		// A git tile nothing has built yet: its first deploy builds the head.
		ref, pinned, err = f.firstBuild(ctx, t, e, log)
	}
	if err != nil {
		return err
	}
	if pinned && tile.Pulls(t) {
		pins, err := f.Releases.Pins(ctx, *e.ReleaseID)
		if err != nil {
			return err
		}
		if stale(t, pins[t.Slug]) {
			ref, pinned = t.ImageRef, false
		}
	}
	digest, err := f.Run(ctx, t, ref, log, swap)
	if err == nil && f.Deployed != nil {
		f.Deployed(tileID)
	}
	if err != nil || pinned || !tile.Pulls(t) {
		return err
	}
	// An image tile's first run, or its first after a tag edit: pin what the
	// tag meant, as a release. The version is the watch's, when it saw this digest.
	pin := release.Pin{Slug: t.Slug, Repo: t.ImageRef, Digest: digest}
	if img, err := f.Images.GetByRef(ctx, t.ImageRef); err == nil && img.LastDigest == digest {
		pin.Version = img.LastVersion
	}
	r, err := f.Releases.Derive(
		ctx,
		t.StackID,
		deref(e.ReleaseID),
		"deploy",
		release.EnvLine(e.ID),
		pin,
	)
	if err != nil {
		return err
	}
	if _, err = f.Envs.SetRelease(ctx, e, r.ID); err != nil {
		return err
	}
	return f.Releases.Carry(ctx, t.StackID, deref(e.ReleaseID), r.ID, release.Lines(e)...)
}

// firstBuild builds the head of git tile t's branch, pins it in a new release
// of e and returns the image's ref.
func (f *Flow) firstBuild(ctx context.Context, t store.Tile, e store.Environment, log io.Writer) (string, bool, error) {
	branch, sha, err := f.Head(ctx, t)
	if err != nil {
		return "", false, fmt.Errorf("head of %s: %w", t.GitURL, err)
	}
	logf(log, "Building %s at %s.\n", branch, sha7(sha))
	id, err := f.Build(ctx, t, sha, "", log)
	if err != nil {
		return "", false, err
	}
	r, err := f.Releases.Derive(ctx, t.StackID, deref(e.ReleaseID), "deploy", release.EnvLine(e.ID),
		release.Pin{Slug: t.Slug, Repo: t.GitURL, Branch: branch, CommitSHA: sha, ImageID: &id})
	if err != nil {
		return "", false, err
	}
	if _, err = f.Envs.SetRelease(ctx, e, r.ID); err != nil {
		return "", false, err
	}
	if err = f.Releases.Carry(ctx, t.StackID, deref(e.ReleaseID), r.ID, release.Lines(e)...); err != nil {
		return "", false, err
	}
	im, err := f.Images.Get(ctx, id)
	return im.Ref, true, err
}

// Rebuild builds the commit the env's release pins for git tile tileID
// again, without the build cache, as a new image, and pins it in a new
// release; a Redeploy then runs it. The old image stays: other releases
// (another env's) may pin it.
func (f *Flow) Rebuild(ctx context.Context, tileID string, log io.Writer) error {
	t, err := f.Tiles.Get(ctx, tileID)
	if err != nil {
		return err
	}
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	p, _, err := f.BuiltPin(ctx, t, e)
	if err != nil {
		return err
	}
	logf(log, "Rebuilding commit %s without the build cache.\n", sha7(p.CommitSHA))
	id, err := f.Build(docker.WithNoCache(ctx), t, p.CommitSHA, "", log)
	if err != nil {
		return err
	}
	p.ImageID = &id
	r, err := f.Releases.Derive(ctx, t.StackID, *e.ReleaseID, RebuildLine, release.EnvLine(e.ID), p)
	if err != nil {
		return err
	}
	if _, err = f.Envs.SetRelease(ctx, e, r.ID); err != nil {
		return err
	}
	return f.Releases.Carry(ctx, t.StackID, *e.ReleaseID, r.ID, release.Lines(e)...)
}

// RebuildLine is the message of the release a rebuild cuts.
const RebuildLine = "rebuild"

// BuiltPin is the pin env e's release has for git tile t, and its image's ref.
func (f *Flow) BuiltPin(ctx context.Context, t store.Tile, e store.Environment) (release.Pin, string, error) {
	if t.GitURL == "" || tile.Pulls(t) || f.Build == nil {
		return release.Pin{}, "", errs.Invalidf("tile", "only an app built from git can be rebuilt")
	}
	if e.ReleaseID != nil {
		pins, err := f.Releases.Pins(ctx, *e.ReleaseID)
		if err != nil {
			return release.Pin{}, "", err
		}
		if p := pins[t.Slug]; p.ImageID != nil && p.CommitSHA != "" {
			im, err := f.Images.Get(ctx, *p.ImageID)
			return p, im.Ref, err
		}
	}
	return release.Pin{}, "", errs.Conflictf("%s has nothing built yet: build a commit first", t.Slug)
}

func sha7(sha string) string { return sha[:min(7, len(sha))] }

// Current is the image the env's release pins for the tile. pinned=false:
// the release has no pin for it and an image tile falls back to its tag.
func (f *Flow) Current(ctx context.Context, t store.Tile, e store.Environment) (ref string, pinned bool, err error) {
	if e.ReleaseID != nil {
		pins, err := f.Releases.Pins(ctx, *e.ReleaseID)
		if err != nil {
			return "", false, err
		}
		if p, ok := pins[t.Slug]; ok {
			switch {
			case p.ImageID != nil:
				im, err := f.Images.Get(ctx, *p.ImageID)
				return im.Ref, true, err
			case p.Digest != "":
				repo := RepoOf(p.Repo)
				if repo == "" {
					repo = RepoOf(t.ImageRef)
				}
				return repo + "@" + p.Digest, true, nil
			}
		}
	}
	switch {
	case tile.Pulls(t):
		return t.ImageRef, false, nil
	case t.Kind == tile.Operated:
		return "", false, nil // the engine's image
	case t.Kind == tile.Slice:
		return "", false, nil // no image: its deploy is a provision
	}
	return "", false, errs.Conflictf("%s has nothing built yet: build a commit first", t.Slug)
}

// Run deploys ref as tile t and returns the image's registry digest ("" for
// an image built here). swap marks the point past which the job must not be
// cancelled (the Railway rule); it is called right before the first
// container changes.
func (f *Flow) Run(ctx context.Context, t store.Tile, ref string, log io.Writer, swap func() error) (string, error) {
	if f.Preflight != nil {
		e, err := f.Envs.Get(ctx, t.EnvironmentID)
		if err != nil {
			return "", err
		}
		if err := f.Preflight(ctx, e, log); err != nil {
			return "", err
		}
	}
	if swap == nil {
		swap = func() error { return nil }
	}
	// whatever the job's swap marker was told, the storage guard runs right
	// before the first container change
	marker := swap
	swap = func() error {
		if err := startguard.Check(ctx); err != nil {
			return err
		}
		return marker()
	}
	if t.Kind == tile.Slice {
		if err := swap(); err != nil {
			return "", err
		}
		return "", f.provision(ctx, t, log)
	}
	r, e, digest, err := f.prepare(ctx, t, ref, log)
	if err != nil {
		return digest, err
	}
	if tile.RunToCompletion(t.Kind) {
		// A cron or function deploy stops at the pulled artifact: a run
		// starts its container.
		f.prune(ctx, t, e, log)
		return digest, nil
	}
	if err := f.awaitDeps(ctx, t, log); err != nil {
		return "", err
	}
	if f.SystemReady != nil {
		f.SystemReady(ctx)
	}
	if _, err := f.Images.Ensure(ctx, tile.PauseImage, "", log); err != nil {
		return "", fmt.Errorf("pull %s: %w", tile.PauseImage, err)
	}
	if err := f.rollout(ctx, t, e, r, log, swap); err != nil {
		// Every error out of the rollout is "start": by now a container may
		// have changed. Only a tile with an engine reads the phase.
		return "", &PhaseError{Phase: PhaseStart, Err: err}
	}
	if t.Kind == tile.Operated {
		logf(log, "waiting for %s to accept connections\n", t.Slug)
		if err := f.Engines.Ready(ctx, t); err != nil {
			return digest, &PhaseError{Phase: PhaseStart, Err: err}
		}
		// A pooler that fails fails the deploy, which can be retried: the
		// pooled outputs are not to name a pooler that is not there.
		if err := f.Engines.EnsurePooler(ctx, t, log); err != nil {
			return digest, &PhaseError{Phase: PhasePooler, Err: fmt.Errorf("the pooler: %w", err)}
		}
		if f.PGExtDue != nil {
			if err := f.PGExtDue(ctx, t, log); err != nil {
				return digest, &PhaseError{Phase: PhaseReconcile, Err: err}
			}
		}
		return digest, nil
	}
	f.prune(ctx, t, e, log)
	f.pruneFolders(ctx, t, r, log)
	return digest, nil
}

// pruneFolders drops the tile's config file volumes but the one r mounts;
// Docker refuses one an old replica still holds. A failure is logged: the
// deploy already rolled out.
func (f *Flow) pruneFolders(ctx context.Context, t store.Tile, r resolved, log io.Writer) {
	// ponytail: drops the pre-volume folder; delete this line a release later.
	err := os.RemoveAll(filepath.Join(f.DataDir, "files", t.ID))
	// ponytail: a tile whose files: lines were all removed keeps its last
	// volume until it is deleted; listing volumes on every deploy is a disk scan.
	if err == nil && len(r.mounts) > 0 {
		err = f.Tiles.PruneFiles(ctx, t, r.mounts[0].Volume)
	}
	if err != nil {
		logf(log, "warning: prune config files: %v\n", err)
	}
}

// Spec is the container a run of t starts on ref: the same facts, networks,
// params and volumes a service replica gets, from the same builder, pulled.
func (f *Flow) Spec(ctx context.Context, t store.Tile, ref string, log io.Writer) (docker.ContainerSpec, error) {
	r, _, _, err := f.prepare(ctx, t, ref, log)
	if err != nil {
		return docker.ContainerSpec{}, err
	}
	s := spec(t, r)
	s.Name = r.name
	return s, nil
}

// prepare resolves t's facts and pulls ref: everything a container needs
// short of starting one.
func (f *Flow) prepare(
	ctx context.Context,
	t store.Tile,
	ref string,
	log io.Writer,
	repairInputs ...io.Writer,
) (resolved, store.Environment, string, error) {
	if t.Kind == tile.Slice {
		return resolved{}, store.Environment{}, "", errs.Invalidf("kind", "a slice has no containers")
	}
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return resolved{}, e, "", err
	}
	st, err := f.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return resolved{}, e, "", err
	}
	o, err := f.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return resolved{}, e, "", err
	}
	var def mflow.Container
	if t.Kind == tile.Operated {
		if f.Engines == nil {
			return resolved{}, e, "", fmt.Errorf("%s: no operated engines are wired", t.Slug)
		}
		if def, err = f.Engines.Container(ctx, t); err != nil {
			return resolved{}, e, "", err
		}
		// a reviewed engine runs its revision's image, whatever a release pinned
		if ref == "" || def.Reviewed {
			ref = def.Image
		}
	}
	if ref == "" {
		return resolved{}, e, "", fmt.Errorf("%s: no image to run", t.Slug)
	}
	if err := f.bind(ctx, t, e, st, o, log); err != nil {
		return resolved{}, e, "", err
	}

	r, err := f.resolve(ctx, t, e, st, o, def, log, repairInputs)
	if err != nil {
		return r, e, "", err
	}
	auth := ""
	c, ok, err := f.Cred(ctx, o.ID, ref)
	if err != nil {
		return r, e, "", err
	} else if ok {
		auth = credential.Auth(c)
	}
	run := ref
	if f.Import != nil {
		var imported bool
		if run, imported, err = f.Import(ctx, o.ID, ref, c, log); err != nil {
			return r, e, "", err // names the ref itself
		}
		if imported {
			auth = "" // the node loads the org's registry copy, which needs none
		}
	}
	logf(log, "pulling %s\n", ref)
	digest, err := f.Images.Ensure(docker.WithPullOrg(ctx, o.Slug), run, auth, log)
	if errors.Is(err, docker.ErrNoClusterImage) && f.Build != nil {
		// A restore keeps no builds: build the pinned commit again, once.
		if p, pin, perr := f.BuiltPin(ctx, t, e); perr == nil && pin == ref {
			logf(log, "Image for commit %s is missing; building it again.\n", sha7(p.CommitSHA))
			if _, err = f.Build(ctx, t, p.CommitSHA, pin, log); err != nil {
				return r, e, "", err
			}
			digest, err = f.Images.Ensure(docker.WithPullOrg(ctx, o.Slug), run, auth, log)
		}
	}
	if errors.Is(err, docker.ErrNoClusterImage) && t.Kind == tile.Operated && f.RebuildOperated != nil {
		if rerr := f.RebuildOperated(ctx, t, log); rerr == nil {
			digest, err = f.Images.Ensure(docker.WithPullOrg(ctx, o.Slug), run, auth, log)
		} else if !errors.Is(rerr, docker.ErrNoClusterImage) {
			return r, e, "", rerr
		}
	}
	if errors.Is(err, image.ErrCleanedUp) {
		return r, e, "", fmt.Errorf("the image for %s was cleaned up; rebuild it", t.Slug)
	}
	if err != nil {
		return r, e, "", fmt.Errorf("pull %s: %w", ref, err)
	}
	if digest != "" {
		// The replica label carries the pin so a tag-started tile compares
		// with a later digest pin (promote's runsOther).
		r.pinRef = RepoOf(ref) + "@" + digest
	}
	r.image, r.ref = run, ref
	return r, e, digest, nil
}

// rollout swaps the tile's replicas for ones running r.
func (f *Flow) rollout(
	ctx context.Context,
	t store.Tile,
	e store.Environment,
	r resolved,
	log io.Writer,
	swap func() error,
) error {
	old, err := f.Tiles.Replicas(ctx, t)
	if err != nil {
		return err
	}
	flip, err := f.opensToNone(ctx, t, old)
	if err != nil {
		return err
	}
	if flip {
		// Never rolling: whatever fails after this leaves the tile down, not
		// open.
		var done bool
		marker := swap
		swap = func() error {
			if done {
				return nil
			}
			done = true
			return marker()
		}
		if err := swap(); err != nil {
			return err
		}
		logf(log, "stopping %d replica(s): this tile has no internet now, so the old ones stop first\n", len(old))
		if err := f.remove(ctx, t, old); err != nil {
			return err
		}
		old = nil
	}
	overlap := t.Kind != tile.Operated && len(r.binds) == 0 && len(r.ports) == 0 && !r.hostNet
	if !overlap {
		return f.stopFirst(ctx, t, e, r, old, log, swap)
	}
	n := max(t.Replicas, 1)
	if err := swap(); err != nil {
		return err
	}
	var started []string
	for i := range n {
		s := spec(t, r)
		s.Name = fmt.Sprintf("%s-%d", r.name, i+1)
		logf(log, "starting %s\n", s.Name)
		id, err := f.Tiles.Start(ctx, t, s, log)
		if err != nil {
			err = r.shareDenied(err, log)
			// Whatever ran before keeps running (overlap), and no half set of
			// new replicas is left behind.
			for _, id := range started {
				_ = f.Tiles.Remove(context.WithoutCancel(ctx), t.ID, id)
			}
			return err
		}
		started = append(started, id)
	}
	if err := f.route(ctx, t, e); err != nil {
		return err
	}
	if len(old) > 0 {
		logf(log, "removing %d old replica(s)\n", len(old))
		if err := f.remove(ctx, t, old); err != nil {
			return err
		}
		return f.route(ctx, t, e)
	}
	return nil
}

// opensToNone is whether t is closed now while a running replica still holds
// an address outside the closed range: its internet is being switched off.
func (f *Flow) opensToNone(ctx context.Context, t store.Tile, old []docker.Container) (bool, error) {
	if f.Closed == nil {
		return false, nil
	}
	open := false
	for _, c := range old {
		if !holdsPort(c) {
			continue
		}
		for _, ip := range c.Nets {
			if a, err := netip.ParseAddr(ip); err == nil && !docker.ClosedRange(netip.PrefixFrom(a, docker.NetBits)).Contains(a) {
				open = true
			}
		}
	}
	if !open {
		return false, nil
	}
	return f.Closed(ctx, t)
}

// holdsPort is whether c can still hold its port or data: running, paused,
// or between restarts.
func holdsPort(c docker.Container) bool {
	return c.State == "running" || c.State == "paused" || c.State == "restarting"
}

func (f *Flow) remove(ctx context.Context, t store.Tile, cs []docker.Container) error {
	for _, c := range cs {
		if err := f.Tiles.Remove(ctx, t.ID, c.ID); err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
	}
	return nil
}

// stopFirst is the rollout of a tile that holds data: the old replica stops
// before the new one starts, but the new one is created first (a spec the
// daemon refuses, like a limit above the host's, fails with nothing touched),
// and a new replica that does not start or pass the gate is removed and the
// old ones that ran are started again, so the tile is never left with
// nothing.
func (f *Flow) stopFirst(
	ctx context.Context,
	t store.Tile,
	e store.Environment,
	r resolved,
	old []docker.Container,
	log io.Writer,
	swap func() error,
) error {
	if err := swap(); err != nil {
		return err
	}
	s := spec(t, r)
	s.Name = r.name + "-1"
	logf(log, "creating %s\n", s.Name)
	id, err := f.Tiles.CreateReplica(ctx, t, s)
	if err != nil {
		return err
	}
	logf(log, "stopping %d replica(s): this tile holds data or a host port, so it stops before it starts\n", len(old))
	var stopped []docker.Container
	for _, c := range old {
		if !holdsPort(c) {
			continue
		}
		if err := f.Tiles.Stop(ctx, t.ID, c.ID); err != nil && !errors.Is(err, errs.ErrNotFound) {
			f.revive(ctx, t, e, stopped, id, log)
			return err
		}
		stopped = append(stopped, c)
	}
	logf(log, "starting %s\n", s.Name)
	if err := f.Tiles.Launch(ctx, t, id, log); err != nil {
		err = r.shareDenied(err, log)
		f.revive(ctx, t, e, stopped, "", log)
		return err
	}
	if err := f.route(ctx, t, e); err != nil {
		return err
	}
	logf(log, "removing %d old replica(s)\n", len(old))
	if err := f.remove(ctx, t, old); err != nil {
		return err
	}
	return f.route(ctx, t, e)
}

// revive starts the replicas a failed stop-first rollout stopped and drops
// the new one that never ran (drop "" = Launch already removed it). It runs
// on a context that survives a cancel; its own failures are logged, the
// rollout's error is what the job reports.
func (f *Flow) revive(
	ctx context.Context,
	t store.Tile,
	e store.Environment,
	stopped []docker.Container,
	drop string,
	log io.Writer,
) {
	ctx = context.WithoutCancel(ctx)
	if drop != "" {
		_ = f.Tiles.Remove(ctx, t.ID, drop)
	}
	for _, c := range stopped {
		if err := f.Tiles.StartContainer(ctx, t.ID, c.ID); err != nil {
			logf(log, "warning: start the old replica %s again: %v\n", c.Name, err)
		}
	}
	if err := f.route(ctx, t, e); err != nil {
		logf(log, "warning: route the old replica: %v\n", err)
	}
}

// volumeBind is a "volume:/abs[:ro]" line: the env's volume, created on first
// use, as a Docker bind.
func (f *Flow) volumeBind(ctx context.Context, t store.Tile, e store.Environment, m tile.Mount) (string, error) {
	v, err := f.Volumes.BySlug(ctx, volume.Scope{Kind: "env", ID: e.ID}, m.Volume)
	if errors.Is(err, errs.ErrNotFound) {
		return "", errs.Conflictf("%s mounts volume %q, which this environment does not declare", t.Slug, m.Volume)
	}
	if err != nil {
		return "", err
	}
	name, err := f.Volumes.Ensure(ctx, v)
	if err != nil {
		return "", err
	}
	return name + ":" + m.Path + roSuffix(m), nil
}

// roSuffix is ":ro" for a read-only mount, "" otherwise.
func roSuffix(m tile.Mount) string {
	if m.RO {
		return ":ro"
	}
	return ""
}

// route points the VIP and the proxy at the running replicas.
func (f *Flow) route(ctx context.Context, t store.Tile, e store.Environment) error {
	if t.HostNetwork { // no pause container, no VIP: only the proxy follows
		if err := f.Tiles.DropPause(ctx, t, e.Network); err != nil {
			return err
		}
	} else if err := f.routeVIP(ctx, t, e); err != nil {
		return err
	}
	if f.Sync == nil {
		return nil
	}
	if err := f.Sync(ctx); err != nil {
		return err
	}
	// The tile being deployed is never served from memory: a rollout must not
	// remove the old replica on a guess.
	return f.missedErr(t.ID)
}

// routeVIP reads the grants and sets the VIP as one step under VIPLock.
func (f *Flow) routeVIP(ctx context.Context, t store.Tile, e store.Environment) error {
	if f.VIPLock != nil {
		l := f.VIPLock(ctx)
		l.Lock()
		defer l.Unlock()
	}
	var lan []string
	var g hostgrant.Set
	if f.HostGrants != nil {
		var err error
		if g, err = f.HostGrants.Of(ctx, t.StackID); err != nil {
			return err
		}
		lan = LanLines(g, t)
	}
	return f.Tiles.Route(ctx, t, e.Network, lan)
}

// LanLines are the "lan:..." perms (slug stripped) t asks for and g holds.
func LanLines(g hostgrant.Set, t store.Tile) []string {
	var out []string
	for _, l := range HostSet(t).Lines {
		if _, perm := hostgrant.Split(l); strings.HasPrefix(perm, hostgrant.LAN) && g.Has(l) {
			out = append(out, perm)
		}
	}
	return out
}

// resolve gathers every fact the spec needs, in the order that matters:
// values, then volume lines, then the command, then networks.
func (f *Flow) resolve(
	ctx context.Context,
	t store.Tile,
	e store.Environment,
	st store.Stack,
	o store.Org,
	def mflow.Container,
	log io.Writer,
	repairInputs []io.Writer,
) (resolved, error) {
	snap, err := f.snapshot(ctx, t, e, st)
	if err != nil {
		return resolved{}, err
	}
	rr := params.NewResolver(snap)
	r := resolved{name: replicaPrefix(t) + rnd()}

	// PR envs never hold grants (a fork PR runs unreviewed code): a tile
	// asking for host access is not deployed there, and does not park.
	if e.Type == environment.Ephemeral && !HostSet(t).Empty() {
		return r, errs.Conflictf("%s asks for elevated host access; PR envs never get it, so it is not deployed", t.Slug)
	}

	// Host access first: a tile the grant does not cover parks before
	// anything else is read or changed.
	g, err := f.checkAccess(ctx, st, e, t)
	if err != nil {
		return r, err
	}
	r.privileged = t.Privileged && g.Has(hostgrant.Line(t.Slug, hostgrant.Privileged))
	r.hostNet = t.HostNetwork && g.Has(hostgrant.Line(t.Slug, hostgrant.NetworkHost))

	// An unset value parks the job (errs.Unset); any other failure fails it.
	// A tile never starts with an unresolved reference.
	env, err := envMap(t.EnvJSON)
	if err != nil {
		return r, err
	}
	r.env = append(r.env, def.Env...)
	r.restart = def.Restart
	r.entrypoint = def.Entrypoint
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v, err := rr.Expand(params.InEnv, env[k])
		if err != nil {
			return r, err
		}
		r.env = append(r.env, k+"="+v)
	}
	if err := f.depParked(ctx, t, rr.Deps()); err != nil {
		return r, err
	}

	r.binds = append(r.binds, def.Binds...)
	for _, raw := range tile.Lines(t.Volumes) {
		l, err := rr.Expand(params.InEnv, raw)
		if err != nil {
			return r, err
		}
		m, err := tile.ParseMount(l)
		if err != nil {
			return r, errs.Invalidf("volumes", "%s", err.Error())
		}
		// A host mount must be written as one: HostSet only sees raw lines,
		// so a param that turns a volume line into host: would skip the grant.
		if rm, rerr := tile.ParseMount(raw); m.Kind == tile.MountHost && (rerr != nil || rm.Kind != tile.MountHost) {
			return r, errs.Invalidf("volumes", "%s: %q expands to a host mount; write host mounts out literally so they can be granted", t.Slug, raw)
		}
		var src string
		switch m.Kind {
		case tile.MountShare:
			var sh store.Share
			src, sh, err = f.shareBindOf(ctx, o, e, st, t, m)
			if err == nil {
				if r.shareVols == nil {
					r.shareVols = map[string]store.Share{}
				}
				r.shareVols[strings.SplitN(src, ":", 2)[0]] = sh
			}
		case tile.MountHost:
			src, err = f.hostBind(ctx, st, t, m)
		default:
			src, err = f.volumeBind(ctx, t, e, m)
		}
		if err != nil {
			return r, err
		}
		r.binds = append(r.binds, src)
	}
	if strings.TrimSpace(t.Files) != "" {
		if r.mounts, err = f.fileMounts(ctx, t, e, st, rr); err != nil {
			return r, err
		}
	}

	r.cmd = def.Cmd
	if strings.TrimSpace(t.Command) != "" {
		c, err := rr.Expand(params.InCommand, t.Command)
		if err != nil {
			return r, err
		}
		if r.cmd, err = splitCommand(c); err != nil {
			return r, err
		}
	}

	// The entrypoint is literal: no param refs (refused at save).
	if strings.TrimSpace(t.Entrypoint) != "" {
		if r.entrypoint, err = splitCommand(t.Entrypoint); err != nil {
			return r, err
		}
	}

	var warn []string
	if !r.hostNet {
		r.ports, warn = publishedPorts(t.PublishedPorts)
	}
	for _, w := range warn {
		logf(log, "warning: %s\n", w)
	}
	for _, l := range tile.Lines(t.Devices) {
		d, err := tile.ParseDevice(l)
		if err != nil {
			return r, err
		}
		r.devices = append(r.devices, d)
	}

	levels := []settings.Settings{}
	def0, err := f.Settings.Defaults(ctx)
	if err != nil {
		return r, err
	}
	levels = append(levels, def0)
	for _, blob := range []string{o.Settings, st.Settings, e.Settings} {
		s, err := settings.Parse(blob)
		if err != nil {
			return r, err
		}
		levels = append(levels, s)
	}
	r.cpu, r.memMB = settings.Resolve(levels...).EffectiveLimits(t.CPULimit, t.MemLimitMB)
	pids, err := f.Settings.Int(ctx, "pids_limit")
	if err != nil {
		return r, err
	}
	r.pids = int64(pids)
	if len(repairInputs) != 0 {
		if err := encodeRepairInputs(repairInputs[0], t, e, snap, def0, pids); err != nil {
			return r, err
		}
	}

	r.extraHosts = rr.Hosts()
	if r.hostNet {
		if len(rr.Networks()) > 0 {
			return r, errs.Conflictf("%s runs on the host network and cannot join another tile's network", t.Slug)
		}
		return r, nil
	}
	net, err := f.Envs.Network(ctx, e)
	if err != nil {
		return r, err
	}
	// No alias on the env network: the slug is the pause container's, so
	// DNS answers with the VIP and never a single replica.
	r.networks = append([]docker.NetAttach{{Name: net}}, def.Networks...)
	for _, n := range rr.Networks() {
		if err := f.Envs.Shared(ctx, n); err != nil {
			return r, err
		}
		r.networks = append(r.networks, docker.NetAttach{Name: n})
	}
	ds, err := f.Domains.ListByTile(ctx, t.ID)
	if err != nil {
		return r, err
	}
	if len(ds) > 0 && (f.Remote == nil || !f.Remote(ctx, e)) {
		if err := f.Domains.OpenIngress(ctx, t.ID, nil); err != nil {
			return r, err
		}
		r.networks = append(r.networks, docker.NetAttach{Name: domain.Ingress(t.ID)})
	}
	return r, nil
}

// depParked parks this tile on the param a dependency is parked on, so one
// value releases the whole chain.
func (f *Flow) depParked(ctx context.Context, t store.Tile, refDeps []string) error {
	deps := refDeps
	for _, l := range tile.Lines(t.DependsOn) {
		if s, _, err := tile.ParseDep(l); err == nil {
			deps = append(deps, s)
		}
	}
	for _, s := range deps {
		dt, err := f.Tiles.GetBySlug(ctx, t.EnvironmentID, s)
		if errors.Is(err, errs.ErrNotFound) {
			continue // a shared source: not this env's job queue
		}
		if err != nil {
			return err
		}
		j, ok, err := f.Jobs.Last(ctx, dt.ID)
		if err != nil {
			return err
		}
		if ok && j.State == job.Waiting && j.WaitingParam != nil {
			return errs.Unset{Param: *j.WaitingParam, Via: j.ID}
		}
	}
	return nil
}

// replicaPrefix starts every replica container name of t; the rest is 6 hex.
// Forward auth reads it (domain.OrgHas) for a tile whose containers cannot be
// listed, so change both together.
func replicaPrefix(t store.Tile) string { return "stackr-" + t.Slug + "-" + short(t.ID) + "-" }

func short(id string) string { return id[:min(8, len(id))] }

func rnd() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// The tag is after the last ":" only when that is after the last "/", or a
// registry port would read as the tag.
// RepoOf strips the tag and any digest ("ghcr.io/a/b:1" -> "ghcr.io/a/b"):
// what a release pin's Repo holds.
// stale: the image tile's ref was edited since the pin was taken (an image
// pin's Repo holds the ref it came from, tag included), so a redeploy runs
// the tag and pins it anew (DECIDE 140). Promote and rollback never ask:
// they run the release as pinned.
func stale(t store.Tile, p release.Pin) bool {
	return tile.Pulls(t) && p.Repo != "" && p.Repo != t.ImageRef
}

func RepoOf(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// KnownEngine reports whether flow/operated runs the engine; promote checks
// the file with it (promote may not import flow/operated).
func KnownEngine(name string) bool {
	_, ok := mflow.Describe(name)
	return ok
}

// HasPITR reports whether the engine archives WAL for point-in-time restore.
func HasPITR(name string) bool {
	i, _ := mflow.Describe(name)
	return i.PITR
}

// RevisionOf is the revision a new instance of an imported engine runs, "" for
// a built-in.
func RevisionOf(engine string) string { return mflow.RevisionOf(engine) }

// ImportedPublishes says some imported engine revision has output field.
func ImportedPublishes(field string) bool { return mflow.Published(field) }

// ImportedNames are the imported operator engines, sorted.
func ImportedNames() []string { return mflow.OutsideNames() }

// DescribeInstance is DescribeEngine for an existing instance.
func DescribeInstance(m store.OperatedInstance) (EngineInfo, bool) { return mflow.DescribeInstance(m) }

// InstanceImage is the image instance m runs when its tile names none.
func InstanceImage(m store.OperatedInstance) string {
	e, err := mflow.EngineOf(m)
	if err != nil {
		return ""
	}
	return e.Definition().Image
}

// InstanceOutputNames are the outputs a slice of instance m publishes, sorted.
func InstanceOutputNames(m store.OperatedInstance) []string {
	var out []string
	for _, b := range mflow.OutputsOf(m) {
		out = append(out, b.Name)
	}
	return out
}

// RefuseOverrides refuses what an instance of an imported engine may not set.
func RefuseOverrides(t store.Tile) error { return mflow.RefuseOverrides(t) }

// The phases a deploy of an operated tile reports through PhaseError.
const (
	PhaseStart     = "start"     // the rollout or the readiness wait failed
	PhasePooler    = "pooler"    // the instance runs, its pooler does not
	PhaseReconcile = "reconcile" // the instance runs, its extensions were not reconciled
)

// PhaseError says which step of a deploy failed. Its text is the wrapped
// error's, unchanged. An error that is no PhaseError came before the first
// container changed (preflight, preparing the spec, waiting for dependencies,
// pulling the pause image).
type PhaseError struct {
	Phase string
	Err   error
}

func (e *PhaseError) Error() string { return e.Err.Error() }
func (e *PhaseError) Unwrap() error { return e.Err }

// PhaseOf is the phase err carries, "" for an error that has none.
func PhaseOf(err error) string {
	var p *PhaseError
	if errors.As(err, &p) {
		return p.Phase
	}
	return ""
}

// CheckSettings refuses a stack file's settings for an engine before any
// instance exists: not a postgres instance, an owned name, an unusable value.
func CheckSettings(engine string, s map[string]string) error {
	return mflow.SettingsPlanError(engine, s)
}

// PGOfficial reports whether image is the stock postgres image; an empty image
// is the stock default. promote reaches it here (it may not import
// flow/operated).
func PGOfficial(image string) bool { return mflow.PGOfficial(image) }

// RecipeBuilt reports whether an ext_build column holds a recipe-built
// instance (a parsed record with a base and a ref; never a non-empty test).
func RecipeBuilt(extBuild string) bool { return mflow.RecipeBuilt(extBuild) }

// CheckExtNames refuses a name that is not an extension name (message 9).
func CheckExtNames(names []string) error { return mflow.CheckExtNames(names) }

// CheckPreload refuses a name that is not a startup module name (message 10).
func CheckPreload(names []string) error { return mflow.CheckPreload(names) }

// ExtMissing are the names a slice lists that its instance does not.
func ExtMissing(instanceList, sliceList []string) []string {
	return mflow.ExtMissing(instanceList, sliceList)
}

// ExtPlanError is a stack file's refusal of extensions or startup modules
// for an engine that has none, before any instance exists (message 11).
func ExtPlanError(engine string, preload, exts []string) error {
	if len(preload) == 0 && len(exts) == 0 {
		return nil
	}
	if info, _ := DescribeEngine(engine); !info.Extensions {
		return fmt.Errorf("%s has no extensions; only postgres does", engine)
	}
	return nil
}

// PGPick is the image and major a new postgres instance gets from the major
// and image a stack file names ("" and 0 = the newest supported).
func PGPick(major int, image string) (string, int, error) {
	return mflow.PGPick(major, image, time.Now())
}

// EngineImage is the image an operated tile with no image of its own runs.
func EngineImage(engine string) string { return InstanceImage(store.OperatedInstance{Engine: engine}) }

// OutputNames are the output names an engine publishes on a slice, sorted.
func OutputNames(engine string) []string { return mflow.OutputNames(engine) }

// EngineNames are the registered operated engines, sorted.
func EngineNames() []string { return mflow.Names() }

// EngineInfo is what layers above may know about an operated engine.
type EngineInfo = mflow.Info

// DefaultEngine is the engine a create dialog starts on.
const DefaultEngine = mflow.Default

// DescribeEngine is the named engine's facts, false for an unknown one.
func DescribeEngine(name string) (EngineInfo, bool) { return mflow.Describe(name) }

// ImageMajor is the postgres major an image tag names, 0 = none.
func ImageMajor(image string) int { return mflow.ImageMajor(image) }

// logf writes a line to the job log; a log write failing never fails a deploy.
func logf(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}
