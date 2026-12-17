package canvas

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/ui/dialog"
	dnsui "github.com/FyrmForge/stackr/internal/ui/dns"
	orgui "github.com/FyrmForge/stackr/internal/ui/drawer/org"
	placementui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// panelURL is path on the panel's public address (comp.PanelURL with the
// panel_domain setting), so an invite link made after the panel moved does
// not name the old host.
func (h *handler) panelURL(ctx context.Context, path string) string {
	host, _ := h.orch.Setting(ctx, "panel_domain")
	return comp.PanelURL(host, path)
}

// mintedKey carries a just-minted token from the mint to the keys tab it
// answers with.
const mintedKey = "minted-key"

// openKey carries the accordion row an action belongs to, so the tab it
// answers with has that row open.
const openKey = "open-row"

// openRow is the accordion row open on load: ?open=, else the action's.
func openRow(c *echo.Context) string {
	o, _ := c.Get(openKey).(string)
	return cmp.Or(c.FormValue("open"), o)
}

// orgTabs are the tabs the viewer's role can use; the rest are not drawn.
func orgTabs(c *echo.Context, s service.Scope) []string {
	return slices.DeleteFunc(slices.Clone(orgui.Tabs), func(t string) bool {
		switch t {
		case "domains":
			return !can(c, s, "domain.resource")
		case "dns":
			return !can(c, s, "dns.manage")
		case "connectors":
			return !can(c, s, "connector.write") && !can(c, s, "connector.manage") && !can(c, s, "dns.manage")
		}
		return false
	})
}

// orgTab is one verb read per tab; a tab the role cannot use is hidden and
// asking for it opens General.
func (h *handler) orgTab(c *echo.Context, cd card, f *comp.DrawerView) (templ.Component, error) {
	ctx, og := c.Request().Context(), cd.s.Org
	f.Tabs, f.Labels = orgTabs(c, cd.s), orgui.Labels
	if !slices.Contains(f.Tabs, f.Tab) {
		f.Tab = f.Tabs[0]
	}
	switch f.Tab {
	case "people":
		var m *orgui.MembersView
		if can(c, cd.s, "member.list") {
			v, err := h.membersView(c, cd, f.Base)
			if err != nil {
				return nil, err
			}
			m = &v
		}
		ks, err := h.orch.Keys(ctx, middleware.Principal(c).User.ID)
		v := orgui.KeysView{Base: f.Base}
		v.Minted, _ = c.Get(mintedKey).(string)
		for _, k := range ks {
			if k.OrgID != nil && *k.OrgID == og.ID {
				v.Keys = append(v.Keys, orgui.KeyRow{ID: k.ID, Name: k.Name, Created: k.CreatedAt, Role: k.Level, Stack: k.Stack})
			}
		}
		acc := middleware.Principal(c).Access
		have := authz.LevelAdmin
		if !acc.Admin {
			have, _ = authz.RoleLevel(acc.Roles[og.ID])
		}
		for _, r := range h.orch.Roles() {
			if l, _ := authz.RoleLevel(r); l <= have {
				v.Roles = append(v.Roles, r)
			}
		}
		if acc.Admin {
			v.Roles = append(v.Roles, "admin")
		}
		sts, serr := h.orch.Stacks(ctx, og.ID)
		for _, st := range sts {
			v.Stacks = append(v.Stacks, orgui.StackOpt{Slug: st.Slug, Name: st.Name})
		}
		err = errors.Join(err, serr)
		return orgui.People(m, v), err
	case "variables":
		return h.vars(c, cd.s, "", "")
	case "domains":
		return h.orgDomains(c, cd, f.Base)
	case "dns":
		ds, err := h.orch.ManagedDomains(ctx, &og.ID)
		pv := connpanel.ManagedPage(ds, "")
		pv.Live = f.Base + "?tab=dns"
		return dnsui.Page(pv), err
	case "connectors":
		return h.connectorsTab(c, og)
	case "storage":
		v := orgui.StorageView{Open: openRow(c)}
		var err error
		if v.Registry, err = h.orgRegistry(c, cd); err != nil {
			return nil, err
		}
		if v.Registry.Repo != "" {
			v.Open = "registry"
		}
		if v.Shares, err = h.orgShares(c, cd, f.Base); err != nil {
			return nil, err
		}
		v.Dests, err = h.orgDests(c, cd, f.Base)
		return orgui.Storage(v), err
	case "config":
		return h.configTab(c, cd, f)
	case "placement":
		return placementui.Load(urlOf(cd.s) + "/-/placement"), nil
	}
	cascade, err := h.cascadeForm(c, cd, og.Settings)
	if err != nil {
		return nil, err
	}
	if !can(c, cd.s, "orgdefaults.set") {
		cascade.ReadOnly, cascade.Why = true, "Changing defaults needs an owner of this organization."
	}
	v := orgui.SettingsView{Name: og.Name, Slug: og.Slug, Cascade: cascade, Defaults: cascadeSummary(cascade.Rows), Open: openRow(c), Refresh: f.Base + "?tab=general"}
	if v.Tiers, err = h.tiersView(c, cd, f.Base); err != nil {
		return nil, err
	}
	if !can(c, cd.s, "org.write") {
		return orgui.Settings(v), nil
	}
	sts, err := h.orch.Stacks(ctx, og.ID)
	if err != nil {
		return nil, err
	}
	v.Stacks = len(sts)
	all, err := h.orch.AllOrgs(ctx)
	if err != nil {
		return nil, err
	}
	v.Last = len(all) <= 1
	v.Rename = f.Base + "/rename"
	v.Delete = dialog.DeleteOrg(og.Name, f.Base+"/delete", "#"+comp.DrawerRoot)
	return orgui.Settings(v), nil
}

