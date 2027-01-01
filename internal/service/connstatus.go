package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// connstatus.go is a connection's own state, the same for every kind: its
// last check of the provider (a capability's cheapest read: DNS lists the
// zones, Git the repos) and its credentials, updated in place through the
// kind's setup fields.

// checkTTL is how old a check may be before opening the connection asks
// again.
const checkTTL = 5 * time.Minute

// ask asks conn's provider the cheapest thing its capabilities offer.
func (o *Orchestrator) ask(ctx context.Context, id string, k connectors.Kind, conn connectors.Conn) error {
	caps := connectors.Caps(k)
	switch {
	case slices.Contains(caps, CapDNS):
		p, err := o.dnsConn(k, conn)
		if err == nil {
			_, err = p.Zones(ctx)
		}
		return err
	case slices.Contains(caps, CapGit):
		g, ok := connectors.GitOf(conn)
		if !ok {
			return errs.ErrNotFound
		}
		rs, err := g.Repos(ctx)
		o.conns.NoteRepos(id, rs, err)
		return err
	case slices.Contains(caps, CapSendMail):
		if v, ok := connectors.ValidatorOf(conn); ok {
			return v.Validate(ctx)
		}
	}
	return nil
}

// refusalOf is err as the status line says it: the kind's explanation.
func refusalOf(err error) string {
	if te := new(ThroughError); errors.As(err, &te) {
		return te.Msg
	}
	if all := errs.Invalids(err); len(all) > 1 {
		var out []string
		for _, inv := range all {
			out = append(out, inv.Error())
		}
		return strings.Join(out, " ")
	}
	if inv, ok := errs.IsInvalid(err); ok {
		return inv.Msg
	}
	return err.Error()
}

// check asks c's provider now and keeps the answer on the row.
func (o *Orchestrator) check(ctx context.Context, c store.Connector) store.Connector {
	if c.Pending {
		return c
	}
	k, conn, err := o.open(c)
	if err == nil {
		err = o.ask(ctx, c.ID, k, conn)
		if v, ok := connectors.ValidatorOf(conn); err == nil && ok && !slices.Contains(connectors.Caps(k), CapSendMail) {
			err = v.Validate(ctx)
		}
	}
	o.noteCheck(ctx, &c, err)
	o.connProblem(ctx, c)
	if err == nil && slices.Contains(connectors.Caps(k), CapDNS) {
		if p, perr := o.dnsConn(k, conn); perr == nil {
			o.refreshFacts(ctx, c.ID, c.OrgID, c.Name, p)
		}
	}
	return c
}

// factAlertKey is the banner problem of a managed domain's fact warnings.
func factAlertKey(id, zone string) string { return connAlertKey(id) + "." + zone }

// refreshFacts asks provider p (the raw one: Locked hides DomainFacts) for
// the facts of each domain connection id manages, saves them, and keeps a
// banner problem open for the domains with a warning. An answer that fails
// keeps the last facts and the problem as they were. Problems of domains no
// longer managed are swept; the ones without a zone in the key are not
// this pass's.
func (o *Orchestrator) refreshFacts(ctx context.Context, id string, orgID *string, name string, p dnscap.Provider) {
	rows, err := o.dns.ByConnector(ctx, id)
	if err != nil {
		return
	}
	df, _ := connectors.FactsOf(p)
	for _, r := range rows {
		if df == nil {
			break
		}
		fs, err := df.DomainFacts(ctx, r.Name)
		if err != nil {
			continue
		}
		facts := make(store.Facts, len(fs))
		var warns []string
		for i, f := range fs {
			facts[i] = store.Fact(f)
			if f.Warning != "" {
				warns = append(warns, f.Warning)
			}
		}
		if len(facts) == 0 {
			facts = nil
		}
		if !slices.Equal(facts, r.Facts) {
			_ = o.dns.SetFacts(ctx, id, r.Name, facts)
		}
		if len(warns) == 0 {
			o.clearProblem(ctx, factAlertKey(id, r.Name))
			continue
		}
		msg := "Connector " + name + ", " + r.Name + ": " + strings.Join(warns, " ")
		if orgID != nil {
			msg = o.connWho(ctx, orgID, name) + ": " + r.Name + ": " + strings.Join(warns, " ")
		}
		o.openProblem(ctx, factAlertKey(id, r.Name), SevWarning, msg)
	}
	o.sweep(ctx, "conn.", func(rest string) bool {
		cid, zone, _ := strings.Cut(rest, ".")
		return !strings.Contains(zone, ".") || cid != id || slices.ContainsFunc(rows, func(r store.DNSDomain) bool { return r.Name == zone })
	})
}

