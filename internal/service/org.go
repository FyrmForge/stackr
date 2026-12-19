package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/auth"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/credential"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	OrgMember      = store.OrgMember
	Invite         = store.Invite
	Credential     = store.Credential
	CredentialSpec = credential.Spec
	Connector      = store.Connector
	Repo           = connectors.Repo
)

// DraftOrgName is what an org is called until setup names it; SetupConfig
// and SetupUI are the setup wizard's branches.
const (
	DraftOrgName = org.DraftName
	SetupConfig  = org.SetupConfig
	SetupUI      = org.SetupUI
)

// Orgs is what the user belongs to; AllOrgs is every org (admin).
func (o *Orchestrator) Orgs(ctx context.Context, userID string) ([]Org, error) {
	return o.orgs.ListForUser(ctx, userID)
}

func (o *Orchestrator) AllOrgs(ctx context.Context) ([]Org, error) { return o.orgs.ListAll(ctx) }

// CreateOrg returns the caller's draft org, made on first ask; RenameOrg and
// FinishOrg complete it.
func (o *Orchestrator) CreateOrg(ctx context.Context, userID string) (Org, error) {
	return o.orgs.StartDraft(ctx, userID)
}

// CreateNamedOrg makes, names and finishes an org in one go. A refused name
// leaves nothing behind. It never touches the caller's wizard draft.
func (o *Orchestrator) CreateNamedOrg(ctx context.Context, userID, name string) (Org, error) {
	og, err := o.orgs.NewDraft(ctx, userID)
	if err != nil {
		return og, err
	}
	if og, _, err = o.RenameOrg(ctx, og.ID, name); err == nil { // a new org has no references
		og, err = o.FinishOrg(ctx, og.ID)
	}
	if err != nil {
		if derr := o.orgs.Delete(context.WithoutCancel(ctx), og, 0); derr != nil {
			err = errors.Join(err, derr)
		}
	}
	return og, err
}

// SetOrgSetupMode picks the setup wizard's branch. By hand drops the
// config binding, and the plan waiting on it is rejected (v0 SetupMode).
func (o *Orchestrator) SetOrgSetupMode(ctx context.Context, orgID, mode string) (Org, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, err
	}
	if og, err = o.orgs.SetSetupMode(ctx, og, mode); err != nil || mode != SetupUI {
		return og, err
	}
	return o.SetOrgConfigRepo(ctx, og.ID, "", "", "", "", false)
}

// RenameOrg moves name and slug, the auto domains under the org, and every
// allow entry that leads with it (carrySlug); the squat check reads every
// domain's org. warn names the references a stack file holds.
func (o *Orchestrator) RenameOrg(ctx context.Context, orgID, name string) (Org, []string, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, nil, err
	}
	claims, err := o.claims(ctx)
	if err != nil {
		return og, nil, err
	}
	// Registry rights are keyed on the slug: one that still has images under
	// it (a deleted org's, or this org's before an earlier rename) stays taken.
	if s := slug.Make(name); s != "" && s != og.Slug && o.cfg.FakeHost == "" { // a fake host has no registry
		held, err := o.regs.Holds(ctx, s)
		if err != nil {
			return og, nil, err
		}
		if held {
			return og, nil, errs.Invalidf("name", "The registry still holds images under %q, so this name is not available.", s)
		}
	}
	was := og
	// allow entries lead with the org slug; a stack file's come back as warnings
	warn, err := o.renameCarrying(ctx, og.ID, 0, nil, was.Slug, func(tx store.Tx) (string, error) {
		var err error
		og, err = org.New(tx.Orgs, tx.OrgMembers, tx.Invites).Rename(ctx, was, name, claims)
		return og.Slug, err
	})
	if err != nil {
		return og, nil, err
	}
	ts, err := o.scopeTiles(ctx, ParamScope{Kind: "org", ID: og.ID})
	if err != nil {
		return og, warn, err
	}
	held, err := o.refreshAutoHosts(ctx, ts)
	return og, append(warn, held...), err
}