const tierPlanKey = "tierplan"

// pendingPlan is a tier save waiting for its confirm. verb is the route it
// posts again to under the tiers base ("defaults", "delete" or "pr/ingress").
type pendingPlan struct {
	slug string
	verb string
	mn   *service.MoveNeeded
	cn   *service.ConfirmNeeded
	vals url.Values
}

// stashPlan turns a save that needs a confirm into the plan the tab shows
// (no error); any other result passes through.
func stashPlan(c *echo.Context, slug, verb string, err error, vals url.Values) error {
	p := &pendingPlan{slug: slug, verb: verb, vals: vals}
	if !errors.As(err, &p.mn) && !errors.As(err, &p.cn) {
		return err
	}
	c.Set(tierPlanKey, p)
	return nil
}

// planNote is the line a save answers with: none while it waits for a
// confirm, the plan itself is what the tab then says.
func planNote(c *echo.Context, note string) string {
	if c.Get(tierPlanKey) != nil {
		return ""
	}
	return note
}

// Query names a pending plan rides in, so a reload shows it again.
const (
	planQ       = "tierplan"
	planIngress = "tp_ingress"
	planPin     = "tp_pin"
	planLocked  = "tp_locked"
)

// keepPlan puts the plan just stashed in the page URL (the answer replaces
// it), where tiersView finds it again on a reload; with none stashed it takes
// an old one out. Only the defaults and PR saves have a plan that can be
// worked out again.
func keepPlan(c *echo.Context) {
	p, _ := c.Get(tierPlanKey).(*pendingPlan)
	u, err := url.Parse(c.Request().Header.Get("HX-Current-URL"))
	if err != nil || u.Path == "" {
		return
	}
	q := u.Query()
	switch {
	case p != nil && p.verb != "delete" && p.verb != "rename":
		q.Set("tab", "general")
		q.Set("open", "tiers")
		q.Set(planQ, p.slug)
		q.Set(planIngress, p.vals.Get("ingress"))
		q.Set(planPin, p.vals.Get("pin"))
		q.Set(planLocked, p.vals.Get("locked"))
	case q.Has(planQ):
		for _, k := range []string{planQ, planIngress, planPin, planLocked} {
			q.Del(k)
		}
	default:
		return
	}
	u.RawQuery = q.Encode()
	c.Response().Header().Set("HX-Replace-Url", u.RequestURI())
}

// typed is the form the plan came from, as the person left it: drawn open
// and unsaved while the plan waits, so Cancel loses nothing. Delete has no form.
func (p *pendingPlan) typed() *orgui.TierTyped {
	if p.verb == "delete" {
		return nil
	}
	return &orgui.TierTyped{
		Ingress: p.vals.Get("ingress"), Pin: p.vals.Get("pin"), Name: p.vals.Get("name"),
		Locked: p.vals.Get("locked") != "",
	}
}