// connCheckEvery is how often the background pass asks each provider.
const connCheckEvery = 15 * time.Minute

func connAlertKey(id string) string { return "alert.conn." + id }

// connWho names a connection on a banner line: an org's with its org first,
// so text the connector wrote cannot read as a message from stackr.
func (o *Orchestrator) connWho(ctx context.Context, orgID *string, name string) string {
	if orgID == nil {
		return "Connector " + name
	}
	slug := *orgID
	if og, err := o.orgs.Get(ctx, slug); err == nil {
		slug = og.Slug
	}
	return "Org " + slug + ", connector " + name
}

// connProblem keeps a banner problem open while c's last check failed.
func (o *Orchestrator) connProblem(ctx context.Context, c store.Connector) {
	if c.CheckError == "" {
		o.clearProblem(ctx, connAlertKey(c.ID))
		return
	}
	msg := "Connector " + c.Name + " fails: " + c.CheckError
	if c.OrgID != nil {
		msg = o.connWho(ctx, c.OrgID, c.Name) + ": check failed: " + c.CheckError
	}
	o.openProblem(ctx, connAlertKey(c.ID), SevWarning, msg)
}

// checkConnectors asks every connector whose last check is older than
// connCheckEvery, so a revoked token or a provider outage shows in the
// banner without anyone opening the page. Runs on the 30s tick.
func (o *Orchestrator) checkConnectors(ctx context.Context) {
	cs, err := o.store.Connectors.ListAll(ctx)
	if err != nil {
		return
	}
	for _, c := range cs {
		if ctx.Err() != nil {
			return
		}
		if c.CheckedAt != nil && time.Since(*c.CheckedAt) < connCheckEvery {
			continue
		}
		// Of marks a connector whose setup is still out at the provider
		// (pending): check leaves those alone.
		if c, err := o.conns.Of(ctx, c.OrgID, c.ID); err == nil {
			o.check(ctx, c)
		}
	}
}

// noteCheck keeps a check's answer on c: err nil is working.
func (o *Orchestrator) noteCheck(ctx context.Context, c *store.Connector, err error) {
	now, msg := time.Now().UTC(), ""
	if err != nil {
		msg = oneLine(refusalOf(err))
		if cr := (connectors.CallerRefused{}); errors.As(err, &cr) {
			msg = oneLine(o.refusedText(ctx, c.OrgID, cr))
		}
	}
	if o.store.Connectors.SetCheck(ctx, c.ID, now, msg) == nil {
		c.CheckedAt, c.CheckError = &now, msg
	}
}

// failed keeps a capability call's provider refusal on connection id, so
// its status says so without a check.
func (o *Orchestrator) failed(ctx context.Context, id string, err error) {
	if err == nil || errors.Is(err, errs.ErrNotFound) {
		return
	}
	c := store.Connector{ID: id}
	if cr := (connectors.CallerRefused{}); errors.As(err, &cr) { // who it is decides what the text offers
		if row, rerr := o.store.Connectors.Get(ctx, id); rerr == nil {
			c.OrgID = row.OrgID
		}
	}
	o.noteCheck(ctx, &c, err)
}

// ConnectorStatus is connection id of orgID (nil = a server one), settings
// stripped, with a check newer than checkTTL: one older is asked again.
func (o *Orchestrator) ConnectorStatus(ctx context.Context, orgID *string, id string) (Connector, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return c, err
	}
	if c.CheckedAt == nil || time.Since(*c.CheckedAt) > checkTTL {
		c = o.check(ctx, c)
	}
	c.Settings = ""
	return c, nil
}

// ConnectorKnown is connection id as stored, with no check made: errs.ErrNotFound
// when it is gone.
func (o *Orchestrator) ConnectorKnown(ctx context.Context, orgID *string, id string) (Connector, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	c.Settings = ""
	return c, err
}

// CheckConnector asks connection id's provider now (Check now).
func (o *Orchestrator) CheckConnector(ctx context.Context, orgID *string, id string) (Connector, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return c, err
	}
	c = o.check(ctx, c)
	c.Settings = ""
	return c, nil
}

