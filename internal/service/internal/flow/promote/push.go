package promote

import (
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Event is one push, already verified: repo as sent, the branch name, the
// head commit, its message ("" = unknown) and the changed paths (nil =
// unknown, build everything).
type Event struct {
	Repo, Branch, Commit, Message string
	Changed                       []string
	// AuthorName and AuthorLogin credit the release ("" = unknown).
	AuthorName, AuthorLogin string
	// PR marks a pull request event, the only thing that builds a PR env.
	PR bool
	// PRNumber is the pull request's; with PR set only env pr-<n> is built.
	PRNumber int
	// Swap marks the job swapping before the release is cut (Run.Swap): a
	// newer push then waits instead of cancelling a cut release before its
	// promotes are queued. It errors when the job was superseded; Push stops.
	// nil = no job behind it. Never stored.
	Swap func() error `json:"-"`
}

// Push turns a push into a release: the config pin moves when the push is
// to the config repo, and every service tile of an env built from that
// branch whose repo and watch paths match is built. Returns the zero
// release when nothing followed from the push, and the envs that take it
// automatically (the caller promotes into those).
func (f *Flow) Push(
	ctx context.Context,
	stackID string,
	ev Event,
	log io.Writer,
) (store.Release, []store.Environment, error) {
	d := f.D
	st, err := d.Stacks.Get(ctx, stackID)
	if err != nil {
		return store.Release{}, nil, err
	}
	envs, err := d.Envs.List(ctx, stackID)
	if err != nil {
		return store.Release{}, nil, err
	}
	var from []store.Environment
	for _, e := range envs {
		if e.FromKind == environment.FromBranch && e.FromBranch == ev.Branch {
			if ev.PR && (e.Slug != "pr-"+strconv.Itoa(ev.PRNumber) || e.Type != environment.Ephemeral) {
				continue // a PR event builds its own env, never a static one on the same branch
			}
			if e.Type == environment.Ephemeral && !ev.PR {
				logf(log, "%s is a PR env; only its pull request events build it\n", e.Slug)
				continue
			}
			from = append(from, e)
		}
	}
	if len(from) == 0 {
		// a push to the very branch the stack file is read from, that no env
		// follows, is a mistake worth a failed push on the card (item 47)
		if !ev.PR && st.ConfigRepo != "" && NormalizeRepo(st.ConfigRepo) == NormalizeRepo(ev.Repo) && st.ConfigBranch == ev.Branch {
			return store.Release{}, nil, fmt.Errorf("no environment of %s follows branch %s, the branch its stack file is read from. Set an env's branch to %s in its Settings, Deploys", st.Slug, ev.Branch, ev.Branch)
		}
		logf(log, "no environment of %s follows branch %s; nothing to do\n", st.Slug, ev.Branch)
		return store.Release{}, nil, nil
	}
	repo := NormalizeRepo(ev.Repo)
	isConfig := st.ConfigRepo != "" && NormalizeRepo(st.ConfigRepo) == repo
	var pins []release.Pin
	rows, err := f.candidates(ctx, st, from, ev, isConfig, log)
	if err != nil {
		return store.Release{}, nil, err
	}
	// ponytail: the base is the first matching env's release; two envs on
	// one branch drifting apart on other pins is not reconciled here.
	base := deref(from[0].ReleaseID)
	if base == "" && from[0].BaseEnvID != nil {
		// A new PR env starts from what its base env runs.
		if be, err := d.Envs.Get(ctx, *from[0].BaseEnvID); err == nil {
			base = deref(be.ReleaseID)
		}
	}
	// Build on the newest release of this env's or the branch's line that is
	// built on what the env runs: a waiting release is carried, not skipped.
	runs := base
	if base, err = d.Releases.Newest(ctx, stackID, base, release.Lines(from[0])...); err != nil {
		return store.Release{}, nil, err
	}
	built := map[string]release.Pin{}
	if base != "" {
		if built, err = d.Releases.Pins(ctx, base); err != nil {
			return store.Release{}, nil, err
		}
	}
	// A config push moves the config pin only when the stack's own files
	// changed since the base release; a push that touched other stacks'
	// files makes no release here.
	pinned := isConfig && (from[0].ReleaseID == nil || f.configMoved(ctx, st, built[release.ConfigSlug].CommitSHA, ev.Commit, log))
	if isConfig && !pinned {
		logf(log, "%s: the push changed none of the stack's files; no config pin\n", st.Slug)
	}
	if pinned {
		pins = append(pins, release.Pin{
			Slug:      release.ConfigSlug,
			Repo:      st.ConfigRepo,
			Branch:    ev.Branch,
			CommitSHA: ev.Commit,
		})
	}
	onlyConfig := isConfig && configOnly(ev.Changed, st.ConfigPath)
	for _, t := range rows {
		if NormalizeRepo(t.GitURL) != repo || t.GitBranch != ev.Branch {
			continue
		}
		// A stack-file-only push, or one outside the watch paths, keeps the
		// tile's build; a tile with none yet (a new stack, a new tile) builds.
		if (onlyConfig || !watchMatch(tile.Lines(t.WatchPaths), ev.Changed)) && built[t.Slug].ImageID != nil {
			continue
		}
		if f.Build == nil {
			return store.Release{}, nil, fmt.Errorf("promote: no builder wired")
		}
		logf(log, "building %s at %s\n", t.Slug, short(ev.Commit))
		id, err := f.Build(ctx, st, t, ev.Commit, log)
		if err != nil {
			return store.Release{}, nil, fmt.Errorf("build %s: %w", t.Slug, err)
		}
		pins = append(pins, release.Pin{
			Slug:      t.Slug,
			Repo:      t.GitURL,
			Branch:    ev.Branch,
			CommitSHA: ev.Commit,
			ImageID:   &id,
		})
	}
	if len(pins) == 0 {
		return store.Release{}, nil, nil
	}
	if ev.Swap != nil {
		if err := ev.Swap(); err != nil {
			return store.Release{}, nil, err
		}
	}
	r, err := d.Releases.Derive(ctx, stackID, base, "push", release.BranchLine(ev.Branch), pins...)
	if err != nil {
		return store.Release{}, nil, err
	}
	// the push commit, its repo and message show on the release, whether or
	// not the config pin moved
	if r, err = d.Releases.SetCommit(ctx, r, ev.Commit, ev.Repo); err != nil {
		return store.Release{}, nil, err
	}
	if r, err = d.Releases.SetMessage(ctx, r, ev.Message); err != nil {
		return store.Release{}, nil, err
	}
	if r, err = d.Releases.SetAuthor(ctx, r, ev.AuthorName, ev.AuthorLogin); err != nil {
		return store.Release{}, nil, err
	}
	var auto []store.Environment
	for i, e := range from {
		if !e.Auto {
			continue
		}
		// A cut built on a release that waits is held, apart from pushes
		// stacking up on an auto env.
		envRuns := deref(e.ReleaseID)
		if i == 0 {
			envRuns = runs
		}
		on, held, err := d.Releases.Waits(ctx, stackID, base, envRuns, e.Auto)
		if err != nil {
			return store.Release{}, nil, err
		}
		if held {
			logf(log, "%s: release #%d builds on #%d which waits; not promoted automatically\n", e.Slug, r.Number, on.Number)
			continue
		}
		auto = append(auto, e)
	}
	return r, auto, nil
}

// candidates are the git-built tiles the push may build: the envs' live rows,
// and on a config push the rows the stack file at this commit asks for (so
// a tile added in this very commit gets its first build).
func (f *Flow) candidates(
	ctx context.Context,
	st store.Stack,
	envs []store.Environment,
	ev Event,
	isConfig bool,
	log io.Writer,
) ([]store.Tile, error) {
	seen := map[string]bool{}
	var out []store.Tile
	keep := func(t store.Tile) {
		if tile.Builds(t) && !seen[t.Slug] {
			seen[t.Slug] = true
			out = append(out, t)
		}
	}
	if isConfig && f.Config != nil {
		data, fetch, err := f.Config(ctx, st, ev.Commit, log)
		if err != nil {
			return nil, err
		}
		o, err := f.D.Orgs.Get(ctx, st.OrgID)
		if err != nil {
			return nil, err
		}
		r, err := Load(data, fetch, o.Slug)
		if err != nil {
			return nil, err
		}
		for _, e := range envs {
			re := r.Envs[e.Slug]
			for _, n := range slices.Sorted(maps.Keys(re.Tiles)) {
				keep(toRow(n, re.Tiles[n], st, e))
			}
		}
		return out, nil
	}
	for _, e := range envs {
		ts, err := f.D.Tiles.List(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			keep(t)
		}
	}
	return out, nil
}

// NormalizeRepo folds the spellings of one repo (https, ssh, scp-like,
// .git or not, any case) to host/owner/name.
func NormalizeRepo(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	for _, p := range []string{"https://", "http://", "ssh://", "git://"} {
		s = strings.TrimPrefix(s, p)
	}
	s = strings.TrimPrefix(s, "git@")
	s = strings.Replace(s, ":", "/", 1)
	return strings.Trim(s, "/")
}

// watchMatch: build when any changed path matches a watch regex and no
// "!" ignore. No watch list, or an unknown change list, always builds.
// ponytail: patterns compile per call; cache them if pushes get hot.
func watchMatch(watch, changed []string) bool {
	if len(watch) == 0 || len(changed) == 0 {
		return true
	}
	var in, out []*regexp.Regexp
	for _, w := range watch {
		neg := strings.HasPrefix(w, "!")
		re, err := regexp.Compile(strings.TrimPrefix(w, "!"))
		if err != nil {
			return true // tile.Validate refuses these; never skip a build over one
		}
		if neg {
			out = append(out, re)
		} else {
			in = append(in, re)
		}
	}
	return slices.ContainsFunc(changed, func(c string) bool {
		return (len(in) == 0 || anyMatch(in, c)) && !anyMatch(out, c)
	})
}

func anyMatch(rs []*regexp.Regexp, s string) bool {
	return slices.ContainsFunc(rs, func(r *regexp.Regexp) bool { return r.MatchString(s) })
}

// configOnly: every changed path is the stack file, so nothing rebuilds.
// An unknown change list is never config-only.
func configOnly(changed []string, path string) bool {
	if len(changed) == 0 {
		return false
	}
	path = strings.TrimPrefix(or(path, DefaultPath), "/")
	for _, c := range changed {
		if strings.TrimPrefix(c, "/") != path {
			return false
		}
	}
	return true
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// configMoved reports whether a config push from the base release's commit to
// to changed anything the stack reads: its own file, a file it includes, or a
// files: source of any tile. Compared by git object id, not by the webhook's
// changed list. When it cannot tell (no base commit, a commit the clone lacks,
// a file that does not parse, a git error) it says yes: a release too many is
// harmless, a missing one is invisible.
func (f *Flow) configMoved(ctx context.Context, st store.Stack, from, to string, log io.Writer) bool {
	if f.FileID == nil || f.Config == nil || from == "" {
		return true
	}
	differs := func(path string) bool {
		a, errA := f.FileID(ctx, st, from, path)
		b, errB := f.FileID(ctx, st, to, path)
		return errA != nil || errB != nil || a != b
	}
	if differs(or(st.ConfigPath, DefaultPath)) {
		return true
	}
	// The stack file is the same at both commits, so its include list is too.
	data, fetch, err := f.Config(ctx, st, to, log)
	if err != nil {
		return true
	}
	file, err := Parse(data)
	if err != nil || slices.ContainsFunc(file.Include, differs) {
		return true
	}
	o, err := f.D.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return true
	}
	r, err := Load(data, fetch, o.Slug)
	if err != nil {
		return true
	}
	for _, e := range r.Envs {
		for _, t := range e.Tiles {
			for _, l := range t.Files {
				src, _, err := tile.ParseFileMount(l)
				if err != nil || differs(src) {
					return true
				}
			}
		}
	}
	return false
}