func (p *pendingPlan) view(action string) *orgui.TierPlan {
	v := &orgui.TierPlan{Action: action, Word: p.slug}
	for k, vs := range p.vals {
		v.Vals = append(v.Vals, orgui.Opt{Value: k, Label: vs[0]})
	}
	slices.SortFunc(v.Vals, func(a, b orgui.Opt) int { return cmp.Compare(a.Value, b.Value) })
	moves := func(ps []service.PlacementMovePlan) {
		for _, pl := range ps {
			for _, e := range pl.Envs { // one line per env, by name
				v.Moves = append(v.Moves, e.Path+": "+pl.From+" to "+pl.To)
			}
			if len(pl.Envs) == 0 {
				v.Moves = append(v.Moves, pl.Placement+": "+pl.From+" to "+pl.To)
			}
			for _, k := range pl.Checks {
				if !k.OK {
					v.Failed = append(v.Failed, k.Name+": "+k.Detail)
				}
			}
		}
	}
	if p.mn != nil {
		moves(p.mn.Plans)
	}
	if p.cn != nil {
		moves(p.cn.Moves)
		v.Code, v.Lines, v.Act = p.cn.Code, p.cn.Lines(), p.cn.Act()
		for _, f := range p.cn.Flips { // private to public first
			if f.ToPrivate {
				v.Flips = append(v.Flips, f.Host+" becomes private")
			} else {
				v.Flips = append(v.Flips, f.Host+" becomes public")
			}
		}
	}
	return v
}

// replan works out the plan a reload's URL names: what the save would answer
// now, nothing written. Nil when the change no longer waits for a confirm.
func (h *handler) replan(c *echo.Context, orgID string) *pendingPlan {
	slug := c.QueryParam(planQ)
	if slug == "" {
		return nil
	}
	vals := url.Values{"ingress": {c.QueryParam(planIngress)}}
	ctx := c.Request().Context()
	var err error
	if slug == "pr" {
		err = h.orch.PlanPRIngress(ctx, orgID, c.QueryParam(planIngress))
	} else {
		vals.Set("pin", c.QueryParam(planPin))
		if l := c.QueryParam(planLocked); l != "" {
			vals.Set("locked", l)
		}
		err = h.orch.PlanTierDefaults(ctx, middleware.Principal(c), orgID, slug, c.QueryParam(planIngress), c.QueryParam(planPin))
	}
	verb := "defaults"
	if slug == "pr" {
		verb = "pr/ingress"
	}
	p := &pendingPlan{slug: slug, verb: verb, vals: vals}
	if !errors.As(err, &p.mn) && !errors.As(err, &p.cn) {
		return nil
	}
	return p
}

