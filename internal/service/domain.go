package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	Domain       = store.Domain
	DomainSpec   = domain.Spec // RawCaddy is admin-only: only SetRawCaddy writes it
	DomainExtras = domain.Extras
	// ForwardAuth is the forward-auth block of DomainExtras.
	ForwardAuth = domain.ForwardAuth
	// BasicAuth is the gate block of DomainExtras: a user and a password reference.
	BasicAuth = domain.BasicAuth
)

func (o *Orchestrator) Domains(ctx context.Context, tileID string) ([]Domain, error) {
	ds, err := o.domains.ListByTile(ctx, tileID)
	for i := range ds {
		ds[i] = redact(ds[i])
	}
	return ds, err
}

// redact blanks a basic-auth password on the way out: reads never carry a
// secret. UpdateDomain keeps the stored password when the same user comes
// back with an empty one, so a read-then-write round trip changes nothing.
func redact(d Domain) Domain {
	var x DomainExtras
	if json.Unmarshal([]byte(d.ProxyJSON), &x) != nil || x.BasicAuth == nil || x.BasicAuth.Password == "" {
		return d
	}
	x.BasicAuth.Password = ""
	if b, err := json.Marshal(x); err == nil {
		d.ProxyJSON = string(b)
	}
	return d
}

// AttachDomain adds a host to a tile and pushes the proxy config. Port 0 =
// the tile's container port. RawCaddy is ignored: SetRawCaddy writes it.
// Auto takes the tile's generated name under the nearest domain resource
// visible to its stack and records that resource; the host given is
// ignored. Otherwise the host is a literal: no resource named it, and it
// takes the squat check (a generated name's first label is the tile's
// slug, which may be another org's).
//
// A host in a managed domain the tile's org may use gets its DNS records;
// one whose name already has a record stackr did not create is refused
// (*RecordTaken) unless AttachDomainReplace, which takes that record over.
func (o *Orchestrator) AttachDomain(ctx context.Context, tileID string, s DomainSpec) (Domain, error) {
	return o.AttachDomainReplace(ctx, tileID, s, false)
}

// AttachDomainReplace is AttachDomain; replace takes over a record stackr
// did not create on the host's name.
func (o *Orchestrator) AttachDomainReplace(ctx context.Context, tileID string, s DomainSpec, replace bool) (Domain, error) {
	s.RawCaddy = ""
	s.ResourceID = nil
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return Domain{}, err
	}
	if tile.RunToCompletion(t.Kind) {
		return Domain{}, errs.Invalidf("domains", "a %s has no endpoint; domains do not apply", t.Kind)
	}
	if s.Auto {
		host, res, err := o.autoHost(ctx, t)
		if err != nil {
			return Domain{}, err
		}
		if err := o.checkRouteHost(ctx, host); err != nil {
			return Domain{}, err
		}
		s.Host = host
		s.ResourceID = &res.ID
	} else if err := o.checkSquat(ctx, t, s.Host); err != nil {
		return Domain{}, err
	}
	if err := o.checkNotCustom(ctx, s.Host); err != nil {
		return Domain{}, err
	}
	zone, err := o.checkManagedHost(ctx, t, s.Host, s.Auto, replace)
	if err != nil {
		return Domain{}, err
	}
	if s.Port == 0 {
		s.Port = t.ContainerPort
	}
	s.TileIngress = normIngress(s.TileIngress)
	if err := o.checkTileIngress(ctx, t, s.Host, s.TileIngress); err != nil {
		return Domain{}, err
	}
	if err := o.checkIngressLockOf(ctx, t, s.Host, s.TileIngress); err != nil {
		return Domain{}, err
	}
	unlock := o.lockIngress()
	defer unlock()
	// who holds the name is read again under the lock: the provider was asked
	// without it, and another org may have taken the host meanwhile
	if s.Auto {
		err = o.checkRouteHost(ctx, s.Host)
	} else {
		err = o.checkSquat(ctx, t, s.Host)
	}
	if err == nil {
		err = o.checkNotCustom(ctx, s.Host)
	}
	if err != nil {
		return Domain{}, err
	}
	if err := o.guardTileRow(ctx, t, "", s.Host, s.TileIngress, s.Confirm); err != nil {
		return Domain{}, err
	}
	cs, err := o.tiles.Replicas(ctx, t)
	if err != nil {
		return Domain{}, err
	}
	var ids []string
	for _, c := range cs {
		if !c.HostNetwork { // on the host's network: no ingress network to join
			ids = append(ids, c.ID)
		}
	}
	if o.envRemote(ctx, t.EnvironmentID) { // a worker's tile is reached by VIP over the tunnel
		ids = nil
	}
	d, err := o.domains.Attach(ctx, tileID, s, o.dns01(ctx, s.Host), ids)
	unlock()
	if err != nil {
		return d, err
	}
	// The row is saved: the records and the proxy push follow off the request,
	// the row reads "applying" until a push that carries it lands.
	reroute := len(ids) > 0
	err = o.applyAsync(ctx, d.ID, func(ctx context.Context) error {
		if reroute {
			// The replicas joined the ingress network after they started: a tile
			// with no internet has that address dropped before the proxy can
			// route to it, not at the minute tick.
			o.rerouteControllerVIPs(ctx) // reroute is set only for a controller tile
		}
		err := o.syncWithDNS(ctx, zone, d.Host, replace)
		if err == nil && d.HTTPS {
			// probe now, so the row is not "not checked yet" until the next daily pass
			o.detach(ctx, func(ctx context.Context) { _, _ = o.recheckCert(ctx, tileID, d.Host) })
		}
		return err
	})
	return redact(d), o.noted(ctx, err, securitylog.DomainAttach, "domain", d.ID, "host="+d.Host)
}