// SetOrgSettings writes the org's rung of the defaults cascade and
// redeploys the running tiles of every stack in the org (B34).
func (o *Orchestrator) SetOrgSettings(ctx context.Context, orgID, blob string) (Org, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, err
	}
	above, err := o.levelsAbove(ctx)
	if err != nil {
		return og, err
	}
	if err := errors.Join(o.checkBlobLimits(ctx, blob), checkProtect(above, og.Settings, blob),
		o.checkInternetRung(ctx, above, og.Settings, blob)); err != nil {
		return og, err
	}
	was := og.Settings
	ts, err := o.scopeTiles(ctx, ParamScope{Kind: "org", ID: orgID})
	if err != nil {
		return og, err
	}
	if setsNone(was, blob) {
		if err := o.checkClosable(ctx, ts); err != nil {
			return og, err
		}
	}
	before, err := o.closedMap(ctx, ts)
	if err != nil {
		return og, err
	}
	if og, err = o.orgs.SetSettings(ctx, og, blob); err != nil {
		return og, err
	}
	if opensInternet(was, blob) {
		if err := o.grantWidened(ctx, hostgrant.InternetOpen, ts...); err != nil {
			return og, err
		}
	}
	return og, o.afterRungSave(ctx, was, blob, ts, before, func() error {
		return o.redeployScope(ctx, ParamScope{Kind: "org", ID: orgID})
	})
}

// SetOrgEnvColors writes the org's env colours (a JSON object of env slug
// to colour) and redeploys the org's running tiles, as SetOrgSettings does.
// ponytail: a colour never reaches a container, so the redeploy restarts
// for nothing; the step 7 task asks for it. Drop it once that is settled.
func (o *Orchestrator) SetOrgEnvColors(ctx context.Context, orgID, colors string) (Org, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, err
	}
	if og, err = o.orgs.SetEnvColors(ctx, og, colors); err != nil {
		return og, err
	}
	return og, o.redeployScope(ctx, ParamScope{Kind: "org", ID: orgID})
}

// FinishOrg completes setup, and gives an org with no domain resource of its
// own the undeclared <slug>.<instance host> (v0's ensureDefaultDomain).
func (o *Orchestrator) FinishOrg(ctx context.Context, orgID string) (Org, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, err
	}
	if og, err = o.orgs.SetupDone(ctx, og); err != nil {
		return og, err
	}
	return og, o.domainres.EnsureOrg(ctx, og.ID, og.Slug)
}

// DeleteOrg refuses while it has stacks, and the last org (leaf/org).
func (o *Orchestrator) DeleteOrg(ctx context.Context, orgID string) error {
	defer o.xinst.lock(&orgID)()
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return err
	}
	sts, err := o.stacks.List(ctx, orgID)
	if err != nil {
		return err
	}
	installs, err := o.extconn.ListByOrg(ctx, orgID)
	if err != nil {
		return err
	}
	for _, install := range installs {
		if err := o.connectorLifecycleAvailable(ctx, install.ID); err != nil {
			return err
		}
		if extmanifest.DeclaresLifecycle([]byte(install.Manifest)) {
			return errs.Conflictf("Remove the org's lifecycle connectors first.")
		}
	}
	if err := orgConnectionsAvailable(ctx, o.store.Connectors, o.connectorLifecycle, orgID); err != nil {
		return err
	}
	// The slug is free once the org is gone: its images must not pass to the
	// next org that takes it. Purged first, so a failure leaves the org intact
	// and the delete retryable; a partial purge costs only rebuildable images.
	if o.cfg.FakeHost == "" { // a fake host has no registry
		if err := o.regs.PurgeOrg(ctx, og.Slug); err != nil {
			return err
		}
	}
	if err := o.store.Tx(ctx, func(tx store.Tx) error {
		if err := orgConnectionsAvailable(ctx, tx.Connectors, connectorlifecycle.New(tx.ConnectorLifecycleRuns), orgID); err != nil {
			return err
		}
		return org.New(tx.Orgs, tx.OrgMembers, tx.Invites).Delete(ctx, og, len(sts))
	}); err != nil {
		return err
	}
	o.dropClone("orgconfig-" + og.ID)
	// The org's builder and its cache go from every node. Best effort: the
	// org is gone either way, and a missed node's builder is just idle.
	if err := o.eachNode(ctx, func(ctx context.Context, _ store.Node) error {
		return o.docker.RemoveBuilder(ctx, image.BuilderFor(og.ID))
	}); err != nil {
		slog.Warn("org delete: remove builders", "org", og.ID, "err", err)
	}
	return o.noted(ctx, nil, securitylog.OrgDelete, "org", orgID, "slug="+og.Slug)
}