// tiersView is the ladder; an owner (tier.write) also gets the verbs' base.
// ponytail: stack counts walk every stack's envs; a count verb replaces it.
func (h *handler) tiersView(c *echo.Context, cd card, base string) (orgui.TiersView, error) {
	ctx, og := c.Request().Context(), cd.s.Org
	v := orgui.TiersView{Managed: og.ConfigRepo != ""}
	ts, err := h.orch.Tiers(ctx, og.ID)
	if err != nil {
		return v, err
	}
	sts, err := h.orch.Stacks(ctx, og.ID)
	if err != nil {
		return v, err
	}
	in := map[string][]string{} // env slug: "stack/env" of each stack env named so
	for _, st := range sts {
		es, err := h.orch.Envs(ctx, st.ID)
		if err != nil {
			return v, err
		}
		for _, e := range es {
			if e.Type == "static" {
				in[e.Slug] = append(in[e.Slug], st.Slug+"/"+e.Slug)
			}
		}
	}
	owner := can(c, cd.s, "tier.write")
	if owner {
		v.Base = base + "/tiers"
	}
	pg, err := h.orch.TiersPageOf(ctx, og.ID)
	if err != nil {
		return v, err
	}
	v.PRPublic, v.CanPin = pg.PRPublicWhileTiersPrivate, owner
	for _, p := range pg.Places {
		l := p.Name
		if p.Why != "" {
			l += " (" + p.Why + ")"
		}
		v.Places = append(v.Places, orgui.Opt{Value: p.Name, Label: l})
	}
	plan, _ := c.Get(tierPlanKey).(*pendingPlan)
	if plan == nil && owner {
		plan = h.replan(c, og.ID)
	}
	choices := func(set string) ([]orgui.Opt, string) {
		out := make([]orgui.Opt, 0, len(pg.Choices)+1)
		label := "not set"
		for _, ch := range pg.Choices {
			out = append(out, orgui.Opt{Value: ch.Name, Label: ch.Label})
			if ch.Name == set {
				label = ch.Label
			}
		}
		if set != "" && label == "not set" { // no longer offered: still what is stored
			out, label = append(out, orgui.Opt{Value: set, Label: set + " (unavailable)"}), set+" (unavailable)"
		}
		return out, label
	}
	v.PR.Set = pg.PRIngress
	v.PR.Choices, v.PR.Ingress = choices(pg.PRIngress)
	if plan != nil && plan.slug == "pr" {
		v.PR.Plan = plan.view(v.Base + "/pr/ingress")
		v.PR.Typed = plan.typed()
	}
	slugs := make([]string, len(ts))
	for i, t := range ts {
		slugs[i] = t.Slug
	}
	swap := func(i, j int) []string {
		if j < 0 || j >= len(slugs) {
			return nil
		}
		o := slices.Clone(slugs)
		o[i], o[j] = o[j], o[i]
		return o
	}
	for i, t := range ts {
		r := orgui.TierRow{Slug: t.Slug, Stacks: len(in[t.Slug]), Locked: t.Locked, Up: swap(i, i-1), Down: swap(i, i+1), Pin: pg.Tiers[i].Pin, Set: t.TileIngress}
		r.Choices, r.Ingress = choices(t.TileIngress)
		if plan != nil && plan.slug == t.Slug {
			r.Plan = plan.view(v.Base + "/" + t.Slug + "/" + plan.verb)
			r.Typed = plan.typed()
		}
		if owner {
			r.Delete = comp.ConfirmView{
				Button:  "Delete",
				Title:   "Delete tier " + t.Slug + "?",
				Warning: deleteTierWarning(in[t.Slug]),
				Action:  v.Base + "/" + t.Slug + "/delete",
				Target:  "#" + comp.DrawerRoot,
				Quiet:   true,
			}
		}
		v.Rows = append(v.Rows, r)
	}
	return v, nil
}

// tierAdded is the note of a new tier: it starts locked, and the stack envs
// named like it have joined.
func (h *handler) tierAdded(c *echo.Context, og *service.Org, slug string) string {
	note := "Tier " + slug + " added, locked."
	sts, err := h.orch.Stacks(c.Request().Context(), og.ID)
	if err != nil {
		return note
	}
	var joined []string
	for _, st := range sts {
		es, err := h.orch.Envs(c.Request().Context(), st.ID)
		if err != nil {
			return note
		}
		for _, e := range es {
			if e.Type == "static" && e.Slug == slug {
				joined = append(joined, st.Slug+"/"+e.Slug)
			}
		}
	}
	switch len(joined) {
	case 0:
	case 1:
		note += " Env " + joined[0] + " joins it."
	default:
		note += " Envs " + strings.Join(joined, ", ") + " join it."
	}
	return note
}

// deleteTierWarning names the envs that leave a tier being deleted.
func deleteTierWarning(envs []string) string {
	const params = " The tier's params go with it."
	switch len(envs) {
	case 0:
		return "No env is in it." + params
	case 1:
		return "Env " + envs[0] + " leaves the tier." + params
	}
	return "Envs " + strings.Join(envs, ", ") + " leave the tier." + params
}

