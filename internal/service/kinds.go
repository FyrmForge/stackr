package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/orgconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// kinds.go is the connectors core: the registered kinds (connectors/all),
// a connection's setup drawn from its kind's steps, its settings blob, and
// the redirect out to a provider and back through ConnectorCallbackPath,
// then on through the provider's install and back to ConnectorReturnPath.
// Features ask for a capability (dnsOf, the git verbs), never a kind.

// A kind's setup, as the panel's add dialog and the wizard draw it.
type (
	ConnectorStep  = connectors.Step
	ConnectorGuide = connectors.Guide
	ConnectorWhen  = connectors.When
	ConnectorField = connectors.Field
	ConnectorOut   = connectors.Out
	ConnectorAlt   = connectors.Alt
)

// Capabilities, as a connection lists them.
const (
	CapDNS      = connectors.CapDNS
	CapGit      = connectors.CapGit
	CapSendMail = connectors.CapSendMail
)

// Field types of a typed setup field.
const (
	FieldText   = connectors.FieldText
	FieldSecret = connectors.FieldSecret
	FieldNumber = connectors.FieldNumber
	FieldSwitch = connectors.FieldSwitch
	FieldChoice = connectors.FieldChoice
)

// ConnectorCallbackPath is the one route a redirect setup comes back to.
const ConnectorCallbackPath = connectors.CallbackPath

// ConnectorReturnPath is the route pattern a provider sends the browser
// back to after a step on its own site (connectors.ReturnPath);
// ConnectorLegacyBack the callback path a kind's apps were registered
// with before the core had one, which hands off to the core's.
const (
	ConnectorReturnPath = "/settings/:kind/installed/:connector"
	ConnectorLegacyBack = "/settings/:kind/callback"
)

// ConnectorKind is a registered kind. Redirects: its setup signs in at the
// provider, so only the panel can add one. Alt: its second way to set up
// (nil = none).
type ConnectorKind struct {
	Name      string          `json:"name"`
	Label     string          `json:"label"`
	Hint      string          `json:"hint"`
	Caps      []string        `json:"capabilities"`
	Steps     []ConnectorStep `json:"steps"`
	Redirects bool            `json:"redirects"`
	Alt       *ConnectorAlt   `json:"alt,omitempty"`
}

// Installed is true for a connector somebody installed, not one built into stackr.
func (k ConnectorKind) Installed() bool { return strings.HasPrefix(k.Name, connectorKindPrefix) }

func kindOf(k connectors.Kind) ConnectorKind {
	out := ConnectorKind{
		Name: k.Name(), Label: k.Label(), Hint: k.Hint(),
		Caps: connectors.Caps(k), Steps: k.Steps(), Redirects: connectors.Redirects(k),
	}
	if a, ok := connectors.AlterOf(k); ok {
		alt := a.Alt()
		out.Alt = &alt
	}
	return out
}

// ConnectorKinds is every registered kind, in the add dialog's order.
func (o *Orchestrator) ConnectorKinds() []ConnectorKind {
	ks := o.kinds.Kinds()
	out := make([]ConnectorKind, len(ks))
	for i, k := range ks {
		out[i] = kindOf(k)
	}
	return out
}

// seen says an entry is offered at a level: a built in kind everywhere, an
// org's installed kind to that org only, a server level one at the server
// level only (org nil). A built in kind that sends mail is server only too.
func seen(e connectors.Entry, org *string) bool {
	switch e.Owner.Scope {
	case connectors.OrgScope:
		return org != nil && *org == e.Owner.Org
	case connectors.ServerScope:
		return org == nil
	}
	// a mail server is the panel's, never an org's
	if slices.Contains(connectors.Caps(e.Kind), CapSendMail) {
		return org == nil
	}
	return true
}

