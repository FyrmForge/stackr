package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// HostLine is the grant-set form of a host mount: host:/a:/b[:ro].
func HostLine(m tile.Mount) string {
	return "host:" + m.Host + ":" + m.Path + roSuffix(m)
}

// HostSet is the elevated access tiles ask for, one "<slug> <perm>" line
// each: host mounts, network share mounts (the host reaches the share server), devices, privileged, LAN access, published server ports
// and host networking. A line that does not parse is left out; the tile's
// own validation reports it.
func HostSet(ts ...store.Tile) hostgrant.Set {
	var s hostgrant.Set
	for _, t := range ts {
		n := len(s.Lines)
		add := func(perm string) { s.Lines = append(s.Lines, hostgrant.Line(t.Slug, perm)) }
		for _, l := range tile.Lines(t.Volumes) {
			if m, err := tile.ParseMount(l); err == nil && m.Kind == tile.MountHost {
				add(HostLine(m))
			} else if err == nil && m.Kind == tile.MountShare {
				add(hostgrant.Share + m.Share)
			}
		}
		for _, l := range tile.Lines(t.Devices) {
			add(hostgrant.Device + l)
		}
		for _, l := range tile.Lines(t.Lan) {
			if r, err := tile.ParseLAN(l); err == nil {
				add(hostgrant.LAN + r.String())
			}
		}
		for _, l := range tile.Lines(t.PublishedPorts) {
			if h, _, proto, err := tile.ParsePort(l); err == nil {
				p := hostgrant.Port + strconv.Itoa(h)
				if proto == "udp" {
					p += "/udp"
				}
				add(p)
			}
		}
		if t.Privileged {
			add(hostgrant.Privileged)
		}
		if t.HostNetwork {
			add(hostgrant.NetworkHost)
		}
		if len(s.Lines) > n {
			add(hostgrant.Source + tileSource(t))
		}
	}
	return s.Norm()
}

// DomainWant is a domain as FwdAuthSet reads it: where it answers and its
// forward auth URL, if it has one.
type DomainWant struct{ Host, Path, FwdURL string }

// DomainWants reads the rows' hosts, paths and forward auth URL; a row whose
// extras do not parse is left out.
func DomainWants(ds []store.Domain) []DomainWant {
	var out []DomainWant
	for _, d := range ds {
		if x, err := domain.ExtrasOf(d); err == nil {
			w := DomainWant{Host: d.Host, Path: d.Path}
			if x.ForwardAuth != nil {
				w.FwdURL = x.ForwardAuth.URL
			}
			out = append(out, w)
		}
	}
	return out
}

// InternetAsk is whether t asks for internet:open: its effective value is
// open while the server rung or the org rung (levels[0] and levels[1]) says
// none. The stack and env rungs are the developer's own file and never ask.
func InternetAsk(t store.Tile, levels ...settings.Settings) bool {
	if settings.Resolve(levels...).InternetNone(t.Internet) {
		return false
	}
	return PolicyNone(levels...)
}

// PolicyNone is whether the server rung alone, or the server and org rungs
// (levels[0], levels[1]), say none. The server rung is checked alone as well:
// an org open saved while the server was open must not exempt the org from a
// server none set later.
func PolicyNone(levels ...settings.Settings) bool {
	return settings.Resolve(levels[:min(1, len(levels))]...).InternetNone("") ||
		settings.Resolve(levels[:min(2, len(levels))]...).InternetNone("")
}

// NoInternet is whether t is cut off: its effective value is none, or it asks
// for open and g does not hold the line yet. levels are server, org, stack,
// env.
func NoInternet(t store.Tile, g hostgrant.Set, levels ...settings.Settings) bool {
	// Exempt only once the grant says so: the row alone is the tile's own ask,
	// and its old bridged containers keep running until the deploy is approved.
	if t.HostNetwork && g.Has(hostgrant.Line(t.Slug, hostgrant.NetworkHost)) {
		return false
	}
	if settings.Resolve(levels...).InternetNone(t.Internet) {
		return true
	}
	return InternetAsk(t, levels...) && !g.Has(hostgrant.Line(t.Slug, hostgrant.InternetOpen))
}