// An org may own an account of an install that belongs to the server. Its
// settings must survive an upgrade of that install too.
func orgConnectionsAvailable(ctx context.Context, conns store.ConnectorStore, lifecycle *connectorlifecycle.Leaf, orgID string) error {
	rows, err := conns.ListByOrg(ctx, orgID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		id, installed := strings.CutPrefix(row.Kind, connectorKindPrefix)
		if !installed {
			continue
		}
		if _, err := lifecycle.Active(ctx, id); err == nil {
			return errConnectorLifecycleActive
		} else if !errors.Is(err, errs.ErrNotFound) {
			return err
		}
	}
	return nil
}

// claims is every host with its org: tile domains, and org and stack domain
// resources.
func (o *Orchestrator) claims(ctx context.Context) ([]org.Claim, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []org.Claim
	for _, d := range ds {
		t, err := o.tiles.Get(ctx, d.TileID)
		if err != nil {
			return nil, err
		}
		st, err := o.stacks.Get(ctx, t.StackID)
		if err != nil {
			return nil, err
		}
		out = append(out, org.Claim{Host: d.Host, OrgID: st.OrgID})
	}
	rs, err := o.domainres.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		switch {
		case r.OrgID != nil:
			out = append(out, org.Claim{Host: r.Host, OrgID: *r.OrgID})
		case r.StackID != nil:
			st, err := o.stacks.Get(ctx, *r.StackID)
			if err != nil {
				return nil, err
			}
			out = append(out, org.Claim{Host: r.Host, OrgID: st.OrgID})
		}
	}
	return out, nil
}

// Roles is every role a member or an invite can hold, in the pickers'
// order.
func (o *Orchestrator) Roles() []string { return org.AssignableRoles() }

// Member is a member row with the user's email, so a list names people.
type Member struct {
	OrgMember
	Email string `json:"email"`
}

func (o *Orchestrator) Members(ctx context.Context, orgID string) ([]Member, error) {
	ms, err := o.orgs.Members(ctx, orgID)
	if err != nil {
		return nil, err
	}
	us, err := o.users.List(ctx)
	if err != nil {
		return nil, err
	}
	email := make(map[string]string, len(us))
	for _, u := range us {
		email[u.ID] = u.Email
	}
	out := make([]Member, len(ms))
	for i, m := range ms {
		out[i] = Member{OrgMember: m, Email: email[m.UserID]}
	}
	return out, nil
}

// MemberNames maps user id to display name for the members of the orgs, for
// a list that says who did something. A member with no name is left out,
// never shown by email.
func (o *Orchestrator) MemberNames(ctx context.Context, orgIDs ...string) (map[string]string, error) {
	member := map[string]bool{}
	for _, id := range orgIDs {
		ms, err := o.orgs.Members(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			member[m.UserID] = true
		}
	}
	us, err := o.users.List(ctx) // one read for every member's name
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, u := range us {
		if member[u.ID] && u.Name != "" {
			out[u.ID] = u.Name
		}
	}
	return out, nil
}