// ConnectorKindsFor is the kinds the add dialog offers at a level: org is
// the org's id, nil for the server level. A mail kind is not offered once
// the server has its one, nor the Tailscale kind once it is connected. cp is the capability the caller wants ("" = all);
// the lookup of the existing mail server runs only when mail kinds count.
func (o *Orchestrator) ConnectorKindsFor(ctx context.Context, org *string, cp string) []ConnectorKind {
	var out []ConnectorKind
	mailHas := false
	if org == nil && (cp == "" || cp == CapSendMail) {
		cs, err := o.conns.ListOf(ctx, nil, CapSendMail, true)
		mailHas = err == nil && len(cs) > 0
	}
	tsKind := o.tsConnectedKind(ctx)
	for _, e := range o.kinds.Entries() {
		if tsKind != "" && e.Kind.Name() == tsKind {
			continue
		}
		if mailHas && slices.Contains(connectors.Caps(e.Kind), CapSendMail) {
			continue
		}
		if seen(e, org) {
			out = append(out, kindOf(e.Kind))
		}
	}
	return out
}

// ConnectorKindFor is kind name as a level may use it; one that is not
// registered, or belongs to another level, is not found.
func (o *Orchestrator) ConnectorKindFor(org *string, name string) (ConnectorKind, error) {
	k, err := o.kindFor(org, name)
	if err != nil {
		return ConnectorKind{}, err
	}
	return kindOf(k), nil
}

func (o *Orchestrator) kindFor(org *string, name string) (connectors.Kind, error) {
	if e, ok := o.kinds.Entry(name); ok && seen(e, org) {
		return e.Kind, nil
	}
	return nil, errs.ErrNotFound
}

func (o *Orchestrator) kind(name string) (connectors.Kind, error) {
	k, ok := o.kinds.Get(name)
	if !ok {
		return nil, errs.ErrNotFound
	}
	return k, nil
}

// FillGuide is a guide line with each {field|fallback} made that field's value in vals, or the fallback.
func FillGuide(line string, vals map[string]string) string { return connectors.Fill(line, vals) }

// GuideSeg is a piece of a guide line, see connectors.Segments.
type GuideSeg = connectors.Seg

// GuideSegments cuts a guide line into its text and its {field|fallback} placeholders.
func GuideSegments(line string) []GuideSeg { return connectors.Segments(line) }

// ConnectorOwner is who a registered kind belongs to.
type ConnectorOwner = connectors.Owner

// AddConnectorKind registers k while stackr runs; a name taken is an error.
func (o *Orchestrator) AddConnectorKind(k connectors.Kind, owner ConnectorOwner) error {
	return o.kinds.Add(k, owner)
}

// ReplaceConnectorKind swaps the registered kind of k's name for k in one step.
func (o *Orchestrator) ReplaceConnectorKind(k connectors.Kind, owner ConnectorOwner) error {
	return o.kinds.Replace(k, owner)
}

// RemoveConnectorKind drops the registered kind called name (never a built
// in one); false when there was none. Connections of it stay stored.
func (o *Orchestrator) RemoveConnectorKind(name string) bool { return o.kinds.Remove(name) }

// ConnectorKindOf is kind name; not registered is not found.
func (o *Orchestrator) ConnectorKindOf(name string) (ConnectorKind, error) {
	k, err := o.kind(name)
	if err != nil {
		return ConnectorKind{}, err
	}
	return kindOf(k), nil
}

// ConnectorPrefill is what field f starts with: the fact it asks for, ""
// for none.
func (o *Orchestrator) ConnectorPrefill(ctx context.Context, f ConnectorField) string {
	if f.Prefill == connectors.ServerIPv4 {
		return o.serverIPv4(ctx)
	}
	return ""
}

// ConnectorAdd is a setup's form values for a connection of Kind, of OrgID
// (nil = the server's); Alt: the values are the kind's second way's. A
// redirect setup also needs User, who must be the one to come back, and
// Return, the panel path it comes back to.
type ConnectorAdd struct {
	OrgID        *string
	Kind         string
	Alt          bool
	Values       map[string]string
	User, Return string
	// MemoryMB and CPU, when set, are the limits the Tailscale install runs
	// with from its join on; they are put back if the add fails. Zero keeps
	// the install's own. Any other kind ignores them.
	MemoryMB int
	CPU      float64
}