// checkManagedHost is the managed domain host sits in ("" = none) when the
// tile's org may use it, refusing a literal host in one it may not and a
// name whose record stackr did not create (unless replace). An auto name in
// a domain its org may not use is not managed: no records, no refusal.
func (o *Orchestrator) checkManagedHost(ctx context.Context, t Tile, host string, auto, replace bool) (string, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.HasPrefix(host, "*.") {
		return "", nil
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return "", err
	}
	z, ok, err := o.managedZone(ctx, org, host)
	if _, refused := errs.IsConflict(err); refused && auto {
		return "", nil
	}
	if err != nil || !ok {
		return "", err
	}
	if !auto { // a typed name is refused outright; an auto one waits for the IP
		if err := o.checkIngressIP(ctx, t, host); err != nil {
			return "", err
		}
	}
	return z.Name, o.checkRecordFree(ctx, z, host, replace)
}

// checkIngressIP refuses host when the tile's ingress node has no public
// address for its records.
func (o *Orchestrator) checkIngressIP(ctx context.Context, t Tile, host string) error {
	node, err := o.IngressFor(ctx, t.ID)
	if err != nil {
		return err
	}
	if node == "" {
		if node, err = o.DefaultIngress(ctx); err != nil {
			return err
		}
	}
	v4, v6, name, err := o.nodeAddrs(ctx, node)
	if err != nil {
		return err
	}
	if !v4.IsValid() && !v6.IsValid() {
		return o.noPublicIP(ctx, node, name, host)
	}
	return nil
}

// syncWithDNS pushes the proxy and, for a host in managed zone, writes its
// records first so a refusal or a provider error on that zone reaches the
// caller (another zone's trouble is the log's).
func (o *Orchestrator) syncWithDNS(ctx context.Context, zone, host string, replace bool) error {
	if zone == "" {
		return o.sync.Sync(ctx)
	}
	err := dnsErrFor(o.reconcileDNS(ctx, map[string]bool{host: replace}), zone, host)
	if serr := o.sync.Sync(ctx); err == nil {
		err = serr
	}
	return err
}