// orgDests is the org's own destinations and the install's shared ones,
// which it may use but never change.
func (h *handler) orgDests(c *echo.Context, cd card, base string) (comp.DestsView, error) {
	v := comp.DestsView{}
	ds, err := h.orch.BackupDests(c.Request().Context(), cd.s.Org.ID)
	if err != nil {
		return v, err
	}
	write := can(c, cd.s, "destination.write")
	v = comp.DestsView{Scope: "organization", ListHelp: "This organization's own buckets, and the ones the server shares with every organization."}
	if write {
		v.Add = base + "/backups"
	} else {
		v.Why = "Only members and owners can add a destination."
	}
	for _, d := range ds {
		r := comp.DestView{Name: d.Name, Bucket: d.Bucket, Endpoint: d.Endpoint}
		switch {
		case d.Kind == "local":
			r.Note = "local disk"
		case d.OrgID == nil:
			r.Note = "install-wide"
		case write:
			r.Remove = comp.ConfirmView{
				Button:  "Remove",
				Title:   "Remove " + d.Name + "?",
				Warning: "stackr forgets this destination. Archives already in the bucket stay there.",
				Action:  base + "/backups/" + d.ID + "/delete",
				Target:  "#" + comp.DrawerRoot,
			}
		}
		v.Rows = append(v.Rows, r)
	}
	return v, nil
}

// probeKey names the share just added: its row runs Test on load.
const probeKey = "probe-share"

// orgShares is the org's network shares; an owner adds and removes them.
func (h *handler) orgShares(c *echo.Context, cd card, base string) (orgui.SharesView, error) {
	ss, err := h.orch.Shares(c.Request().Context(), cd.s.Org.ID)
	if err != nil {
		return orgui.SharesView{}, err
	}
	owner := can(c, cd.s, "share.write")
	v := orgui.SharesView{}
	if owner {
		v.Add = base + "/shares"
	}
	for _, s := range ss {
		row := orgui.ShareRow{
			Slug:     s.Slug,
			Kind:     s.Kind,
			Source:   s.Source,
			Options:  s.Options,
			User:     s.User,
			Password: s.PasswordRef,
		}
		if owner {
			row.Test = base + "/shares/" + s.ID + "/test"
			row.Probe = c.Get(probeKey) == s.Slug
			row.Delete = comp.ConfirmView{
				Button:  "Remove",
				Title:   "Remove share \"" + s.Slug + "\"?",
				Warning: "The export is untouched. Refused while a tile mounts it.",
				Action:  base + "/shares/" + s.ID + "/delete",
				Target:  "#" + comp.DrawerRoot,
				Quiet:   true,
			}
		}
		v.Rows = append(v.Rows, row)
	}
	return v, nil
}

// orgDomains is the org's domain resources and the instance's, which it
// names tiles under but never changes; an owner adds and deletes its own.
func (h *handler) orgDomains(c *echo.Context, cd card, base string) (templ.Component, error) {
	rs, err := h.orch.DomainResources(c.Request().Context(), cd.s.Org.ID)
	if err != nil {
		return nil, err
	}
	owner := can(c, cd.s, "domain.resource")
	v := orgui.DomainsView{Example: "example.com", NoWildcard: !h.orch.Wildcard(c.Request().Context())}
	if owner {
		v.Add = base + "/domains"
	}
	for _, r := range rs {
		row := orgui.DomainRow{
			Host:       r.Host,
			Level:      r.Level,
			IncludeEnv: r.IncludeEnvOnDefault,
			ACMEEmail:  r.ACMEEmail,
		}
		if owner && r.OrgID != nil {
			row.Delete = comp.ConfirmView{
				Button:  "Delete",
				Title:   "Remove \"" + r.Host + "\"?",
				Warning: "New auto hostnames stop nesting under it.",
				Action:  base + "/domains/" + r.ID + "/delete",
				Target:  "#" + comp.DrawerRoot,
				Quiet:   true,
			}
			row.Rename = base + "/domains/" + r.ID + "/rename"
		}
		v.Rows = append(v.Rows, row)
	}
	// rows are the org's first, then the instance's
	own := slices.IndexFunc(rs, func(r service.DomainResource) bool { return r.OrgID != nil })
	switch {
	case own >= 0:
		v.Example = rs[own].Host
	case len(rs) > 0:
		v.Host = cd.s.Org.Slug + "." + rs[0].Host
	}
	return orgui.Domains(v), nil
}