// ConnectorAdded is a saved connection and, for a DNS one, its account's
// domains. Out set: the connection waits pending, the browser goes there.
type ConnectorAdded struct {
	Connector Connector     `json:"connector"`
	Domains   []DNSDomain   `json:"domains,omitempty"`
	Out       *ConnectorOut `json:"-"`
}

// AddConnector checks a setup's values by its kind's rules (a DNS one's
// account must list its domains) and saves the connection, or for a
// redirect setup saves it pending and sends the browser to the provider.
// An empty field that asks for a prefill takes it. A server git
// connection is shared with every org from the start (the admin narrows
// it after).
func (o *Orchestrator) AddConnector(ctx context.Context, in ConnectorAdd) (res ConnectorAdded, rerr error) {
	k, err := o.kindFor(in.OrgID, in.Kind)
	if err != nil {
		return ConnectorAdded{}, err
	}
	ctx, err = o.connectorAccountWriteContext(ctx, in.Kind)
	if err != nil {
		return ConnectorAdded{}, err
	}
	steps := k.Steps()
	if in.Alt {
		a, ok := connectors.AlterOf(k)
		if !ok {
			return ConnectorAdded{}, errs.ErrNotFound
		}
		steps = a.Alt().Steps
	}
	var raw []connectors.Field
	for _, s := range steps {
		for _, f := range s.Fields {
			if !f.EditOnly {
				raw = append(raw, f)
			}
		}
	}
	fs := o.formFields(ctx, in.OrgID, raw, nil)
	vals := map[string]string{}
	for _, f := range raw {
		vals[f.Name] = in.Values[f.Name]
	}
	// hidden fields go before anything reads them: no prefill, no check
	DefaultControls(fs, vals)
	shown := connectors.Prune(fs, vals)
	for _, f := range shown {
		if vals[f.Name] == "" {
			vals[f.Name] = o.ConnectorPrefill(ctx, f)
		}
	}
	if err := o.whyNotOffered(ctx, in.OrgID, raw, fs, vals); err != nil {
		return ConnectorAdded{}, err
	}
	if err := settleNodes(raw, fs, vals); err != nil {
		return ConnectorAdded{}, err
	}
	connectors.Normalize(shown, vals)
	if err := connectors.CheckFields(shown, vals); err != nil {
		return ConnectorAdded{}, err
	}
	tsID := ""
	if b, bound, _ := o.tsBindingOf(ctx); bound && k.Name() == connectorKindPrefix+b.InstallID {
		tsID = b.InstallID
		// the one connection of the Tailscale install: guard, set up, save and bind as
		// one, so two adds cannot both pass the guard and both join a device. The join is
		// held on the server from here to the end, for every screen that draws meanwhile.
		if !o.ts.startJoin(b.InstallID) {
			return ConnectorAdded{}, errs.Conflictf("Tailscale is already joining.")
		}
		o.ts.addMu.Lock()
		defer o.ts.addMu.Unlock()
		defer func() {
			o.ts.endJoin(b.InstallID, tsWhy(rerr, "Could not connect. Check the server log."))
			if rerr == nil { // saved: the connector adopts the enrolment on its next poll, so no update until it reports
				o.ts.holdJoin(b.InstallID)
			}
		}()
	}
	// before Setup: a connector that joins something at setup must not run
	// for a connection that is refused anyway
	if err := o.tsGuardAdd(ctx, k.Name()); err != nil {
		return ConnectorAdded{}, err
	}
	if tsID != "" {
		if err := o.checkPrivateRecordMode(ctx, vals["mode"]); err != nil {
			return ConnectorAdded{}, err
		}
		// the limits it joins with; a refused add puts them back
		undo, err := o.tsApplyLimits(ctx, tsID, in.MemoryMB, in.CPU)
		if err != nil {
			return ConnectorAdded{}, err
		}
		defer func() {
			if rerr != nil {
				undo()
			}
		}()
	}
	conn := k.New()
	if err := o.prepareFor(ctx, k, conn, vals, in.OrgID == nil); err != nil {
		return ConnectorAdded{}, err
	}
	if err := conn.Setup(vals); err != nil {
		return ConnectorAdded{}, err
	}
	if _, ok := connectors.MailerOf(conn); ok {
		if err := o.checkMailer(ctx, in.OrgID, conn); err != nil {
			return ConnectorAdded{}, err
		}
	}
	if s, ok := connectors.SettledOf(conn); connectors.Redirects(k) && (!ok || !s.Settled()) {
		c, out, err := o.beginSetup(ctx, in, k, conn)
		return ConnectorAdded{Connector: c, Out: out}, err
	}
	var zones []dnscap.Zone
	if slices.Contains(connectors.Caps(k), CapDNS) {
		p, err := o.dnsConn(k, conn)
		if err != nil {
			return ConnectorAdded{}, err
		}
		if zones, err = p.Zones(ctx); err != nil {
			return ConnectorAdded{}, err
		}
	}
	b, err := json.Marshal(conn)
	if err != nil {
		return ConnectorAdded{}, err
	}
	if err := o.tsGuardAdd(ctx, k.Name()); err != nil {
		return ConnectorAdded{}, err
	}
	c, err := o.conns.Add(ctx, in.OrgID, k.Name(), k.Label(), conn.Name(), hostOf(conn), connectors.Caps(k), string(b))
	if err != nil {
		return ConnectorAdded{}, err
	}
	// The kind may have been removed (an install taken away) while the setup
	// ran: its remove counted the connections first, so this one must not stay.
	if _, ok := o.kinds.Get(k.Name()); !ok {
		if removeErr := o.conns.Remove(context.WithoutCancel(ctx), c.OrgID, c.ID); errors.Is(removeErr, errConnectorLifecycleActive) {
			return ConnectorAdded{}, removeErr
		}
		return ConnectorAdded{}, errs.ErrNotFound
	}
	if err := o.tsBindAdded(ctx, k.Name(), c.ID); err != nil {
		_ = o.store.Connectors.Delete(context.WithoutCancel(ctx), c.ID)
		return ConnectorAdded{}, err
	}
	if c, err = o.shareNew(ctx, c); err != nil {
		return ConnectorAdded{}, err
	}
	out := ConnectorAdded{Connector: c}
	if zones != nil {
		out.Domains = dnscap.States(zones)
	}
	return out, nil
}