// dnsErrFor keeps the parts of a reconcile's error about zone and host.
func dnsErrFor(err error, zone, host string) error {
	var out []error
	var walk func(error)
	walk = func(e error) {
		var ze *dnscap.ZoneError
		var rt *RecordTaken
		var np *NoPublicIP
		if j, ok := e.(interface{ Unwrap() []error }); ok { // a join: each part on its own
			for _, x := range j.Unwrap() {
				walk(x)
			}
			return
		}
		switch {
		case e == nil:
		case errors.As(e, &np):
			if slices.Contains(np.Hosts, host) {
				out = append(out, &NoPublicIP{NodeID: np.NodeID, Node: np.Node, Hosts: []string{host}, Automatic: np.Automatic})
			}
		case errors.As(e, &rt):
			if slices.Contains(rt.Hosts, host) {
				out = append(out, &RecordTaken{Hosts: []string{host}})
			}
		case errors.As(e, &ze):
			if ze.Zone == zone {
				out = append(out, e)
			}
		default:
			out = append(out, e)
		}
	}
	walk(err)
	return errors.Join(out...)
}

// UpdateDomain replaces the domain's spec; the stored raw Caddy route stays
// (only SetRawCaddy, an admin verb, writes it), and so do the resource that
// named the host and its auto mark while the host stays. Only a new host
// takes the squat check: a kept one passed it, or was generated.
func (o *Orchestrator) UpdateDomain(ctx context.Context, id string, s DomainSpec) (Domain, error) {
	return o.UpdateDomainReplace(ctx, id, s, false)
}

// UpdateDomainReplace is UpdateDomain; replace takes over a record stackr
// did not create on a new host's name.
func (o *Orchestrator) UpdateDomainReplace(ctx context.Context, id string, s DomainSpec, replace bool) (Domain, error) {
	if strings.TrimSpace(s.Host) == "" { // before any question that would name it
		return Domain{}, errs.Invalidf("host", "%q is not a host name", s.Host)
	}
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return d, err
	}
	t, err := o.tiles.Get(ctx, d.TileID)
	if err != nil {
		return d, err
	}
	sameHost := strings.EqualFold(strings.TrimSpace(s.Host), d.Host)
	zone := ""
	if !sameHost {
		if err := o.checkSquat(ctx, t, s.Host); err != nil {
			return d, err
		}
		if err := o.checkNotCustom(ctx, s.Host); err != nil {
			return d, err
		}
		if err := o.checkMovedRecords(ctx, t, s.Host, s.TileIngress, d.Records, true); err != nil {
			return d, err
		}
		if zone, err = o.checkManagedHost(ctx, t, s.Host, false, replace); err != nil {

			return d, err
		}
	}
	// the provider was asked above, without the lock; the guard's check and
	// the write below are one step under it, on the row as it stands now
	unlock := o.lockIngress()
	defer unlock()
	was := d
	if d, err = o.domains.Get(ctx, id); err != nil {
		return d, err
	}
	if !strings.EqualFold(d.Host, was.Host) {
		return d, errs.Conflictf("%s changed while it was checked; try again", was.Host)
	}
	if !sameHost { // who owns a name is read under the lock too: two orgs cannot both pass it
		if err := o.checkSquat(ctx, t, s.Host); err != nil {
			return d, err
		}
		if err := o.checkNotCustom(ctx, s.Host); err != nil {
			return d, err
		}
	}
	if s.Port == 0 {
		s.Port = d.ContainerPort
	}
	s.TileIngress = normIngress(s.TileIngress)
	if s.KeepTileIngress {
		// a kept name that the new host's domain does not offer is dropped,
		// not refused: the caller never sent it
		s.TileIngress = d.TileIngress
		if !sameHost {
			err := o.checkTileIngress(ctx, t, s.Host, s.TileIngress)
			_, invalid := errs.IsInvalid(err)
			_, conflict := errs.IsConflict(err)
			switch {
			case (invalid || conflict) && s.TileIngress == tailscaleIngress:
				return d, err // a private way in is never dropped to public
			case invalid || conflict:
				s.TileIngress = ""
			case err != nil:
				return d, err
			}
		}
	}
	if !sameHost || s.TileIngress != d.TileIngress { // a kept name passed once; an edit of something else must not trip on it
		if err := o.checkTileIngress(ctx, t, s.Host, s.TileIngress); err != nil {
			return d, err
		}
		if err := o.checkIngressLockOf(ctx, t, s.Host, s.TileIngress); err != nil {
			return d, err
		}
		if err := o.guardTileRow(ctx, t, d.ID, s.Host, s.TileIngress, s.Confirm); err != nil {
			return d, err
		}
		if sameHost && zone == "" { // the same name, another ingress: its records change
			org, err := o.tileOrg(ctx, t)
			if err != nil {
				return d, err
			}
			if z, ok, _ := o.managedZone(ctx, org, d.Host); ok {
				zone = z.Name
			}
		}
	}
	s.RawCaddy = d.RawCaddy
	s.Records = d.Records // only the records verbs change them
	s.ResourceID = nil
	s.Auto = false
	if sameHost {
		s.ResourceID = d.ResourceID
		s.Auto = d.Auto
	}
	if a := s.Extras.BasicAuth; a != nil && a.Password == "" {
		var old DomainExtras
		if json.Unmarshal([]byte(d.ProxyJSON), &old) == nil && old.BasicAuth != nil && old.BasicAuth.User == a.User {
			a.Password = old.BasicAuth.Password
		}
	}
	d, err = o.domains.Update(ctx, d, s, o.dns01(ctx, s.Host))
	unlock()
	if err != nil {
		return d, err
	}
	if err := o.retainGrant(ctx, t, true); err != nil { // a changed forward auth host loses its line: the new one asks
		return d, err
	}
	return redact(d), o.noted(ctx, o.syncWithDNS(ctx, zone, d.Host, replace), securitylog.DomainUpdate, "domain", d.ID, "host="+d.Host)
}

