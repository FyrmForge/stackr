package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// connector.go holds the server connector verbs added by the server config
// work (the org's connector verbs stay in org.go) and the webhook fan-out of
// a server connector.

// ServerConnector is a connector with no org, as the admin sees it: who it
// is shared with besides. ShareAll wins over OrgIDs. The App private key
// never leaves the leaf.
type ServerConnector struct {
	store.Connector
	OrgIDs []string `json:"org_ids"`
}

func (o *Orchestrator) serverConnector(ctx context.Context, c store.Connector) (ServerConnector, error) {
	ids, err := o.conns.SharedOrgs(ctx, c.ID)
	if ids == nil {
		ids = []string{}
	}
	c.Settings = ""
	return ServerConnector{Connector: c, OrgIDs: ids}, err
}

// ServerConnectors lists the server connectors, config stripped.
func (o *Orchestrator) ServerConnectors(ctx context.Context) ([]ServerConnector, error) {
	cs, err := o.conns.ListServer(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ServerConnector, 0, len(cs))
	for _, c := range cs {
		sc, err := o.serverConnector(ctx, c)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, nil
}

// ServerConnectorInstallURL is the provider's install page for a server
// connection; "" while pending or for a kind with none.
func (o *Orchestrator) ServerConnectorInstallURL(ctx context.Context, id string) (string, error) {
	return o.conns.ServerInstallURL(ctx, id)
}

// ConnectorInstallBack is connection id's install page (orgID nil = a
// server one) whose return lands the browser on back, the panel path it
// is opened from; "" while pending or for a kind with none.
func (o *Orchestrator) ConnectorInstallBack(ctx context.Context, orgID *string, id, back string) (string, error) {
	var c store.Connector
	var err error
	if orgID == nil {
		c, err = o.conns.Server(ctx, id)
	} else {
		c, err = o.conns.Get(ctx, *orgID, id)
	}
	if err != nil {
		return "", err
	}
	return o.conns.Install(c, o.ReturnState(back)), nil
}

// ServerConnectorRepos is ConnectorRepos for a server connector.
func (o *Orchestrator) ServerConnectorRepos(ctx context.Context, id string) ([]Repo, error) {
	rs, err := o.conns.ServerRepos(ctx, id)
	o.failed(ctx, id, err)
	return rs, err
}

// ConnectorOrgID is the org owning connector id, nil for a server
// connector: where to send a browser back from a provider. Not an access
// check.
func (o *Orchestrator) ConnectorOrgID(ctx context.Context, id string) (*string, error) {
	return o.conns.OrgOf(ctx, id)
}

// SweepPendingConnectors deletes the connections whose provider never
// answered their setup within pendingTTL of its start. The node clients'
// tick runs it.
func (o *Orchestrator) SweepPendingConnectors(ctx context.Context, now time.Time) (int, error) {
	return o.conns.SweepPending(ctx, now.Add(-pendingTTL))
}

// ConnectorHookURL is where a provider must deliver connection id's events.
func (o *Orchestrator) ConnectorHookURL(ctx context.Context, id string) string {
	return o.appBase(ctx) + connectors.HookPath + id
}

// SyncConnectorHooks repoints every git connection's provider deliveries
// at the current panel URL, so ones made before a panel_domain change keep
// working. A failing one is logged and skipped; the errors come back
// joined.
func (o *Orchestrator) SyncConnectorHooks(ctx context.Context) error {
	return o.conns.SyncHooks(ctx, func(id string) string { return o.ConnectorHookURL(ctx, id) })
}

// RenameServerConnector renames a server connector (names are unique among
// them: the server file names its connectors).
func (o *Orchestrator) RenameServerConnector(ctx context.Context, id, name string) (ServerConnector, error) {
	c, err := o.conns.RenameServer(ctx, id, name)
	if err != nil {
		return ServerConnector{}, err
	}
	return o.serverConnector(ctx, c)
}

// DeleteServerConnector deletes a server connector, refused while a binding
// (the server file's, an org's or a stack's) names it. A registered kind's
// is removed as RemoveConnector does.
func (o *Orchestrator) DeleteServerConnector(ctx context.Context, id string) error {
	c, err := o.conns.Server(ctx, id)
	if err != nil {
		return err
	}
	// the Tailscale connection goes with its install: no half state is left
	if b, bound, err := o.tsBindingOf(ctx); err != nil {
		return err
	} else if bound && b.ConnectorID == id {
		if !o.ts.startRemoval(b.InstallID) {
			return errs.Conflictf("Tailscale is already being removed.")
		}
		_, err := o.removeConnectorInstall(ctx, nil, nil, b.InstallID, false, true)
		o.ts.endRemoval(b.InstallID, tsWhy(err, "The removal failed. Check the server log."))
		return err
	}
	if !connector.IsGit(c) {
		return o.RemoveConnector(ctx, nil, id)
	}
	if err := o.unbound(ctx, id); err != nil {
		return err
	}
	return o.conns.DeleteServer(ctx, id)
}

// StartDeleteServerConnector is DeleteServerConnector for a screen: the
// Tailscale connection's removal waits on the connector's cleanup (up to a
// minute), so it is marked as running here and goes on in the background, whatever
// the client does; started says so. Any other connector is deleted before it returns.
func (o *Orchestrator) StartDeleteServerConnector(ctx context.Context, id string) (started bool, err error) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID != id {
		return false, o.DeleteServerConnector(ctx, id)
	}
	if _, err := o.conns.Server(ctx, id); err != nil {
		return false, err
	}
	if !o.ts.startRemoval(b.InstallID) {
		return false, errs.Conflictf("Tailscale is already being removed.")
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		_, err := o.removeConnectorInstall(ctx, nil, nil, b.InstallID, false, true)
		o.ts.endRemoval(b.InstallID, tsWhy(err, "The removal failed. Check the server log."))
		if err != nil {
			slog.Warn("tailscale: removal", "err", err)
		}
	}()
	return true, nil
}