// SetRole changes a member's role; a drop below write closes their access
// in that org (B16).
func (o *Orchestrator) SetRole(ctx context.Context, orgID, userID, role string) error {
	from, err := o.orgs.SetRole(ctx, orgID, userID, role)
	if err != nil {
		return err
	}
	if closeIt, scope := authz.StandingChanged(orgID, from, role); closeIt {
		err = o.users.CloseAccess(ctx, userID, scope)
	}
	return o.noted(ctx, err, securitylog.MemberRole, "user", userID, "org="+orgID+" "+from+" -> "+role)
}

// Invite makes a single-use invite link token (the invite id).
func (o *Orchestrator) Invite(ctx context.Context, orgID, email, role, by string) (Invite, error) {
	ms, err := o.orgs.Members(ctx, orgID)
	if err != nil {
		return Invite{}, err
	}
	member := false
	for _, m := range ms {
		if u, err := o.users.Get(ctx, m.UserID); err == nil && strings.EqualFold(u.Email, email) {
			member = true
		}
	}
	i, err := o.orgs.Invite(ctx, orgID, email, role, by, member, time.Now())
	if err != nil {
		return i, err
	}
	inviter := ""
	if u, err := o.users.Get(ctx, by); err == nil {
		inviter = whoName(u)
	}
	if og, err := o.orgs.Get(ctx, orgID); err == nil && o.inviteMailOK(orgID, time.Now()) {
		i.Mailed = o.sendMail(ctx, mailAddr("", i.Email), "invite", o.inviteMail(ctx, inviter, og.Name, i))
	}
	return i, nil
}

const (
	inviteMailsPerOrg = 20
	inviteMailWindow  = time.Hour
)

// inviteMailOK counts one invite mail against orgID's allowance and says
// whether it may go. Past it the invite is still made and its link shown;
// only the email is skipped. Counted in memory, per process.
func (o *Orchestrator) inviteMailOK(orgID string, now time.Time) bool {
	o.inviteMu.Lock()
	defer o.inviteMu.Unlock()
	if o.inviteMails == nil {
		o.inviteMails = map[string][]time.Time{}
	}
	recent := slices.DeleteFunc(o.inviteMails[orgID], func(t time.Time) bool { return now.Sub(t) >= inviteMailWindow })
	if len(recent) >= inviteMailsPerOrg {
		o.inviteMails[orgID] = recent
		return false
	}
	o.inviteMails[orgID] = append(recent, now)
	return true
}

// RevokeInvite kills an invite link before it is used; the caller holds
// member.manage, as for Invite.
func (o *Orchestrator) RevokeInvite(ctx context.Context, orgID, id string) error {
	return o.orgs.RevokeInvite(ctx, orgID, id)
}

func (o *Orchestrator) Invites(ctx context.Context, orgID string) ([]Invite, error) {
	return o.orgs.Invites(ctx, orgID)
}

// PendingInvites are the org's invites not yet used or expired.
func (o *Orchestrator) PendingInvites(ctx context.Context, orgID string) ([]Invite, error) {
	return o.orgs.Pending(ctx, orgID, time.Now())
}

// LookupInvite is the invite behind a link, refused when used or expired.
func (o *Orchestrator) LookupInvite(ctx context.Context, token string) (Invite, error) {
	return o.orgs.Lookup(ctx, token, time.Now())
}

// AcceptInvite joins an existing account: the burn and the join are one
// transaction (B14, B15).
func (o *Orchestrator) AcceptInvite(ctx context.Context, token, userID string) error {
	u, err := o.users.Get(ctx, userID)
	if err != nil {
		return err
	}
	return o.store.Tx(ctx, func(tx store.Tx) error {
		_, err := org.New(tx.Orgs, tx.OrgMembers, tx.Invites).Accept(ctx, token, u.ID, u.Email, time.Now())
		return err
	})
}