// SetRawCaddy replaces the domain's generated route with raw, verbatim; ""
// goes back to the generated one. Admin only.
func (o *Orchestrator) SetRawCaddy(ctx context.Context, id, raw string) (Domain, error) {
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return d, err
	}
	s, err := specOf(d)
	if err != nil {
		return d, err
	}
	s.RawCaddy = raw
	if d, err = o.domains.Update(ctx, d, s, o.dns01(ctx, s.Host)); err != nil {
		return d, err
	}
	return redact(d), o.noted(ctx, o.sync.Sync(ctx), securitylog.DomainRawCaddy, "domain", d.ID, "host="+d.Host)
}

// specOf is a stored row as the spec that writes it back unchanged: its raw
// route, auto mark and resource included. d must not be redacted.
func specOf(d Domain) (DomainSpec, error) {
	x, err := domain.ExtrasOf(d)
	s := DomainSpec{
		Host:       d.Host,
		Path:       d.Path,
		Port:       d.ContainerPort,
		HTTPS:      &d.HTTPS,
		ForceHTTPS: &d.ForceHTTPS,
		RedirectTo: d.RedirectTo,
		Auto:       d.Auto,
		ResourceID: d.ResourceID,
		Extras:     x,
		RawCaddy:   d.RawCaddy,
		Records:    d.Records,

		TileIngress: d.TileIngress,
	}
	return s, err

}

// refreshAutoHosts runs after a rename moved a slug an auto domain's host
// is made of (org, stack, env or tile): each auto row of ts takes the host
// AttachDomain would give it now, and the proxy config is pushed once if
// one moved. Nothing redeploys: the route is all that names the host.
// ponytail: only renames call it. A reorder that moves the default env, or
// a domain resource added or removed that changes the nearest one, leaves
// the host until the stack's next promote. Under the org's own resource the
// org slug is in the resource's host, which a rename does not move.
func (o *Orchestrator) refreshAutoHosts(ctx context.Context, ts []Tile) ([]string, error) {
	return o.refreshAutoHostsGuarded(ctx, ts, nil)
}

// autoHostRows are the rows of env id's tiles that the generated names move
// when the env is renamed to slug: the guard of the rename lays them over the
// stored rows, so one yes names the new hosts and nothing asks afterwards.
func (o *Orchestrator) autoHostRows(ctx context.Context, id, slug string) ([]hostRow, error) {
	ms, err := o.autoMoves(ctx, id, slug)
	rows := make([]hostRow, len(ms))
	for i, m := range ms {
		rows[i] = hostRow{ID: m.row.ID, Host: m.host, Explicit: m.row.TileIngress}
	}
	return rows, err
}