// hostOf is the host a git connection serves; "" (the kind) for others.
func hostOf(conn connectors.Conn) string {
	if g, ok := connectors.GitOf(conn); ok {
		return g.Host()
	}
	return ""
}

// shareNew shares a new server git connection with every org.
func (o *Orchestrator) shareNew(ctx context.Context, c store.Connector) (store.Connector, error) {
	if c.OrgID != nil || !connector.IsGit(c) {
		return c, nil
	}
	pending := c.Pending
	c, err := o.conns.SetShares(ctx, c.ID, nil, true)
	c.Pending, c.Settings = pending, ""
	return c, err
}

// pendingTTL is how long a redirect setup waits for the provider; the
// sweep removes one older.
const pendingTTL = time.Hour

// beginSetup saves conn pending, named "<kind> (connecting…)" until the
// provider answers, and returns where the browser goes.
func (o *Orchestrator) beginSetup(ctx context.Context, in ConnectorAdd, k connectors.Kind, conn connectors.Conn) (Connector, *ConnectorOut, error) {
	if in.User == "" || !local(in.Return) {
		return Connector{}, nil, errs.Refusedf("%s signs in on its own site: add it in the panel", k.Label())
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	p := connector.Pending{Nonce: hex.EncodeToString(nonce), User: in.User, Return: in.Return}
	id := uuid.NewString()
	rd, ok := connectors.RedirectorOf(conn)
	if !ok {
		return Connector{}, nil, errs.ErrNotFound
	}
	out, err := rd.Out(ctx, id, o.appBase(ctx)+ConnectorCallbackPath, id+"."+p.Nonce)
	if err != nil {
		return Connector{}, nil, err
	}
	b, err := json.Marshal(conn)
	if err != nil {
		return Connector{}, nil, err
	}
	c := store.Connector{
		ID: id, OrgID: in.OrgID, Kind: k.Name(), Name: k.Label() + " (connecting…)", Host: hostOf(conn),
		CreatedAt: time.Now().UTC(), Capabilities: connectors.Caps(k),
	}
	if in.OrgID == nil { // server connection names are unique
		c.Name = k.Label() + " (connecting… " + id[:8] + ")"
	}
	if c, err = o.conns.Pend(ctx, c, k.Label(), p, string(b)); err != nil {
		return Connector{}, nil, err
	}
	c, err = o.shareNew(ctx, c)
	return c, &out, err
}

// ResumeConnector is where the browser goes to finish pending connection id
// of orgID (nil = the server's), which only userID, who began it, may do.
// It also returns the kind.
func (o *Orchestrator) ResumeConnector(ctx context.Context, orgID *string, userID, id string) (ConnectorOut, ConnectorKind, error) {
	if _, err := o.conns.Of(ctx, orgID, id); err != nil {
		return ConnectorOut{}, ConnectorKind{}, err
	}
	c, p, blob, err := o.conns.Pending(ctx, id)
	if err != nil {
		return ConnectorOut{}, ConnectorKind{}, err
	}
	if p.User != userID || time.Since(c.CreatedAt) > pendingTTL {
		return ConnectorOut{}, ConnectorKind{}, errs.Refusedf("this setup is not yours to finish; start again")
	}
	k, err := o.kind(c.Kind)
	if err != nil {
		return ConnectorOut{}, ConnectorKind{}, err
	}
	conn := k.New()
	if err := json.Unmarshal([]byte(blob), conn); err != nil {
		return ConnectorOut{}, ConnectorKind{}, err
	}
	r, ok := connectors.RedirectorOf(conn)
	if !ok {
		return ConnectorOut{}, ConnectorKind{}, errs.ErrNotFound
	}
	out, err := r.Out(ctx, id, o.appBase(ctx)+ConnectorCallbackPath, id+"."+p.Nonce)
	return out, kindOf(k), err
}

// CancelConnectorSetup removes connection id of orgID (nil = the server's)
// while its provider has not answered. One already gone or connected is left alone.
func (o *Orchestrator) CancelConnectorSetup(ctx context.Context, orgID *string, id string) error {
	_, err := o.conns.Of(ctx, orgID, id)
	if err == nil {
		_, _, _, err = o.conns.Pending(ctx, id)
	}
	if errors.Is(err, errs.ErrNotFound) {
		return nil // already gone, swept or connected
	}
	if err != nil {
		return err
	}
	return o.conns.Remove(ctx, orgID, id)
}

// local: a panel path, never another site.
func local(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "/\\")
}