// tsRecheck asks again the bound connection's failed check once its connector
// reports good, off the request path. A check stamps CheckedAt, so a provider
// that still refuses is asked at most once a minute.
func (o *Orchestrator) tsRecheck(ctx context.Context, b tsBinding) {
	if b.ConnectorID == "" || b.State != tsActive {
		return
	}
	c, err := o.store.Connectors.Get(ctx, b.ConnectorID)
	if err != nil || c.CheckError == "" || c.CheckedAt != nil && time.Since(*c.CheckedAt) < time.Minute {
		return
	}
	o.detach(ctx, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, connAPIRefresh)
		defer cancel()
		o.recheckFailing(ctx, b.InstallID)
	})
}

// credFields is k's fields an update asks for: its setup's, or for a kind
// whose setup leaves for the provider, its Alt form's; none for a kind
// that offers neither.
func credFields(k connectors.Kind) []connectors.Field {
	steps := k.Steps()
	if connectors.Redirects(k) {
		a, ok := connectors.AlterOf(k)
		if !ok {
			return nil
		}
		steps = a.Alt().Steps
	}
	var out []connectors.Field
	for _, s := range steps {
		out = append(out, s.Fields...)
	}
	return out
}

// ConnectorCredentials is connection id's update form: the fields and the
// non-secret ones' values. No fields: its credentials are not updated in
// place.
func (o *Orchestrator) ConnectorCredentials(ctx context.Context, orgID *string, id string) ([]ConnectorField, map[string]string, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil || c.Pending {
		return nil, nil, err
	}
	k, conn, err := o.open(c)
	if err != nil {
		return nil, nil, err
	}
	v, ok := connectors.ValuerOf(conn)
	if !ok {
		return nil, nil, nil
	}
	cur := v.Values()
	fs := o.formFields(ctx, orgID, credFields(k), cur)
	vals := map[string]string{}
	for _, f := range fs {
		if !f.Secret {
			vals[f.Name] = cur[f.Name]
		}
	}
	return fs, vals, nil
}

// UpdateConnector replaces connection id's credentials with values (a
// secret left empty keeps the stored one), checked by its kind's rules and
// then against the provider: a refusal keeps the old ones. A name that was
// the connection's own follows the new account.
func (o *Orchestrator) UpdateConnector(ctx context.Context, orgID *string, id string, values map[string]string) (Connector, error) {
	// a Tailscale connection told to join again is held as joining from here, until the new device reports
	if installID, was, ok := o.tsRejoinWanted(ctx, orgID, id, values); ok {
		if !o.ts.startRejoin(installID, was) {
			if o.tsUpdating(ctx, installID) {
				return Connector{}, errs.Conflictf("Tailscale is updating. Join again after that.")
			}
			return Connector{}, errs.Conflictf("Tailscale is already joining.")
		}
		// the join finishes whatever the client does: a reload must not orphan the new device
		ctx = context.WithoutCancel(ctx)
		c, err := o.updateConnector(ctx, orgID, id, values)
		if err != nil {
			o.ts.dropRejoin(installID)
		}
		return c, err
	}
	return o.updateConnector(ctx, orgID, id, values)
}