// autoMove is a generated row and the host the env's new slug gives it.
type autoMove struct {
	row   store.Domain
	host  string
	resID string
}

// autoMoves is the generated rows of env id that move when it takes slug,
// every refusal their move would meet already checked.
func (o *Orchestrator) autoMoves(ctx context.Context, id, slug string) ([]autoMove, error) {
	ts, err := o.tiles.List(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []autoMove
	for _, t := range ts {
		ds, err := o.domains.ListByTile(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			if !d.Auto || generatedRedirect(d) {
				continue
			}
			host, res, err := o.autoHostAs(ctx, t, slug)
			if err != nil {
				return nil, err
			}
			if host == d.Host {
				continue
			}
			// every refusal the move would meet comes now, before the rename commits
			if err := o.checkAutoMove(ctx, t, d, host); err != nil {
				return nil, err
			}
			for _, m := range out { // two generated rows cannot land on one address
				if m.host == host && domain.PathKey(m.row.Path) == domain.PathKey(d.Path) {
					return nil, errs.Conflictf("%s%s would be the new address of two rows", host, d.Path)
				}
			}
			out = append(out, autoMove{row: d, host: host, resID: res.ID})
		}
	}
	return out, nil
}

// refreshAutoHostsGuarded is refreshAutoHosts; approved is the hosts the
// caller's guard already named and got a yes for (autoHostRows). A move that
// would flip an address between public and private, or any not in approved
// as it stands now, has nobody to ask (the rename is in): that row stays on
// its old name and the returned lines say so.
func (o *Orchestrator) refreshAutoHostsGuarded(ctx context.Context, ts []Tile, approved map[string]bool) (held []string, err error) {
	moved := false
	for _, t := range ts {
		ds, err := o.domains.ListByTile(ctx, t.ID)
		if err != nil {
			return held, err
		}
		for _, d := range ds {
			if !d.Auto || generatedRedirect(d) {
				continue
			}
			host, res, err := o.autoHost(ctx, t)
			if err != nil {
				return held, err
			}
			if host == d.Host {
				continue
			}
			if err := o.checkAutoMove(ctx, t, d, host); err != nil {
				if moveRefused(err) {
					held = append(held, d.Host+" stays on its old name: "+err.Error())
					continue
				}
				return held, err
			}
			s, err := specOf(d)
			if err != nil {
				return held, err
			}
			s.Host = host
			s.ResourceID = &res.ID
			// the row joins the rows of the host it moves to: its own ingress is written
			// to them, or it takes theirs
			unlock := o.lockIngress()
			if err := o.guardTileRow(ctx, t, d.ID, host, s.TileIngress, ""); err != nil {
				var cn *ConfirmNeeded
				isAsk := errors.As(err, &cn)
				if !isAsk || !confirmedBy(cn, approved) {
					unlock()
					if isAsk {
						held = append(held, d.Host+" stays on its old name: "+host+" would change who can reach it. Move it by hand.")
						continue
					}
					if moveRefused(err) {
						held = append(held, d.Host+" stays on its old name: "+err.Error())
						continue
					}
					return held, err
				}
			}
			_, err = o.domains.Update(ctx, d, s, o.dns01(ctx, s.Host))
			unlock()
			if err != nil {
				if moveRefused(err) {
					held = append(held, d.Host+" stays on its old name: "+err.Error())
					continue
				}
				return held, err
			}
			if err := o.repointRedirects(ctx, d.Host, host); err != nil {
				return held, err
			}
			moved = true
		}
	}
	if !moved {
		return held, nil
	}
	return held, o.sync.Sync(ctx)
}

// repointRedirects sends every generated redirect that pointed at from to
// to: the row it was made for moved, and a redirect to a host nothing serves
// is dead.
func (o *Orchestrator) repointRedirects(ctx context.Context, from, to string) error {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range ds {
		if !generatedRedirect(r) || r.RedirectTo != from {
			continue
		}
		s, err := specOf(r)
		if err != nil {
			return err
		}
		s.RedirectTo = to
		if _, err := o.domains.Update(ctx, r, s, o.dns01(ctx, s.Host)); err != nil {
			return err
		}
	}
	return nil
}

func (o *Orchestrator) DetachDomain(ctx context.Context, id string) error {
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := o.domains.Detach(ctx, d); err != nil {
		return err
	}
	if t, err := o.tiles.Get(ctx, d.TileID); err == nil {
		if err := o.retainGrant(ctx, t, true); err != nil { // its direct line goes with it
			return err
		}
	}
	o.domApply.clear(id)
	err = o.applyAsync(ctx, "", func(ctx context.Context) error { return o.sync.Sync(ctx) })
	return o.noted(ctx, err, securitylog.DomainDetach, "domain", id, "host="+d.Host)
}

// SyncProxy rebuilds and pushes the whole proxy config now.
func (o *Orchestrator) SyncProxy(ctx context.Context) error { return o.sync.Sync(ctx) }

// checkSquat refuses a host leading with another org's slug (the tile's own
// org never counts against it, leaf/domainres CheckOrgSquat), the panel's host
// and a host an external route holds.
func (o *Orchestrator) checkSquat(ctx context.Context, t Tile, host string) error {
	st, err := o.stacks.Get(ctx, t.StackID)
	if err != nil {
		return err
	}
	orgs, err := o.orgs.ListAll(ctx)
	if err != nil {
		return err
	}
	host = canonHost(host) // the form the leaf stores: no trailing dot
	if err := domainres.CheckOrgSquat(host, st.OrgID, orgs); err != nil {
		return err
	}
	if err := o.checkPanelTaken(ctx, host); err != nil {
		return err
	}
	if err := o.checkOtherOrgHost(ctx, t.ID, st.OrgID, host); err != nil {
		return err
	}
	return o.checkRouteHost(ctx, host)
}

// hostsOverlap says whether two hosts can answer the same name: equal, or one
// a wildcard covering the other.
func hostsOverlap(a, b string) bool {
	under := func(w, h string) bool { // a wildcard covers one label
		if !strings.HasPrefix(w, "*.") {
			return false
		}
		l, ok := strings.CutSuffix(h, w[1:])
		return ok && l != "" && !strings.Contains(l, ".")
	}
	return a == b || under(a, b) || under(b, a)
}

// checkOtherOrgHost refuses a host another org's tile already holds, on any
// path, wildcards counted.
func (o *Orchestrator) checkOtherOrgHost(ctx context.Context, tileID, orgID, host string) error {
	host = canonHost(host)
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if d.TileID == tileID || !hostsOverlap(host, d.Host) {
			continue
		}
		ot, err := o.tiles.Get(ctx, d.TileID)
		if err != nil {
			return err
		}
		ost, err := o.stacks.Get(ctx, ot.StackID)
		if err != nil {
			return err
		}
		if ost.OrgID != orgID {
			return errs.Conflictf("%s is in use by another organization.", host)
		}
	}
	return nil
}