// RegisterInvited creates the account and joins through the invite in one
// transaction, then opens a session.
func (o *Orchestrator) RegisterInvited(
	ctx context.Context,
	token, email, password, name string,
) (*auth.Session, error) {
	hash, err := user.HashPassword(password)
	if err != nil {
		return nil, err
	}
	var id string
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		u, err := user.New(tx.Users, tx.Sessions, tx.APIKeys).Register(ctx, email, hash, name)
		if err != nil {
			return err
		}
		id = u.ID
		_, err = org.New(tx.Orgs, tx.OrgMembers, tx.Invites).Accept(ctx, token, u.ID, u.Email, time.Now())
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.sessions.CreateSession(ctx, id, nil)
}

// ---- registry credentials ----

func (o *Orchestrator) Credentials(ctx context.Context, orgID string) ([]Credential, error) {
	return o.creds.List(ctx, orgID)
}

func (o *Orchestrator) CreateCredential(ctx context.Context, orgID string, s CredentialSpec) (Credential, error) {
	return o.creds.Create(ctx, orgID, s)
}

func (o *Orchestrator) UpdateCredential(ctx context.Context, orgID, id string, s CredentialSpec) (Credential, error) {
	return o.creds.Update(ctx, orgID, id, s)
}

func (o *Orchestrator) DeleteCredential(ctx context.Context, orgID, id string) error {
	return o.creds.Delete(ctx, orgID, id)
}

// ---- git connectors ----

func (o *Orchestrator) Connectors(ctx context.Context, orgID string) ([]Connector, error) {
	return o.conns.List(ctx, orgID)
}

// ConnectorInstallURL is the provider's install page for the connection;
// "" while pending.
func (o *Orchestrator) ConnectorInstallURL(ctx context.Context, orgID, id string) (string, error) {
	return o.conns.InstallURL(ctx, orgID, id)
}

// ConnectorRepos asks the provider what the connection may read (the
// install check): empty means not installed yet, or installed on no repos.
func (o *Orchestrator) ConnectorRepos(ctx context.Context, orgID, id string) ([]Repo, error) {
	rs, err := o.conns.Repos(ctx, orgID, id)
	o.failed(ctx, id, err)
	return rs, err
}

// ConnectorBranches is repo's branches as connector id sees them.
func (o *Orchestrator) ConnectorBranches(ctx context.Context, orgID, id, repo string) ([]string, error) {
	return o.conns.RepoBranches(ctx, orgID, id, repo)
}

// ConnectorYAMLFiles is repo's YAML files at ref as connector id sees them.
func (o *Orchestrator) ConnectorYAMLFiles(ctx context.Context, orgID, id, repo, ref string) ([]string, error) {
	return o.conns.RepoYAMLFiles(ctx, orgID, id, repo, ref)
}

// ConnectedConnectors is the org's git connectors whose setup finished.
func (o *Orchestrator) ConnectedConnectors(ctx context.Context, orgID string) ([]Connector, error) {
	return o.conns.ListConnected(ctx, orgID)
}

// ConfigConnectors is the connectors the org may pick: those that serve the
// config repo's host when one is bound, else all connected ones.
func (o *Orchestrator) ConfigConnectors(ctx context.Context, orgID string) ([]Connector, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	cs, err := o.conns.ListConnected(ctx, orgID)
	if err != nil || og.ConfigRepo == "" {
		return cs, err
	}
	host := connector.Host(o.repoURL(ctx, og.ConfigRepo))
	return slices.DeleteFunc(cs, func(c Connector) bool { return strings.ToLower(c.Host) != host }), nil
}

