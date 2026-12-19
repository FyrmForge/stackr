package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (o *Orchestrator) Stacks(ctx context.Context, orgID string) ([]Stack, error) {
	return o.stacks.List(ctx, orgID)
}

func (o *Orchestrator) CreateStack(ctx context.Context, orgID, name, description string) (Stack, error) {
	return o.stacks.Create(ctx, orgID, name, description)
}

// RenameStack moves name and slug, the auto domains under the stack, and
// every slice target and allow entry that names it (carrySlug). warn names
// the references a stack file holds.
func (o *Orchestrator) RenameStack(ctx context.Context, id, name string) (Stack, []string, error) {
	st, err := o.stacks.Get(ctx, id)
	if err != nil {
		return st, nil, err
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return st, nil, err
	}
	was := st
	warn, err := o.renameCarrying(ctx, og.ID, 1, []string{og.Slug}, was.Slug, func(tx store.Tx) (string, error) {
		var err error
		st, err = stack.New(tx.Stacks).Rename(ctx, was, name)
		return st.Slug, err
	})
	if err != nil {
		return st, nil, err
	}
	ts, err := o.tiles.ListByStack(ctx, st.ID)
	if err != nil {
		return st, warn, err
	}
	held, err := o.refreshAutoHosts(ctx, ts)
	return st, append(warn, held...), err
}

// DeleteStack refuses while the stack has environments.
func (o *Orchestrator) DeleteStack(ctx context.Context, id string) error {
	es, err := o.envs.List(ctx, id)
	if err != nil {
		return err
	}
	if len(es) > 0 {
		return errs.Conflictf("Remove this stack's environments first.")
	}
	if err := o.stacks.Delete(ctx, id); err != nil {
		return err
	}
	o.dropStackClones(id)
	o.cancelWaiting(ctx, func(j Job) bool {
		var p struct {
			HostAccess *hostAccess `json:"host_access"`
		}
		return json.Unmarshal([]byte(j.Payload), &p) == nil && p.HostAccess != nil && p.HostAccess.Stack == id
	})
	return o.noted(ctx, nil, securitylog.StackDelete, "stack", id, "")
}

const kindStackTeardown jobs.Kind = "stack-teardown"

type stackJob struct {
	StackID string `json:"stack_id"`
}

// TeardownStack queues one job that removes every tile, then every env,
// then the stack. confirm must be the stack's slug: the caller typed it.
// Volumes are kept, as env delete keeps them. A stack with no envs goes at
// once and the Job is zero.
func (o *Orchestrator) TeardownStack(ctx context.Context, id, confirm string) (Job, error) {
	st, err := o.stacks.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	if confirm != st.Slug {
		return Job{}, errs.Invalidf("confirm", "Type the stack's slug, %s, to remove it and everything in it.", st.Slug)
	}
	lock := []string{"stack:" + id}
	es, err := o.envs.List(ctx, id)
	if err != nil {
		return Job{}, err
	}
	if len(es) == 0 { // nothing runs: gone now, no job
		return Job{}, o.DeleteStack(ctx, id)
	}
	for _, e := range es {
		lock = append(lock, "env:"+e.ID)
	}
	ts, err := o.tiles.ListByStack(ctx, id)
	if err != nil {
		return Job{}, err
	}
	lock = append(lock, ids(ts)...)
	return o.enqueue(ctx, kindStackTeardown, stackJob{StackID: id}, lock...)
}

// runStackTeardown is the "stack-teardown" job: each env's tiles go as a
// tile delete takes them, then the env, then the stack.
func (o *Orchestrator) runStackTeardown(ctx context.Context, r *jobs.Run, p stackJob) error {
	es, err := o.envs.List(ctx, p.StackID)
	if err != nil {
		return err
	}
	for _, e := range es {
		ectx, err := o.withEnvNode(tearingDown(ctx), e)
		if err != nil {
			return err
		}
		ts, err := o.tiles.List(ectx, e.ID)
		if err != nil {
			return err
		}
		if len(ts) > 0 {
			if err := o.removeStandbysOf(ectx, ts); err != nil {
				return err
			}
			if err := o.removeTiles(ectx, e, ts, r.Log); err != nil {
				return err
			}
			for _, t := range ts {
				if err := o.dropTileGrant(ectx, t); err != nil {
					return err
				}
				o.cancelWaitingTile(ectx, t.ID)
			}
			if err := o.dropRuns(ids(ts)); err != nil {
				return err
			}
		}
		if err := o.DeleteEnv(ctx, e.ID); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(r.Log, "removed environment %s and %d tile(s)\n", e.Name, len(ts))
	}
	o.sched.Reload(ctx)
	if err := o.DeleteStack(ctx, p.StackID); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(r.Log, "removed the stack")
	return o.sync.Sync(ctx)
}