// Wildcard says whether any domain is managed, so wildcard certificates
// (DNS-01) are issued; without one every host gets its own, under Let's
// Encrypt's weekly limit per domain.
func (o *Orchestrator) Wildcard(ctx context.Context) bool { return len(o.managedDomains(ctx)) > 0 }

// dns01 says whether host, when a wildcard, can get its certificate: it is
// under a managed domain, whose DNS-01 challenge stackrd answers.
func (o *Orchestrator) dns01(ctx context.Context, host string) bool {
	return domain.ManagedOf(host, o.managedDomains(ctx)) != ""
}

// Route is one domain the env's proxy serves, with the tile it lands on.
type Route struct {
	Domain
	Tile string `json:"tile"` // the tile's name
}

// GateInfo is a domain's gate for the panel: the user as written and why the
// address is locked ("" = not locked).
type GateInfo = deploy.GateInfo

// GateUnreadable is the lock reason of a row whose proxy settings cannot be
// read: a row that also says why it is left out need not say it twice.
const GateUnreadable = deploy.GateUnreadable

// DomainGates is the gate of each domain id of env envID, in one pass: one
// read of the domains and of the env's tiles, then Gates. A domain with no
// gate is absent from the map; one that fails to read is locked with the
// error as its reason.
func (o *Orchestrator) DomainGates(ctx context.Context, envID string, ids []string) map[string]GateInfo {
	out := map[string]GateInfo{}
	ts, err := o.tiles.List(ctx, envID)
	var all []store.Domain
	if err == nil {
		all, err = o.domains.List(ctx) // raw rows: the gate needs the stored password
	}
	if err != nil {
		for _, id := range ids {
			out[id] = GateInfo{Locked: err.Error()}
		}
		return out
	}
	tiles := make(map[string]store.Tile, len(ts))
	for _, t := range ts {
		tiles[t.ID] = t
	}
	var ds []store.Domain
	for _, d := range all {
		if slices.Contains(ids, d.ID) {
			ds = append(ds, d)
		}
	}
	for _, id := range ids {
		if !slices.ContainsFunc(ds, func(d store.Domain) bool { return d.ID == id }) {
			out[id] = GateInfo{Locked: errs.ErrNotFound.Error()}
		}
	}
	for id, g := range o.deploy.Gates(ctx, ds, tiles) {
		out[id] = g
	}
	return out
}

