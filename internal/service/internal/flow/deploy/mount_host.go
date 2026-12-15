package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// DomainWant is a domain as WidenSet reads it: where it answers and how it
// says it is reached (the stored through: "", direct or proxy).
type DomainWant struct{ Host, Path, Through, FwdURL string }

// DomainWants reads the rows' hosts, paths, through and forward auth URL; a row whose extras
// do not parse is left out.
func DomainWants(ds []store.Domain) []DomainWant {
	var out []DomainWant
	for _, d := range ds {
		if x, err := domain.ExtrasOf(d); err == nil {
			w := DomainWant{Host: d.Host, Path: d.Path, Through: x.Through}
			if x.ForwardAuth != nil {
				w.FwdURL = x.ForwardAuth.URL
			}
			out = append(out, w)
		}
	}
	return out
}

// DirectLine is the grant line of a domain served direct under the proxy
// setting: "<slug> direct:<host><path>".
func DirectLine(slug, host, path string) string {
	return hostgrant.Line(slug, hostgrant.Direct+strings.ToLower(host)+path)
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
// skips the ask (callers pass nothing for one). A domain asks for
// direct:<host><path> when it is set to direct and the server sends sites
// through the proxy; the tile asks for internet:open by InternetAsk. levels
// are the server, org, stack and env rungs, in that order.
func WidenSet(t store.Tile, ds []DomainWant, sitesThrough string, levels ...settings.Settings) hostgrant.Set {
	var s hostgrant.Set
	if sitesThrough == domain.ThroughProxy {
		for _, d := range ds {
			if domain.ThroughOf(d.Through) == domain.ThroughDirect {
				s.Lines = append(s.Lines, DirectLine(t.Slug, d.Host, d.Path))
			}
		}
	}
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

// Widen is WidenSet for a stored tile of e: its rows, the live setting and the
// stored rungs. A PR env asks for nothing.
func (f *Flow) Widen(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) (hostgrant.Set, error) {
	if e.Type == environment.Ephemeral {
		return hostgrant.Set{}, nil
	}
	ds, err := f.Domains.ListByTile(ctx, t.ID)
	if err != nil {
		return hostgrant.Set{}, err
	}
	lv, err := f.Levels(ctx, st, st.Settings, e.Settings)
	if err != nil {
		return hostgrant.Set{}, err
	}
	through, err := f.Settings.Get(ctx, "sites_through")
	if err != nil {
		return hostgrant.Set{}, err
	}
	dw := DomainWants(ds)
	return WidenSet(t, dw, through, lv...).Union(f.FwdAuthSet(ctx, t, dw)), nil
}

// FwdAuthSet is the lines t asks for when a domain's forward auth URL names a
// private host: "<slug> fwdauth:<host>@<ip>:<port>", pinned to the address the
// host resolves to now. Public hosts and tiles of t's org ask for nothing.
func (f *Flow) FwdAuthSet(ctx context.Context, t store.Tile, ds []DomainWant) hostgrant.Set {
	var s hostgrant.Set
	var names []string
	for _, d := range ds {
		if d.FwdURL == "" {
			continue
		}
		if names == nil {
			names = f.OrgReplicaNames(ctx, t.ID)
		}
		if pin := domain.FwdPin(d.FwdURL, names); pin != "" {
			s.Lines = append(s.Lines, hostgrant.Line(t.Slug, hostgrant.FwdAuth+pin))
		}
	}
	return s.Norm()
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

// checkAccess parks (errs.NeedsApproval) a tile whose host access the
// stack's grant does not cover, before any container changes. It returns
// what the grant allows.
func (f *Flow) checkAccess(ctx context.Context, st store.Stack, e store.Environment, t store.Tile) (hostgrant.Set, error) {
	if f.HostGrants == nil {
		return hostgrant.Set{}, nil
	}
	want, err := f.PinnedHostSet(ctx, st, t)
	if err != nil {
		return hostgrant.Set{}, err
	}
	w, err := f.Widen(ctx, st, e, t)
	if err != nil {
		return hostgrant.Set{}, err
	}
	want = want.Union(w)
	if err := f.HostGrants.Check(ctx, st.ID, want); err != nil {
		return hostgrant.Set{}, err
	}
	return f.HostGrants.Of(ctx, st.ID)
}

// hostBind is a "host:/a:/b[:ro]" line: a server path as a Docker bind, once
// the stack's grant covers it for this tile. The lines were expanded before they got
// here, so a line built from a param is checked as it will run.
func (f *Flow) hostBind(ctx context.Context, st store.Stack, t store.Tile, m tile.Mount) (string, error) {
	if f.HostGrants == nil {
		return "", errs.Conflictf("%s: host mounts need the grant leaf", t.Slug)
	}
	if err := f.HostGrants.Check(ctx, st.ID, hostgrant.Set{Lines: []string{hostgrant.Line(t.Slug, HostLine(m))}}); err != nil {
		return "", err
	}
	return m.Host + ":" + m.Path + roSuffix(m), nil
}