// unbound refuses while a binding names connector id.
func (o *Orchestrator) unbound(ctx context.Context, id string) error {
	bs, err := o.connectorBindings(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case len(bs) == 0:
		return nil
	case bs[0].orgID == "":
		return errs.Conflictf("%s binds to this connector; unbind it first.", bs[0].what)
	}
	c, err := o.store.Connectors.Get(ctx, id)
	if err != nil {
		return err
	}
	us, err := o.gitUsages(ctx, c)
	if err != nil {
		return err
	}
	us = slices.DeleteFunc(us, func(u Usage) bool { return u.Level == ScopeTile })
	if len(us) == 0 { // a binding whose org cannot read the connector any more
		return errs.Conflictf("%s binds to this connector; unbind it first.", bs[0].what)
	}
	return &InUse{Msg: "This connector is bound by", Tail: "; unbind it first.", Usages: us}
}

// ShareConnector sets who may use a server connector: none (orgIDs empty,
// all false, the default), the named orgs, or all of them. Admin only. A
// share is refused to revoke while a binding in that org names the connector.
// by is the caller: only a stackr admin (not an org-bound key) may share; nil
// is the server file's own apply.
func (o *Orchestrator) ShareConnector(
	ctx context.Context,
	by *Principal,
	id string,
	orgIDs []string,
	all bool,
) (ServerConnector, error) {
	if by != nil && (!by.Access.Admin || by.Access.KeyOrg != "") {
		return ServerConnector{}, errs.ErrNotFound
	}
	if _, err := o.conns.Server(ctx, id); err != nil {
		return ServerConnector{}, err
	}
	orgIDs = slices.Compact(slices.Sorted(slices.Values(orgIDs)))
	for _, oid := range orgIDs {
		if _, err := o.orgs.Get(ctx, oid); errors.Is(err, errs.ErrNotFound) {
			return ServerConnector{}, errs.Invalidf("org_ids", "No organization %q", oid)
		} else if err != nil {
			return ServerConnector{}, err
		}
	}
	bs, err := o.connectorBindings(ctx, id)
	if err != nil {
		return ServerConnector{}, err
	}
	for _, b := range bs {
		if b.orgID != "" && !all && !slices.Contains(orgIDs, b.orgID) {
			return ServerConnector{}, errs.Conflictf("%s binds to this connector; unbind it before revoking the share.", b.what)
		}
	}
	c, err := o.conns.SetShares(ctx, id, orgIDs, all)
	if err != nil {
		return ServerConnector{}, err
	}
	return o.serverConnector(ctx, c)
}

// MakeServerConnector moves org orgID's connector id up to the server,
// shared with that org, so one connector serves the server and the org. Its
// id stays, so every binding that names it (the org's file, its stacks)
// follows, and nothing is asked of the provider. Admin only: the route is
// mounted with connector.admin, so the verb does not check.
func (o *Orchestrator) MakeServerConnector(ctx context.Context, orgID, id string) (ServerConnector, error) {
	// A kind an org installed runs in a container its owner controls: other
	// orgs' traffic must not go through it.
	if row, err := o.store.Connectors.Get(ctx, id); err == nil && row.OrgID != nil && *row.OrgID == orgID {
		if _, err := o.kindFor(nil, row.Kind); err != nil {
			return ServerConnector{}, errs.Refusedf("This connection is of a connector the organization installed, so it cannot be moved to the server.")
		}
	}
	c, err := o.conns.MakeServer(ctx, orgID, id)
	if err := o.noted(ctx, err, securitylog.ConnectorServer, "connector", id, "org="+orgID); err != nil {
		return ServerConnector{}, err
	}
	return o.serverConnector(ctx, c)
}