// ConnectorBack takes a provider's callback: the state must match a
// pending setup's and userID must be who began it, or a stray callback
// could finish someone else's. It saves the connection and returns where
// the browser goes: the provider's install page for a kind installed
// there (which brings it on to the panel path the setup began on), else
// that path ("" for a setup begun before one was kept).
func (o *Orchestrator) ConnectorBack(ctx context.Context, userID string, q url.Values) (string, error) {
	id, nonce, _ := strings.Cut(q.Get("state"), ".")
	refused := errs.Refusedf("this callback does not match a connector being set up; start again")
	c, p, blob, err := o.conns.Pending(ctx, id)
	if errors.Is(err, errs.ErrNotFound) {
		return "", refused
	}
	if err != nil {
		return "", err
	}
	if p.User != userID || time.Since(c.CreatedAt) > pendingTTL || subtle.ConstantTimeCompare([]byte(p.Nonce), []byte(nonce)) != 1 {
		return "", refused
	}
	ctx, err = o.connectorAccountWriteContext(ctx, c.Kind)
	if err != nil {
		return "", err
	}
	k, err := o.kind(c.Kind)
	if err != nil {
		return "", err
	}
	conn := k.New()
	if err := json.Unmarshal([]byte(blob), conn); err != nil {
		return "", err
	}
	r, ok := connectors.RedirectorOf(conn)
	if !ok {
		return "", refused
	}
	if err := r.Back(ctx, q); err != nil {
		return "", err
	}
	b, err := json.Marshal(conn)
	if err != nil {
		return "", err
	}
	if err := o.conns.Settle(ctx, id, conn.Name(), string(b)); err != nil {
		return "", err
	}
	if i, ok := connectors.InstallerOf(conn); ok {
		return i.Install(o.ReturnState(p.Return)), nil
	}
	return p.Return, nil
}