// OrgBindingConnectors includes an unavailable connection only when the org
// already names it. The form cannot default to a different connector.
func (o *Orchestrator) OrgBindingConnectors(ctx context.Context, orgID string) ([]Connector, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	cs, err := o.ConfigConnectors(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return o.includeSavedConnector(ctx, orgID, og.ConfigConnectorID, cs)
}

func (o *Orchestrator) includeSavedConnector(ctx context.Context, orgID, id string, cs []Connector) ([]Connector, error) {
	if id == "" || slices.ContainsFunc(cs, func(c Connector) bool { return c.ID == id }) {
		return cs, nil
	}
	saved, err := o.conns.ListForBinding(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for _, c := range saved {
		if c.ID == id && c.RemovalState != "" {
			return append(cs, c), nil
		}
	}
	return cs, nil
}

// ConnectorBindingLabel labels the saved option even after provider access ends.
func ConnectorBindingLabel(c Connector) string {
	label := c.Name + " (" + c.Host + ")"
	if c.RemovalState != "" {
		return label + " · unavailable"
	}
	return label
}

// SetOrgConnector picks the connector the org's repositories clone through
// ("" = none): its own or a server one shared with it. It needs no config repo.
func (o *Orchestrator) SetOrgConnector(ctx context.Context, orgID, connectorID string) (Org, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, err
	}
	if connectorID != "" {
		if _, err := o.conns.Usable(ctx, og.ID, connectorID); err != nil {
			return og, err // another org's connector is not there
		}
		if og.ConfigRepo != "" {
			if _, err := o.conns.UsableFor(ctx, og.ID, connectorID, o.repoURL(ctx, og.ConfigRepo)); err != nil {
				return og, errs.Invalidf("connector", "That connector does not serve the host of the organization's config repository.")
			}
		}
	}
	if connectorID != "" {
		o.clearProblem(ctx, "alert.config.connector."+og.ID) // the upgrade's "no connector" problem
	}
	err = o.connectorBindingWrite(ctx, connectorID, func(tx store.Tx) error {
		var err error
		og, err = org.New(tx.Orgs, tx.OrgMembers, tx.Invites).SetConnector(ctx, og, connectorID)
		return err
	})
	return og, err
}

// OrgRepos is every repo the org's connected git connections can read, for
// the setup wizard's install check and repo list. Two on one repo list it
// once, and one its provider will not answer for is skipped, as v0 did: the
// step then asks for an install rather than failing.
func (o *Orchestrator) OrgRepos(ctx context.Context, orgID string) ([]Repo, error) {
	cr, err := o.OrgConnectorRepos(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []Repo
	seen := map[string]bool{}
	for _, r := range cr {
		if !seen[r.FullName] {
			seen[r.FullName] = true
			out = append(out, r.Repo)
		}
	}
	return out, nil
}

// ConnectorRepo is a repo and the connector that can read it.
type ConnectorRepo struct {
	Repo
	ConnectorID string
}

// OrgConnectorRepos is OrgRepos without the merge: a repo two connectors can
// read appears once per connector, so a picker can offer each connector its own.
func (o *Orchestrator) OrgConnectorRepos(ctx context.Context, orgID string) ([]ConnectorRepo, error) {
	cs, err := o.conns.ListConnected(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []ConnectorRepo
	for _, c := range cs {
		rs, err := o.conns.Repos(ctx, orgID, c.ID)
		if err != nil {
			slog.Warn("connector repo list", "connector", c.Name, "err", err)
			continue
		}
		for _, r := range rs {
			out = append(out, ConnectorRepo{Repo: r, ConnectorID: c.ID})
		}
	}
	return out, nil
}

func (o *Orchestrator) RenameConnector(ctx context.Context, orgID, id, name string) (Connector, error) {
	return o.conns.Rename(ctx, orgID, id, name)
}

func (o *Orchestrator) DeleteConnector(ctx context.Context, orgID, id string) error {
	c, err := o.conns.Get(ctx, orgID, id)
	if err != nil {
		return err
	}
	if c.RemovalState == store.ConnectorRemoved {
		return o.deleteRemovedConnector(ctx, id)
	}
	return o.conns.Delete(ctx, orgID, id)
}