// GateRefs are the variable and secret references a gate password in env
// envID may take, inherited tier and org ones included (names only).
func (o *Orchestrator) GateRefs(ctx context.Context, envID string) ([]string, error) {
	return o.deploy.GateRefs(ctx, envID)
}

// Routes are the env's domains, every tile's, in tile order (the proxy
// card's drawer).
func (o *Orchestrator) Routes(ctx context.Context, envID string) ([]Route, error) {
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return nil, err
	}
	var out []Route
	for _, t := range ts {
		ds, err := o.Domains(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			out = append(out, Route{d, t.Name})
		}
	}
	return out, nil
}

// RefName is one reference a value may take (names only, a secret's value
// never leaves).
type RefName = deploy.RefName

// RefNames are the references a value in env envID may take, for the
// autocomplete and the unknown-ref check; see deploy.Flow.RefNames.
func (o *Orchestrator) RefNames(ctx context.Context, envID, tileID string, forDomain bool) ([]RefName, error) {
	return o.deploy.RefNames(ctx, envID, tileID, forDomain)
}

// confirmedBy says whether every address a refusal names was approved
// before, and it moves no env.
func confirmedBy(cn *ConfirmNeeded, approved map[string]bool) bool {
	if len(cn.Moves) > 0 {
		return false
	}
	for _, f := range cn.Flips {
		if !approved[canonHost(f.Host)] {
			return false
		}
	}
	return true
}

// checkAutoMove is every refusal a generated row meets on its way to host:
// the route name, a custom name, records that do not follow, and an address
// that another row already holds.
func (o *Orchestrator) checkAutoMove(ctx context.Context, t Tile, d store.Domain, host string) error {
	if err := o.checkRouteHost(ctx, host); err != nil {
		return err
	}
	if err := o.checkNotCustom(ctx, host); err != nil {
		return err
	}
	if err := o.checkMovedRecords(ctx, t, host, d.TileIngress, d.Records, false); err != nil {
		return err
	}
	all, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(all, func(x store.Domain) bool {
		return x.ID != d.ID && strings.EqualFold(x.Host, host) && domain.PathKey(x.Path) == domain.PathKey(d.Path)
	}) {
		return errs.Conflictf("%s%s is already used; the rename would leave %s%s where it was", host, d.Path, d.Host, d.Path)
	}
	return nil
}

// moveRefused says whether err is a refusal of this move (a name taken, a check
// that could not be made) and not a failure of stackr itself.
func moveRefused(err error) bool {
	_, conflict := errs.IsConflict(err)
	_, invalid := errs.IsInvalid(err)
	return conflict || invalid || errors.Is(err, errs.ErrRefused) || errors.Is(err, errNoCheck)
}