// WidenSet is the lines t asks for when it loosens a server or org rule,
// computed beside HostSet and not in it: no image binding, and a PR env
// skips the ask (callers pass nothing for one). The tile asks for
// internet:open by InternetAsk. levels are the server, org, stack and env
// rungs, in that order.
func WidenSet(t store.Tile, levels ...settings.Settings) hostgrant.Set {
	var s hostgrant.Set
	if !t.HostNetwork && InternetAsk(t, levels...) { // a host-network tile asks network:host instead
		s.Lines = append(s.Lines, hostgrant.Line(t.Slug, hostgrant.InternetOpen))
	}
	return s.Norm()
}

// Levels are the cascade rungs over a tile of st, server first: the stack and
// env blobs are given so a plan can pass the file's pending ones.
func (f *Flow) Levels(ctx context.Context, st store.Stack, stackBlob, envBlob string) ([]settings.Settings, error) {
	server, err := f.Settings.Defaults(ctx)
	if err != nil {
		return nil, err
	}
	o, err := f.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return nil, err
	}
	out := []settings.Settings{server}
	for _, b := range []string{o.Settings, stackBlob, envBlob} {
		x, err := settings.Parse(b)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

// Widen is WidenSet for a stored tile of e over the stored rungs. A PR env
// asks for nothing. It asks nothing for forward auth either: that line needs a
// lookup (FwdAuthSet), and grants and retains run without one.
func (f *Flow) Widen(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) (hostgrant.Set, error) {
	if e.Type == environment.Ephemeral {
		return hostgrant.Set{}, nil
	}
	lv, err := f.Levels(ctx, st, st.Settings, e.Settings)
	if err != nil {
		return hostgrant.Set{}, err
	}
	return WidenSet(t, lv...), nil
}

// FwdAuthSet is the lines t asks for when a domain's forward auth URL names a
// private host: "<slug> fwdauth:<host>@<ip>:<port>", pinned to the address the
// host resolves to now (an approved address still among the answers is the
// pin, so a name with several addresses never asks again). Public hosts and
// tiles of t's org ask for nothing. A store error is returned. have is the
// stack's current grant. One lookup per distinct URL; the org's tile names are listed only for a host
// that resolved to a private address. t needs its Slug and StackID, not its
// ID, so a plan row works. A PR env gets no LAN access: callers skip it.
func (f *Flow) FwdAuthSet(ctx context.Context, t store.Tile, ds []DomainWant, have hostgrant.Set) (hostgrant.Set, error) {
	ctx = f.FwdCtx(ctx)
	var s hostgrant.Set
	var names []string
	listed := false
	for _, d := range ds {
		if d.FwdURL == "" {
			continue
		}
		host, port, err := domain.FwdHost(d.FwdURL)
		if err != nil {
			continue // the plan or the row's own check reports it
		}
		pin := domain.FwdAsk(ctx, d.FwdURL, nil, FwdApproved(have, t.Slug, host, port))
		if pin == "" {
			continue
		}
		if !listed {
			var err error
			if names, err = f.stackOrgNames(ctx, t.StackID); err != nil {
				return hostgrant.Set{}, err
			}
			listed = true
		}
		if domain.OrgHas(names, host) {
			continue
		}
		s.Lines = append(s.Lines, hostgrant.Line(t.Slug, hostgrant.FwdAuth+pin))
	}
	return s.Norm(), nil
}

// FwdApproved are the IPs the grant holds for slug's forward auth to host:port.
func FwdApproved(have hostgrant.Set, slug, host, port string) []netip.Addr {
	var out []netip.Addr
	for _, l := range have.ForTile(slug).Lines {
		_, p := hostgrant.Split(l)
		if fw, ok := hostgrant.ParseFwd(p); ok && fw.Host == host && fw.Port == port {
			out = append(out, fw.IP)
		}
	}
	return out
}

// FwdAuthKept are the existing forward auth lines of slug whose host and port
// one of ds still names: what a grant cut keeps without any lookup. A line
// whose host or port no domain names any more is dropped.
func FwdAuthKept(have hostgrant.Set, slug string, ds []DomainWant) []string {
	var out []string
	for _, l := range have.ForTile(slug).Lines {
		_, p := hostgrant.Split(l)
		fw, ok := hostgrant.ParseFwd(p)
		if ok && slices.ContainsFunc(ds, func(d DomainWant) bool {
			h, port, err := domain.FwdHost(d.FwdURL)
			return d.FwdURL != "" && err == nil && h == fw.Host && port == fw.Port
		}) {
			out = append(out, l)
		}
	}
	return out
}

// FwdCheck is a tile domain whose forward auth holds an approved pin.
type FwdCheck struct {
	TileID, StackID, Slug, Host, Port string
	Plain                             bool // an http URL: no certificate says who answers
	Approved                          []netip.Addr
	Last                              netip.Addr // the approved address the last build dialled (FwdLast)
}

// FwdChecks lists every non-PR tile domain with forward auth that holds an
// approved pin, one entry per tile and distinct host and port.
func (f *Flow) FwdChecks(ctx context.Context) ([]FwdCheck, error) {
	ds, err := f.Domains.List(ctx)
	if err != nil {
		return nil, err
	}
	return f.fwdChecks(ctx, ds, true)
}

// TileFwdChecks is FwdChecks for one tile's domains, without the same-org
// name check: it runs on every poll of an open Settings tab, and that check
// lists the containers of every tile in the org. A deploy never asks for an
// approval of a same-org name, so only a stale old line can differ.
func (f *Flow) TileFwdChecks(ctx context.Context, tileID string) ([]FwdCheck, error) {
	ds, err := f.Domains.ListByTile(ctx, tileID)
	if err != nil {
		return nil, err
	}
	return f.fwdChecks(ctx, ds, false)
}

func (f *Flow) fwdChecks(ctx context.Context, ds []store.Domain, sameOrg bool) ([]FwdCheck, error) {
	var out []FwdCheck
	grants := map[string]hostgrant.Set{}
	orgNames := map[string][]string{} // per stack, listed once and only for a name
	for _, d := range ds {
		x, err := domain.ExtrasOf(d)
		if err != nil || x.ForwardAuth == nil {
			continue
		}
		host, port, err := domain.FwdHost(x.ForwardAuth.URL)
		if err != nil {
			continue
		}
		t, err := f.Tiles.Get(ctx, d.TileID)
		if err != nil {
			return nil, err
		}
		e, err := f.Envs.Get(ctx, t.EnvironmentID)
		if err != nil {
			return nil, err
		}
		if f.HostGrants == nil || e.Type == environment.Ephemeral {
			continue
		}
		g, ok := grants[t.StackID]
		if !ok {
			if g, err = f.HostGrants.Of(ctx, t.StackID); err != nil {
				return nil, err
			}
			grants[t.StackID] = g
		}
		ap := FwdApproved(g, t.Slug, host, port)
		if len(ap) > 0 && sameOrg {
			if _, notIP := netip.ParseAddr(host); notIP != nil { // a same-org name is dialled by name: nothing to watch
				names, ok := orgNames[t.StackID]
				if !ok {
					if names, err = f.stackOrgNames(ctx, t.StackID); err != nil {
						return nil, err
					}
					orgNames[t.StackID] = names
				}
				if domain.OrgHas(names, host) {
					continue
				}
			}
		}
		if len(ap) == 0 || slices.ContainsFunc(out, func(c FwdCheck) bool { return c.TileID == t.ID && c.Host == host && c.Port == port }) {
			continue
		}
		plain := strings.HasPrefix(strings.ToLower(x.ForwardAuth.URL), "http:")
		out = append(out, FwdCheck{TileID: t.ID, StackID: t.StackID, Slug: t.Slug, Host: host, Port: port, Plain: plain, Approved: ap, Last: f.FwdLast(t.StackID, t.Slug, host, port)})
	}
	return out, nil
}

// tileSource fingerprints what the tile runs: its image (or git URL for
// a build) and command. A grant is bound to it, so a changed image or
// command drops the grant until it is approved again.
func tileSource(t store.Tile) string {
	src := t.ImageRef
	if src == "" {
		src = "git:" + t.GitURL
	}
	// The entrypoint joins only when set, so grants made before it existed
	// keep their fingerprint.
	in := src + "\x00" + t.Command
	// It is hashed in its canonical form, so a list and the same words as a
	// string, or extra spaces, are one fingerprint.
	if ep := t.Entrypoint; ep != "" {
		if argv, err := splitCommand(ep); err == nil {
			ep = JoinCommand(argv)
		}
		if ep != "" {
			in += "\x00" + ep
		}
	}
	h := sha256.Sum256([]byte(in))
	return hex.EncodeToString(h[:6])
}

type restartKey struct{}

// WithRestart marks a deploy that puts a copy back that ran a moment ago (a
// move's rollback, a copy back's old copy). allowed is the access that copy
// was checked for before the move stopped it: a line the grant or allowed
// covers is not asked again, anything else (a mount, a privilege or an image
// somebody added since) is refused as ever. Empty allowed is no bypass at all.
// A tile it starts keeps what it is granted now: a revoked internet line
// still closes it, and the next real deploy asks again.
func WithRestart(ctx context.Context, allowed hostgrant.Set) context.Context {
	return context.WithValue(ctx, restartKey{}, allowed)
}

func restartAllowed(ctx context.Context) (hostgrant.Set, bool) {
	v, ok := ctx.Value(restartKey{}).(hostgrant.Set)
	return v, ok
}

// checkGrant is HostGrants.Check; a restart also counts what it was allowed.
func (f *Flow) checkGrant(ctx context.Context, stackID string, want hostgrant.Set) error {
	allowed, ok := restartAllowed(ctx)
	if !ok {
		return f.HostGrants.Check(ctx, stackID, want)
	}
	have, err := f.HostGrants.Of(ctx, stackID)
	if err != nil {
		return err
	}
	// Covered by the grant alone, or by the record alone: a union would let
	// the old image's recorded mount pass for a new image's approval.
	m := want.Missing(have)
	if len(m) == 0 || len(want.Missing(allowed)) == 0 {
		return nil
	}
	return errs.NeedsApproval{Stack: stackID, What: hostgrant.Text(m)}
}

// mountCheck is a bind's own line with the tile's source line: a grant is
// bound to the image, so the line alone must not pass for another image.
func mountCheck(t store.Tile, line string) hostgrant.Set {
	s := hostgrant.Set{Lines: []string{hostgrant.Line(t.Slug, line)}}
	if len(s.Missing(hostgrant.Set{})) == 0 {
		return s // a plain share line is no elevated access: nothing to bind
	}
	s.Lines = append(s.Lines, hostgrant.Line(t.Slug, hostgrant.Source+tileSource(t)))
	return s
}

// CheckAccess is checkAccess for a caller that asks before it starts
// anything: nil, or the errs.NeedsApproval of what the stack's grant lacks for t.
func (f *Flow) CheckAccess(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) error {
	_, err := f.checkAccess(ctx, st, e, t)
	return err
}

// WantAccess is every access line t asks for now, source line included: what
// a start of it is checked against.
func (f *Flow) WantAccess(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) (hostgrant.Set, error) {
	want, _, err := f.wantAccess(ctx, st, e, t)
	return want, err
}

// checkAccess parks (errs.NeedsApproval) a tile whose host access the
// stack's grant does not cover, before any container changes. It returns
// what the grant allows.
func (f *Flow) checkAccess(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) (hostgrant.Set, error) {
	if f.HostGrants == nil {
		return hostgrant.Set{}, nil
	}
	want, have, err := f.wantAccess(ctx, st, e, t)
	if err != nil {
		return hostgrant.Set{}, err
	}
	if err := f.checkGrant(ctx, st.ID, want); err != nil {
		return hostgrant.Set{}, err
	}
	return have, nil
}

// wantAccess is what t asks for and what the stack's grant is.
func (f *Flow) wantAccess(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) (want, have hostgrant.Set, err error) {
	if f.HostGrants == nil {
		return hostgrant.Set{}, hostgrant.Set{}, nil
	}
	want, err = f.PinnedHostSet(ctx, st, t)
	if err != nil {
		return
	}
	w, err := f.Widen(ctx, st, e, t)
	if err != nil {
		return
	}
	if have, err = f.HostGrants.Of(ctx, st.ID); err != nil {
		return
	}
	want = want.Union(w)
	if e.Type != environment.Ephemeral {
		ds, err := f.Domains.ListByTile(ctx, t.ID)
		if err != nil {
			return want, have, err
		}
		ask, err := f.FwdAuthSet(ctx, t, DomainWants(ds), have)
		if err != nil {
			return want, have, err
		}
		want = want.Union(ask)
	}
	return want, have, nil
}

// hostBind is a "host:/a:/b[:ro]" line: a server path as a Docker bind, once
// the stack's grant covers it for this tile. The lines were expanded before they got
// here, so a line built from a param is checked as it will run.
func (f *Flow) hostBind(ctx context.Context, st store.Stack, t store.Tile, m tile.Mount) (string, error) {
	if f.HostGrants == nil {
		return "", errs.Conflictf("%s: host mounts need the grant leaf", t.Slug)
	}
	if err := f.checkGrant(ctx, st.ID, mountCheck(t, HostLine(m))); err != nil {
		return "", err
	}
	return m.Host + ":" + m.Path + roSuffix(m), nil
}