// binding is one place that names a connector: orgID is the org it belongs
// to, "" for the server's own.
type binding struct{ orgID, what string }

// connectorBindings is everything that names connector id: the server file's
// binding, each org's config file, each stack's config repo.
func (o *Orchestrator) connectorBindings(ctx context.Context, id string) ([]binding, error) {
	var out []binding
	sb, err := o.ServerConfigBinding(ctx)
	if err != nil {
		return nil, err
	}
	if sb.ConnectorID == id {
		out = append(out, binding{what: "The server config file"})
	}
	ogs, err := o.orgs.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, og := range ogs {
		if og.ConfigConnectorID == id {
			what := fmt.Sprintf("The config file of organization %s", og.Slug)
			if og.ConfigRepo == "" {
				what = fmt.Sprintf("The repositories of organization %s", og.Slug)
			}
			out = append(out, binding{og.ID, what})
		}
		sts, err := o.stacks.List(ctx, og.ID)
		if err != nil {
			return nil, err
		}
		for _, st := range sts {
			if st.ConfigConnectorID == id {
				out = append(out, binding{og.ID, fmt.Sprintf("Stack %s/%s", og.Slug, st.Slug)})
			}
		}
	}
	return out, nil
}

// serverWebhook is a push or PR on a server connector's App: a push that
// lands on the server file's binding queues the server plan; then every org
// the connector is shared with gets what its own connector's delivery would
// (its org plan, its stacks that use the repo).
func (o *Orchestrator) serverWebhook(ctx context.Context, c store.Connector, d delivery) error {
	if d.ev.Push != nil {
		if _, err := o.queueServerPlan(ctx, c.ID, d.repo, d.branch, d.defaultBranch); err != nil {
			return err
		}
	}
	ids, err := o.sharedOrgIDs(ctx, c)
	if err != nil {
		return err
	}
	for _, orgID := range ids {
		if err := o.orgWebhook(ctx, orgID, d); err != nil {
			return err
		}
	}
	return nil
}

// sharedOrgIDs is the orgs allowed to read server connector c.
func (o *Orchestrator) sharedOrgIDs(ctx context.Context, c store.Connector) ([]string, error) {
	if !c.ShareAll {
		return o.conns.SharedOrgs(ctx, c.ID)
	}
	ogs, err := o.orgs.ListAll(ctx)
	ids := make([]string, 0, len(ogs))
	for _, og := range ogs {
		ids = append(ids, og.ID)
	}
	return ids, err
}

// delivery is a webhook event reduced to what the fan-out matches on. A PR
// has no branch or default branch; only a push plans a config file.
type delivery struct {
	ev                          connectors.Event
	repo, branch, defaultBranch string
}

// orgWebhook is what a delivery means for one org: its config file plan
// when a push lands on the org's binding, and a push or PR job per stack of
// the org that uses the repo.
func (o *Orchestrator) orgWebhook(ctx context.Context, orgID string, d delivery) error {
	if p := d.ev.Push; p != nil {
		if err := o.queueOrgPlan(ctx, orgID, d.repo, d.branch, d.defaultBranch); err != nil {
			return err
		}
	}
	sts, err := o.stacks.List(ctx, orgID)
	if err != nil {
		return err
	}
	for _, st := range sts {
		ok, err := o.usesRepo(ctx, st, d.repo)
		if ok && d.ev.Push != nil {
			ok, err = o.pushFollowed(ctx, st, d)
		}
		if err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		if p := d.ev.Push; p != nil {
			_, err = o.enqueuePush(ctx, pushJob{
				StackID: st.ID,
				Event: promote.Event{
					Repo:        d.repo,
					Branch:      d.branch,
					Commit:      p.Commit,
					Message:     p.Message,
					AuthorName:  p.AuthorName,
					AuthorLogin: p.AuthorLogin,
					Changed:     p.Changed,
				},
				DefaultBranch: p.DefaultBranch,
			})
		} else {
			pr := d.ev.PR
			_, err = o.enqueue(
				ctx,
				kindPR,
				prJob{
					StackID: st.ID,
					Action:  pr.Action,
					Number:  pr.Number,
					Repo:    d.repo,
					Head:    pr.Head,
					SHA:     pr.SHA,
					Base:    pr.Base,
					Fork:    pr.Fork,
				},
				"push:"+st.ID,
				"pr:"+st.ID+":"+strconv.Itoa(pr.Number),
			)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