func (o *Orchestrator) updateConnector(ctx context.Context, orgID *string, id string, values map[string]string) (Connector, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return c, err
	}
	if c.Pending {
		return Connector{}, errs.Conflictf("This connector is still being set up.")
	}
	ctx, err = o.connectorAccountWriteContext(ctx, c.Kind)
	if err != nil {
		return Connector{}, err
	}
	k, conn, err := o.open(c)
	if err != nil {
		return Connector{}, err
	}
	v, ok := connectors.ValuerOf(conn)
	raw := credFields(k)
	if !ok || len(raw) == 0 {
		return Connector{}, errs.Refusedf("%s credentials are not updated here", k.Label())
	}
	cur := v.Values()
	fs := o.formFields(ctx, orgID, raw, cur)
	next := k.New()
	// a connection that sends its stored settings with the update keeps a
	// secret that is blank in both: the kind's own setup says if it is needed
	kp, keeps := next.(interface{ Keep(connectors.Conn) })
	if keeps {
		kp.Keep(conn)
	}
	vals := map[string]string{}
	for _, f := range raw {
		if vals[f.Name] = values[f.Name]; f.Secret && vals[f.Name] == "" {
			vals[f.Name] = cur[f.Name]
		}
	}
	DefaultControls(fs, vals)
	var check []connectors.Field
	shown := connectors.Prune(fs, vals)
	connectors.Normalize(shown, vals)
	for _, f := range shown {
		if !keeps || !f.Secret || vals[f.Name] != "" {
			check = append(check, f)
		}
	}
	if err := o.whyNotOffered(ctx, orgID, raw, fs, vals); err != nil {
		return Connector{}, err
	}
	if err := settleNodes(raw, fs, vals); err != nil {
		return Connector{}, err
	}
	if err := connectors.CheckFields(check, vals); err != nil {
		return Connector{}, err
	}
	if o.IsTailscaleConnection(ctx, id) {
		if err := o.checkPrivateRecordMode(ctx, vals["mode"]); err != nil {
			return Connector{}, err
		}
	}
	if err := o.prepareFor(ctx, k, next, vals, orgID == nil); err != nil {
		return Connector{}, err
	}
	if err := next.Setup(vals); err != nil {
		return Connector{}, err
	}
	if !switchedOff(raw, cur, vals) {
		if err := o.ask(ctx, id, k, next); err != nil {
			return Connector{}, err
		}
	}
	b, err := json.Marshal(next)
	if err != nil {
		return Connector{}, err
	}
	if err := json.Unmarshal(b, k.New()); err != nil { // what is saved opens again
		return Connector{}, errs.Refusedf("%s sent settings stackr cannot keep", k.Label())
	}
	name := c.Name
	if name == conn.Name() {
		name = next.Name()
	}
	if err := o.conns.Settle(ctx, id, name, string(b)); err != nil {
		return Connector{}, err
	}
	c.Name = name
	o.noteCheck(ctx, &c, nil)
	c.Settings = ""
	return c, nil
}

// switchedOff is an edit that turns account mail off and changes nothing
// else: it needs no live check, so mail can be stopped while the provider
// is down.
func switchedOff(fs []connectors.Field, cur, vals map[string]string) bool {
	if cur["account_mail"] != "true" || vals["account_mail"] == "true" {
		return false
	}
	for _, f := range fs {
		if f.Name != "account_mail" && vals[f.Name] != cur[f.Name] {
			return false
		}
	}
	return true
}

// RenameConnectorAt renames connection id of orgID (nil = a server one).
func (o *Orchestrator) RenameConnectorAt(ctx context.Context, orgID *string, id, name string) (Connector, error) {
	if orgID == nil {
		sc, err := o.RenameServerConnector(ctx, id, name)
		return sc.Connector, err
	}
	if _, err := o.conns.Of(ctx, orgID, id); err != nil {
		return Connector{}, err
	}
	return o.conns.RenameAny(ctx, id, name)
}

// syncBanner is a records sync's error as the banner shows it: a zone error of
// an org's own connection starts with who it is, so text the connector wrote
// cannot read as a message from stackr.
func (o *Orchestrator) syncBanner(ctx context.Context, err error) string {
	zones, zerr := o.dns.All(ctx)
	if zerr != nil {
		return err.Error()
	}
	var parts []string
	var walk func(error)
	walk = func(e error) {
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, x := range j.Unwrap() {
				walk(x)
			}
			return
		}
		var org *string
		if ze := (*dnscap.ZoneError)(nil); errors.As(e, &ze) {
			if i := slices.IndexFunc(zones, func(z store.DNSDomain) bool { return z.Name == ze.Zone && z.OrgID != nil }); i >= 0 {
				org = zones[i].OrgID
				name := zones[i].ConnectorID
				if c, cerr := o.conns.Of(ctx, zones[i].OrgID, name); cerr == nil {
					name = c.Name
				}
				e = fmt.Errorf("%s: %w", o.connWho(ctx, zones[i].OrgID, name), e)
			}
		}
		msg := named(e) // the admin's banner names the node
		if cr := (connectors.CallerRefused{}); errors.As(e, &cr) {
			msg = strings.ReplaceAll(msg, cr.Error(), o.refusedText(ctx, org, cr))
		}
		parts = append(parts, msg)
	}
	walk(err)
	return strings.Join(parts, "\n")
}