// removeStandbysOf removes every standby of the operated tiles in ts, as a
// cascade must: a plain delete refuses while one exists. Every instance is
// checked first, so a database still serving a slice outside ts refuses with
// its standbys intact.
func (o *Orchestrator) removeStandbysOf(ctx context.Context, ts []store.Tile) error {
	inTs := make(map[string]bool, len(ts))
	for _, t := range ts {
		inTs[t.ID] = true
	}
	var insts []store.OperatedInstance
	for _, t := range ts {
		m, err := o.operated.GetByTile(ctx, t.ID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		ps, err := o.operated.ByInstance(ctx, m.ID)
		if err != nil {
			return err
		}
		for _, p := range ps {
			if !inTs[p.TileID] {
				return errs.Conflictf("A slice still lives on %s. Delete its slice tile first.", t.Slug)
			}
		}
		insts = append(insts, m)
	}
	for _, m := range insts {
		ms, err := o.members.List(ctx, m.ID)
		if err != nil {
			return err
		}
		for _, sb := range ms {
			if sb.Role != opmember.Replica {
				continue
			}
			if err := o.RemoveStandby(ctx, sb.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// noRepoCreds refuses a repo URL that carries a token or password
// (https://token@host/..., ssh://user:pw@host/...): it would be echoed in
// plans and job logs. A connector holds the credential. A bare ssh user
// (user@host:path, ssh://user@host/path) is not a secret and stays.
func noRepoCreds(repo string) error {
	u, err := url.Parse(strings.TrimSpace(repo))
	if err != nil || u.User == nil {
		return nil
	}
	if _, pw := u.User.Password(); pw || u.Scheme == "http" || u.Scheme == "https" {
		return errs.Invalidf("repo", "Leave the user and token out of the URL; connect the host instead.")
	}
	return nil
}

// StackBindingConnectors preserves the current option on the binding form.
func (o *Orchestrator) StackBindingConnectors(ctx context.Context, id string) ([]Connector, error) {
	st, err := o.stacks.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	cs, err := o.conns.ListConnected(ctx, st.OrgID)
	if err != nil {
		return nil, err
	}
	return o.includeSavedConnector(ctx, st.OrgID, st.ConfigConnectorID, cs)
}

// SetConfigRepo points the stack at its stackr-compose.yml (config-as-code).
func (o *Orchestrator) SetConfigRepo(ctx context.Context, id, connectorID, repo, branch, path string) (Stack, error) {
	st, err := o.stacks.Get(ctx, id)
	if err != nil {
		return st, err
	}
	if err := noRepoCreds(repo); err != nil {
		return st, err
	}
	if connectorID != "" && repo != "" {
		if _, err := o.conns.UsableFor(ctx, st.OrgID, connectorID, o.repoURL(ctx, repo)); err != nil {
			return st, err // another org's connector is not there
		}
	}
	repo = o.repoURL(ctx, repo)
	if repo == "" {
		connectorID = ""
	}
	err = o.connectorBindingWrite(ctx, connectorID, func(tx store.Tx) error {
		var err error
		st, err = stack.New(tx.Stacks).SetConfigRepo(ctx, st, connectorID, repo, branch, path)
		return err
	})
	return st, err
}

// SetStackSettings writes the stack's settings blob and redeploys its
// running tiles (B34).
func (o *Orchestrator) SetStackSettings(ctx context.Context, id, blob string) (Stack, error) {
	st, err := o.stacks.Get(ctx, id)
	if err != nil {
		return st, err
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return st, err
	}
	above, err := o.levelsAbove(ctx, og.Settings)
	if err != nil {
		return st, err
	}
	if err := errors.Join(o.checkBlobLimits(ctx, blob), checkProtect(above, st.Settings, blob),
		o.checkInternetRung(ctx, above, st.Settings, blob)); err != nil {
		return st, err
	}
	was := st.Settings
	ts, err := o.tiles.ListByStack(ctx, id)
	if err != nil {
		return st, err
	}
	if setsNone(was, blob) {
		if err := o.checkClosable(ctx, ts); err != nil {
			return st, err
		}
	}
	before, err := o.closedMap(ctx, ts)
	if err != nil {
		return st, err
	}
	if st, err = o.stacks.SetSettings(ctx, st, blob); err != nil {
		return st, err
	}
	if opensInternet(was, blob) {
		if err := o.grantWidened(ctx, hostgrant.InternetOpen, ts...); err != nil {
			return st, err
		}
	}
	return st, o.afterRungSave(ctx, was, blob, ts, before, func() error { return o.redeployRunning(ctx, ts) })
}

// Webhook delivery errors, re-exported for handlers.
var (
	ErrBadSignature = connectors.ErrBadSignature
	ErrBadPayload   = connectors.ErrBadPayload
)

// Webhook takes one provider delivery for a connection, its Git source
// checking and decoding it: a push queues a push job per stack of the org
// that uses the repo, and a plan of the org's config file when it lands on
// the org's binding; a pull request queues a PR-env job. A server
// connector's delivery queues the server plan when it lands on the server
// file's binding, then does the same for every org the connector is shared
// with (serverWebhook).
// The caller maps ErrBadSignature to 401 and ErrBadPayload to 400.
func (o *Orchestrator) Webhook(ctx context.Context, connectorID string, header http.Header, body []byte) error {
	c, ev, err := o.conns.Hook(ctx, connectorID, header, body)
	if err != nil {
		return err
	}
	d := delivery{ev: ev}
	switch {
	case ev.Push != nil:
		d.repo, d.branch, d.defaultBranch = ev.Push.Repo, ev.Push.Branch, ev.Push.DefaultBranch
	case ev.PR != nil:
		d.repo = ev.PR.Repo
	default:
		return nil
	}
	if c.OrgID == nil {
		return o.serverWebhook(ctx, c, d)
	}
	return o.orgWebhook(ctx, *c.OrgID, d)
}

// enqueuePush queues a push job; a newer push of the same stack, repo and
// branch supersedes a queued one.
func (o *Orchestrator) enqueuePush(ctx context.Context, p pushJob) (Job, error) {
	return o.enqueue(
		ctx,
		kindPush,
		p,
		"push:"+p.StackID,
		"push:"+p.StackID+":"+promote.NormalizeRepo(p.Event.Repo)+"@"+p.Event.Branch,
	)
}

// pushFollowed: a push to d.branch has work in st when one of its static
// envs builds from that branch, or it lands on the config repo's branch
// (the stack file's ladder may make envs). Anything else would queue a job
// that only logs "nothing to do".
func (o *Orchestrator) pushFollowed(ctx context.Context, st store.Stack, d delivery) (bool, error) {
	if st.ConfigRepo != "" && promote.NormalizeRepo(st.ConfigRepo) == promote.NormalizeRepo(d.repo) &&
		d.branch == cmp.Or(st.ConfigBranch, d.defaultBranch) {
		return true, nil
	}
	envs, err := o.envs.List(ctx, st.ID)
	return slices.ContainsFunc(envs, func(e store.Environment) bool {
		return e.Type != environment.Ephemeral && e.FromKind == environment.FromBranch && e.FromBranch == d.branch
	}), err
}

// usesRepo: the stack's config repo or any of its tiles builds from repo.
func (o *Orchestrator) usesRepo(ctx context.Context, st store.Stack, repo string) (bool, error) {
	key := promote.NormalizeRepo(repo)
	if st.ConfigRepo != "" && promote.NormalizeRepo(st.ConfigRepo) == key {
		return true, nil
	}
	ts, err := o.tiles.ListByStack(ctx, st.ID)
	if slices.ContainsFunc(ts,
		func(t store.Tile) bool { return t.GitURL != "" && promote.NormalizeRepo(t.GitURL) == key }) {
		return true, nil
	}
	return false, err
}

// StackSetup is the new-stack dialog's answers: a name, then either a
// config repo to bind (Config) or the first environment.
type StackSetup struct {
	Name                          string
	Config                        bool
	Connector, Repo, Branch, Path string
	Env, EnvBranch                string
}

// CreateStackSetup makes the stack and its first step: the config repo
// bound, or the first env made from a branch. A refusal after the stack
// exists removes it again, so the dialog can be sent once more as it was.
func (o *Orchestrator) CreateStackSetup(ctx context.Context, by *Principal, orgID string, in StackSetup) (Stack, error) {
	switch {
	case !in.Config && strings.TrimSpace(in.Env) == "":
		return Stack{}, errs.Invalidf("env", "Name the first environment.")
	case in.Config && strings.TrimSpace(in.Repo) == "":
		return Stack{}, errs.Invalidf("repo", "Pick the repo that holds the config.")
	}
	if !in.Config {
		st, err := o.CreateStack(ctx, orgID, in.Name, "")
		if err != nil {
			return Stack{}, err
		}
		if err = o.JoinsLockedTier(ctx, by, st.ID, in.Env, ""); err == nil {
			_, err = o.CreateEnv(ctx, st.ID, in.Env, EnvSpec{Type: "static", FromKind: "branch", FromBranch: in.EnvBranch})
		}
		if err != nil {
			_ = o.DeleteStack(ctx, st.ID)
			if inv, ok := errs.IsInvalid(err); ok {
				field := map[string]string{"name": "env", "branch": "env_branch"}[inv.Field]
				if field != "" {
					return Stack{}, errs.Invalidf(field, "%s", inv.Msg)
				}
			}
			return Stack{}, err
		}
		return st, nil
	}
	st, err := o.CreateStack(ctx, orgID, in.Name, "")
	if err != nil || !in.Config {
		return st, err
	}
	if st, err = o.SetConfigRepo(ctx, st.ID, in.Connector, in.Repo, in.Branch, in.Path); err != nil {
		_ = o.DeleteStack(ctx, st.ID)
		return Stack{}, err
	}
	return st, nil
}

// SoleEnv is the stack's one environment when its page should open straight
// into it: one env, and no way for another to appear. PR envs come only from
// a stack file, so a stack with a config repo is never folded (reading the
// file on every page load is too dear).
func (o *Orchestrator) SoleEnv(ctx context.Context, stackID string) (Environment, bool) {
	st, err := o.stacks.Get(ctx, stackID)
	if err != nil || st.ConfigRepo != "" {
		return Environment{}, false
	}
	es, err := o.envs.List(ctx, stackID)
	if err != nil || len(es) != 1 {
		return Environment{}, false
	}
	return es[0], true
}