// ReturnState is the state a provider carries back to ConnectorReturnPath
// so the browser lands on path: path and its MAC, so a link cannot send
// it elsewhere. "" for no path.
func (o *Orchestrator) ReturnState(path string) string {
	if !local(path) {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(path)) + "." + o.returnMAC(path)
}

// ReturnTo is the panel path a ReturnState stands for; false when it is
// none (a provider's later visit carries none).
func (o *Orchestrator) ReturnTo(state string) (string, bool) {
	enc, mac, _ := strings.Cut(state, ".")
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil || !local(string(b)) || !hmac.Equal([]byte(mac), []byte(o.returnMAC(string(b)))) {
		return "", false
	}
	return string(b), true
}

func (o *Orchestrator) returnMAC(path string) string {
	m := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	m.Write([]byte("connector-return\x00" + path))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// appBase is the panel's URL as a provider must reach it: BaseURL with its
// host swapped for the panel_domain setting when one is set (scheme and
// port kept), so a connection made after the panel moved does not register
// the old host.
func (o *Orchestrator) appBase(ctx context.Context) string {
	host, _ := o.settings.Get(ctx, "panel_domain")
	return withHost(o.cfg.BaseURL, host)
}

func withHost(base, host string) string {
	base = strings.TrimRight(base, "/")
	u, err := url.Parse(base)
	if host == "" || err != nil || u.Host == "" {
		return base
	}
	if p := u.Port(); p != "" {
		host += ":" + p
	}
	u.Host = host
	return strings.TrimRight(u.String(), "/")
}

// ConnectorsAt is orgID's connections of registered kinds (nil = the
// server's), settings stripped; none still pending.
func (o *Orchestrator) ConnectorsAt(ctx context.Context, orgID *string) ([]Connector, error) {
	return o.conns.ListOf(ctx, orgID, "", false)
}

// ConnectorRows is ConnectorsAt with the pending ones (Pending set), for
// a list that shows them waiting.
func (o *Orchestrator) ConnectorRows(ctx context.Context, orgID *string) ([]Connector, error) {
	return o.conns.ListOf(ctx, orgID, "", true)
}

// ConnectorAt is one of them, settings stripped.
func (o *Orchestrator) ConnectorAt(ctx context.Context, orgID *string, id string) (Connector, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	c.Settings = ""
	return c, err
}

// RemoveConnector removes one of them, each capability cleaning up after
// itself first: a DNS one's managed domains as UnmanageDNSDomain does,
// refused while a tile uses one; a server git one refused while a binding
// names it.
func (o *Orchestrator) RemoveConnector(ctx context.Context, orgID *string, id string) error {
	_, err := o.removeConnector(ctx, orgID, id, false)
	return err
}

// removeConnectorPlain removes connection c, which is not the Tailscale one.
func (o *Orchestrator) removeConnectorPlain(ctx context.Context, orgID *string, id string, c store.Connector) error {
	if connector.Has(c, CapGit) && orgID == nil {
		if err := o.unbound(ctx, id); err != nil {
			return err
		}
	}
	if connector.Has(c, CapDNS) {
		if err := o.forgetAll(ctx, c); err != nil {
			return err
		}
		defer o.dnsChanged(ctx)
	}
	return o.conns.Remove(ctx, orgID, id)
}

// open is connection c's kind and its settings decoded. A failed call
// through its node says nothing of the node (an org may be the caller);
// openAs named is for a server admin's own verb.
func (o *Orchestrator) open(c store.Connector) (connectors.Kind, connectors.Conn, error) {
	return o.openAs(c, false)
}

func (o *Orchestrator) openAs(c store.Connector, named bool) (connectors.Kind, connectors.Conn, error) {
	k, err := o.kind(c.Kind)
	if err != nil {
		return nil, nil, err
	}
	conn := k.New()
	if err := json.Unmarshal([]byte(c.Settings), conn); err != nil {
		return nil, nil, err
	}
	o.prepare(context.Background(), conn, named)
	return k, conn, nil
}

// dnsOf is connection c's DNS capability.
func (o *Orchestrator) dnsOf(c store.Connector) (dnscap.Provider, error) {
	return o.dnsOfAs(c, false)
}

// dnsOfAs is dnsOf; named as openAs.
func (o *Orchestrator) dnsOfAs(c store.Connector, named bool) (dnscap.Provider, error) {
	k, conn, err := o.openAs(c, named)
	if err != nil {
		return nil, err
	}
	return o.dnsConn(k, conn)
}

// dnsConn is conn as a DNS provider; WithDNS's fake when one is set.
func (o *Orchestrator) dnsConn(k connectors.Kind, conn connectors.Conn) (dnscap.Provider, error) {
	if o.dnsOpen != nil {
		var m DNSCreds
		b, _ := json.Marshal(conn)
		_ = json.Unmarshal(b, &m)
		return o.dnsOpen(k.Name(), m)
	}
	p, ok := connectors.DNSOf(conn)
	if !ok {
		return nil, errs.ErrNotFound
	}
	return p, nil
}

// tileIngressOf is connection c's TileIngress capability, nil when it has
// none.
func (o *Orchestrator) tileIngressOf(c store.Connector) (connectors.TileIngress, error) {
	p, err := o.dnsOf(c)
	if err != nil {
		return nil, err
	}
	ti, _ := connectors.TileIngressOf(p)
	return ti, nil
}

// label is kind's label, the kind itself when not registered.
func (o *Orchestrator) label(kind string) string {
	if k, err := o.kind(kind); err == nil {
		return k.Label()
	}
	return kind
}

// repoURL is raw in the one stored spelling of a repo: the spelling of the
// connection that owns it, else of a kind that would; raw trimmed when
// none does. A repo no connection owns is refused where it is cloned.
func (o *Orchestrator) repoURL(ctx context.Context, raw string) string {
	cs, _ := o.conns.Gits(ctx)
	if u := o.conns.RepoURL(cs, raw); u != strings.TrimSpace(raw) {
		return u
	}
	for _, k := range o.kinds.Kinds() {
		if g, ok := connectors.GitOf(k.New()); ok {
			if u, ok := g.RepoURL(strings.TrimSpace(raw)); ok {
				return u
			}
		}
	}
	return strings.TrimSpace(raw)
}

// spell is repoURL for a file's flows, which run without a context.
func (o *Orchestrator) spell(ctx context.Context) func(string) string {
	return func(raw string) string { return o.repoURL(ctx, raw) }
}

// parseOrgFile is an org config file parsed, its repos spelled by the
// connections that own them.
func (o *Orchestrator) parseOrgFile(ctx context.Context, data []byte) (*orgconfig.File, error) {
	f, err := orgconfig.Parse(data)
	if err == nil {
		f.RepoURLs(o.spell(ctx))
	}
	return f, err
}

// parseServerFile is parseOrgFile for the server config file.
func (o *Orchestrator) parseServerFile(ctx context.Context, data []byte) (*serverconfig.File, error) {
	f, err := serverconfig.Parse(data)
	if err == nil {
		f.RepoURLs(o.spell(ctx))
	}
	return f, err
}