// ponytail: emails come from the user list (one read); a verb that joins
// members to users replaces it.
func (h *handler) membersView(c *echo.Context, cd card, base string) (orgui.MembersView, error) {
	ctx, id := c.Request().Context(), cd.s.Org.ID
	v := orgui.MembersView{
		Base:   base,
		Manage: can(c, cd.s, "member.manage"),
		Self:   middleware.Principal(c).User.ID,
		Roles:  h.orch.Roles(),
		MailOn: h.orch.MailOn(ctx),
	}
	ms, err := h.orch.Members(ctx, id)
	if err != nil {
		return v, err
	}
	us, err := h.orch.Users(ctx)
	if err != nil {
		return v, err
	}
	byID := map[string]service.User{}
	for _, u := range us {
		byID[u.ID] = u
	}
	for _, m := range ms {
		u := byID[m.UserID]
		v.Members = append(v.Members, orgui.MemberRow{UserID: m.UserID, Name: u.Name, Email: u.Email, Role: m.Role})
	}
	if !v.Manage {
		return v, nil
	}
	is, err := h.orch.PendingInvites(ctx, id)
	for _, i := range is {
		v.Invites = append(v.Invites, orgui.InviteRow{
			ID:      i.ID,
			Email:   i.Email,
			Role:    i.Role,
			Expires: i.ExpiresAt,
			Link:    h.panelURL(ctx, "/invite/"+i.ID),
		})
	}
	return v, err
}

// orgAction is a POST on the org drawer: one verb, then its tab again.
// "tab/row" also opens that accordion row.
func (h *handler) orgAction(tab string, do func(*echo.Context, *service.Org) (string, error)) echo.HandlerFunc {
	tab, row, _ := strings.Cut(tab, "/")
	return func(c *echo.Context) error {
		c.Set(openKey, row)
		cd, _ := h.cardOf(c, "org")
		note, err := do(c, cd.s.Org)
		if err == nil && hamrmw.ResponseCommitted(c) {
			return nil
		}
		return h.after(c, cd, tab, note, err)
	}
}

// shareTest answers the Test button of a share row with the line that
// replaces the row's slot. A refusal is the line too, not the drawer's banner.
func (h *handler) shareTest(c *echo.Context) error {
	cd, _ := h.cardOf(c, "org")
	ctx := c.Request().Context()
	ref := c.Param("share")
	slug := ref
	if ss, err := h.orch.Shares(ctx, cd.s.Org.ID); err == nil {
		for _, s := range ss {
			if s.ID == ref {
				slug = s.Slug
			}
		}
	}
	v := orgui.ShareTestView{Slug: slug}
	r, err := h.orch.TestShare(ctx, middleware.Principal(c), cd.s.Org.ID, ref)
	if err != nil {
		msg, ok := render.Refused(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		v.Msg = msg
	} else {
		v.OK, v.Msg, v.Raw = r.OK, r.Message, r.Raw
	}
	return respond.HTML(c, http.StatusOK, orgui.ShareTestLine(v))
}

func (h *handler) mountOrg(site *echo.Group, a *middleware.Access) {
	o := "/:org/-/drawer"
	site.GET(o, h.drawerRoute("org"), a.Require("org.read"))
	owner, manage := a.Require("org.write"), a.Require("member.manage")
	site.POST(o+"/rename", h.orgAction("general/name", func(c *echo.Context, og *service.Org) (string, error) {
		n, warn, err := h.orch.RenameOrg(c.Request().Context(), og.ID, c.FormValue("name"))
		if err != nil {
			return "", err
		}
		return renamed(c, n.Name, warn, "/"+og.Slug, "/"+n.Slug, "/", "drawer=org:"+n.ID+"&tab=general&open=name") // org cards are on home
	}), owner)
	site.POST(o+"/delete", h.orgAction("general/delete", func(c *echo.Context, og *service.Org) (string, error) {
		if err := h.orch.DeleteOrg(c.Request().Context(), og.ID); err != nil {
			return "", err
		}
		return redirect(c, "/")
	}), owner)
	site.POST(o+"/invite", h.orgAction("people", func(c *echo.Context, og *service.Org) (string, error) {
		ctx := c.Request().Context()
		i, err := h.orch.Invite(ctx, og.ID, c.FormValue("email"), c.FormValue("role"), middleware.Principal(c).User.ID)
		note := "Invite link: " + h.panelURL(ctx, "/invite/"+i.ID)
		if err == nil && i.Mailed {
			note = "Invite email on its way to " + i.Email + ". " + note
		}
		return note, err
	}), manage)
	site.POST(o+"/invites/:invite/revoke", h.orgAction("people", func(c *echo.Context, og *service.Org) (string, error) {
		return "Invite revoked.", h.orch.RevokeInvite(c.Request().Context(), og.ID, c.Param("invite"))
	}), manage)
	site.POST(o+"/members/:user/role", h.orgAction("people", func(c *echo.Context, og *service.Org) (string, error) {
		return "Role changed.", h.orch.SetRole(c.Request().Context(), og.ID, c.Param("user"), c.FormValue("role"))
	}), manage)
	site.POST(o+"/members/:user/remove", h.orgAction("people", func(c *echo.Context, og *service.Org) (string, error) {
		return "Member removed.", h.orch.RemoveMember(c.Request().Context(), og.ID, c.Param("user"))
	}), manage)
	site.POST(o+"/keys", h.orgAction("people", func(c *echo.Context, og *service.Org) (string, error) {
		tok, _, err := h.orch.MintKey(
			c.Request().Context(),
			middleware.Principal(c),
			og.ID,
			cmp.Or(c.FormValue("name"), c.FormValue("key_name")),
			c.FormValue("level"),
			c.FormValue("stack"),
		)
		c.Set(mintedKey, tok) // the keys tab shows it once, with a Copy
		return "", err
	}), a.Require("org.read"))
	site.POST(o+"/keys/:key/revoke", h.orgAction("people", func(c *echo.Context, _ *service.Org) (string, error) {
		return "Key revoked.", h.orch.RevokeKey(c.Request().Context(), middleware.Principal(c), c.Param("key"))
	}), a.Require("org.read"))
	res := a.Require("domain.resource")
	site.POST(o+"/domains", h.orgAction("domains", func(c *echo.Context, og *service.Org) (string, error) {
		r, err := h.orch.CreateDomainResource(
			c.Request().Context(),
			"org",
			og.ID,
			c.FormValue("host"),
			c.FormValue("include_env_on_default") != "",
			c.FormValue("acme_email"),
		)
		return "Domain " + r.Host + " added. This organization's tiles can now claim auto hostnames under it.", err
	}), res)
	site.POST(o+"/domains/:resource/delete", h.orgAction("domains", func(c *echo.Context, _ *service.Org) (string, error) {
		return "Domain resource removed.", h.orch.DeleteDomainResource(c.Request().Context(), c.Param("resource"))
	}), res)
	site.POST(o+"/domains/:resource/rename", h.orgAction("domains", func(c *echo.Context, _ *service.Org) (string, error) {
		r, err := h.orch.RenameDomainResource(c.Request().Context(), c.Param("resource"), c.FormValue("host"), c.FormValue("confirm"))
		return "Domain renamed to " + r.Host + ". Old names redirect until removed.", err
	}), res)
	shr := a.Require("share.write")
	site.POST(o+"/shares", h.orgAction("storage/shares", func(c *echo.Context, og *service.Org) (string, error) {
		f := c.FormValue
		spec := service.ShareSpec{Slug: f("slug"), Kind: f("kind"), Source: f("source"), Options: f("options")}
		if spec.Kind == "smb" { // the form hides these for nfs; a leftover must not refuse the share
			spec.User, spec.PasswordRef = f("user"), f("password")
		}
		s, err := h.orch.CreateShare(c.Request().Context(), og.ID, spec)
		c.Set(probeKey, s.Slug) // the redrawn row tests it at once (item 44)
		return "Share " + s.Slug + " added.", err
	}), shr)
	site.POST(o+"/shares/:share/delete", h.orgAction("storage/shares", func(c *echo.Context, og *service.Org) (string, error) {
		return "Share removed.", h.orch.DeleteShare(c.Request().Context(), og.ID, c.Param("share"))
	}), shr)
	site.POST(o+"/shares/:share/test", h.shareTest, shr)
	site.POST(o+"/backups", h.orgAction("storage/backups", func(c *echo.Context, og *service.Org) (string, error) {
		f := c.FormValue
		_, err := h.orch.CreateBackupDest(c.Request().Context(), &og.ID, service.BackupDestSpec{
			Name:      f("dest_name"),
			Endpoint:  f("endpoint"),
			Region:    f("region"),
			Bucket:    f("bucket"),
			AccessKey: f("access_key"),
			SecretKey: f("secret_key"),
		})
		return "Destination added.", err
	}), a.Require("destination.write"))
	site.POST(o+"/backups/:dest/delete", h.orgAction("storage/backups", func(c *echo.Context, og *service.Org) (string, error) {
		return "Destination deleted.", h.orch.DeleteBackupDest(c.Request().Context(), og.ID, c.Param("dest"))
	}), a.Require("destination.write"))
	tw := a.Require("tier.write")
	site.POST(o+"/tiers", h.orgAction("general/tiers", func(c *echo.Context, og *service.Org) (string, error) {
		t, err := h.orch.CreateTier(c.Request().Context(), og.ID, c.FormValue("slug"))
		if err != nil {
			return "", err
		}
		return h.tierAdded(c, og, t.Slug), nil
	}), tw)
	site.POST(o+"/tiers/order", h.orgAction("general/tiers", func(c *echo.Context, og *service.Org) (string, error) {
		form, _ := c.FormValues()
		return "Saved.", h.orch.ReorderTiers(c.Request().Context(), og.ID, form["slugs"])
	}), tw)
	site.POST(o+"/tiers/:tier/rename", h.orgAction("general/tiers", func(c *echo.Context, og *service.Org) (string, error) {
		slug := c.Param("tier")
		_, _, err := h.orch.RenameTierMove(c.Request().Context(), middleware.Principal(c), og.ID, slug, c.FormValue("name"), c.FormValue("confirm"))
		err = stashPlan(c, slug, "rename", err, url.Values{"name": {c.FormValue("name")}})
		return planNote(c, "Tier renamed."), err
	}), tw)
	site.POST(o+"/tiers/:tier/delete", h.orgAction("general/tiers", func(c *echo.Context, og *service.Org) (string, error) {
		slug := c.Param("tier")
		_, err := h.orch.DeleteTierMove(c.Request().Context(), middleware.Principal(c), og.ID, slug, c.FormValue("confirm"))
		err = stashPlan(c, slug, "delete", err, url.Values{})
		return planNote(c, "Tier deleted."), err
	}), tw)
	site.POST(o+"/tiers/:tier/defaults", h.orgAction("general/tiers", func(c *echo.Context, og *service.Org) (string, error) {
		ctx, slug, f := c.Request().Context(), c.Param("tier"), c.FormValue
		_, err := h.orch.SetTierDefaults(ctx, middleware.Principal(c), og.ID, slug, f("ingress"), f("pin"), f("confirm"))
		vals := url.Values{"ingress": {f("ingress")}, "pin": {f("pin")}}
		if f("locked") != "" {
			vals.Set("locked", f("locked"))
		}
		if err = stashPlan(c, slug, "defaults", err, vals); err == nil && c.Get(tierPlanKey) == nil {
			_, err = h.orch.SetTierLock(ctx, og.ID, slug, f("locked") != "")
		}
		keepPlan(c)
		return planNote(c, "Saved."), err
	}), tw)
	site.POST(o+"/tiers/pr/ingress", h.orgAction("general/tiers", func(c *echo.Context, og *service.Org) (string, error) {
		err := h.orch.SetPRIngress(c.Request().Context(), og.ID, c.FormValue("ingress"), c.FormValue("confirm"))
		err = stashPlan(c, "pr", "pr/ingress", err, url.Values{"ingress": {c.FormValue("ingress")}})
		keepPlan(c)
		return planNote(c, "Saved."), err
	}), tw)
	h.mountOrgConfig(site, a)
	h.mountDNS(site, a)
	h.mountRegistry(site, a)
	site.POST(o+"/settings", h.saveRung(
		"org",
		func(s service.Scope) string { return s.Org.Settings },
		func(ctx context.Context, s service.Scope, blob string) error {
			_, err := h.orch.SetOrgSettings(ctx, s.Org.ID, blob)
			return err
		},
	), a.Require("orgdefaults.set"))
}
