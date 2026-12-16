// Package hostgrant owns host_grants: the elevated access a server admin
// approved for a stack. A stack's wanted access is the per tile permission
// lines of its tiles (Set); the row is the approved Set. Which lines a tile
// has comes in as a Set (the flows parse them), so this leaf reads no other
// leaf.
package hostgrant

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Permission kinds: what follows the tile slug in a line. A host mount
// perm starts "host:".
const (
	Host = "host:"
	// Device marks a device perm; the rest is the tile's device line.
	Device = "device:"
	// Privileged is the whole perm of the privileged flag.
	Privileged = "privileged"
	// LAN marks a LAN perm: "lan:<ip|cidr>[:port]", the range masked.
	LAN = "lan:"
	// Port marks a published server port: "port:<hostport>[/udp]".
	Port = "port:"
	// Share marks a mount of an org's NFS/SMB share, which the host mounts
	// on its own network. A tile asks for "share:<share slug>"; what is
	// approved is "share:<share slug>@<address>", the address the share's
	// server name resolved to, so DNS repointed later asks again. Editing
	// or deleting the share drops every pinned line of the slug (DropPerm),
	// so an approval never outlives its source.
	Share = "share:"
	// FwdAuth marks a domain whose forward auth URL names a private host.
	// What is approved is "fwdauth:<host>@<ip>:<port>", the address the host
	// resolved to, so DNS repointed later asks again. Public hosts and tiles
	// of the same org ask for nothing.
	FwdAuth = "fwdauth:"
	// NetworkHost is the perm of the host network flag.
	NetworkHost = "network:host"
	// Direct is the retired "direct:<host><path>" perm. Old rows may still
	// hold such lines; reads skip them and nothing asks for one any more.
	Direct = "direct:"
	// InternetOpen is the perm of a tile that is open to the internet over a
	// server or org rule that cuts tiles off.
	InternetOpen = "internet:open"
	// Source binds a tile's grant to what it runs: "src:<fingerprint>" of
	// the image or git URL and command. A change asks again.
	Source = "src:"
	// Prefix starts the text of a NeedsApproval for elevated access.
	Prefix = "elevated access: "
)

// Set is the elevated access a stack uses or was granted. Lines is sorted
// and unique: "<tile-slug> <perm>" (see Line).
type Set struct {
	Lines []string
}

// Line is the grant line of a tile's permission.
func Line(slug, perm string) string { return slug + " " + perm }

// Split is Line backwards. A line with no perm gives an empty perm.
func Split(line string) (slug, perm string) {
	slug, perm, _ = strings.Cut(line, " ")
	return slug, perm
}

// Unpin is perm without a share's "@address": "share:a@10.0.0.5" is
// "share:a". Any other perm comes back as it is.
func Unpin(perm string) string {
	if !strings.HasPrefix(perm, Share) {
		return perm
	}
	p, _, _ := strings.Cut(perm, "@")
	return p
}

// Fwd is a forward auth approval: the address a host resolved to when a
// server admin approved it.
type Fwd struct {
	Host, Port string
	IP         netip.Addr
}

// ParseFwd reads a perm "fwdauth:<host>@<ip>:<port>" (IPv6 ip in brackets).
func ParseFwd(perm string) (Fwd, bool) {
	rest, ok := strings.CutPrefix(perm, FwdAuth)
	if !ok {
		return Fwd{}, false
	}
	host, at, ok := strings.Cut(rest, "@")
	if !ok || host == "" {
		return Fwd{}, false
	}
	ap, err := netip.ParseAddrPort(at)
	if err != nil {
		return Fwd{}, false
	}
	return Fwd{Host: host, Port: strconv.Itoa(int(ap.Port())), IP: ap.Addr().Unmap()}, true
}

// Norm sorts and dedupes the lines.
func (s Set) Norm() Set {
	l := slices.Clone(s.Lines)
	slices.Sort(l)
	s.Lines = slices.Compact(l)
	return s
}

// Has reports whether the set holds the line.
func (s Set) Has(line string) bool { return slices.Contains(s.Lines, line) }

// ForTile is the lines of one tile (slug included), in order.
func (s Set) ForTile(slug string) Set {
	var out Set
	for _, l := range s.Lines {
		if sl, _ := Split(l); sl == slug {
			out.Lines = append(out.Lines, l)
		}
	}
	return out
}

// Empty is no access at all.
func (s Set) Empty() bool { return len(s.Lines) == 0 }

// Missing is what s asks for that have does not grant. Only additions need
// approval; ponytail: dropping a line never parks, and a re-added one needs
// the row revoked to be asked again. An unpinned share line ("share:a") is
// only a marker that the tile mounts the share; the pinned line is what the
// deploy asks for, so it is never missing here.
func (s Set) Missing(have Set) []string {
	var out []string
	for _, l := range s.Lines {
		if _, p := Split(l); strings.HasPrefix(p, Share) && !strings.Contains(p, "@") {
			continue
		}
		if !have.Has(l) {
			out = append(out, l)
		}
	}
	return out
}

// Union is both sets' access.
func (s Set) Union(o Set) Set {
	return Set{Lines: slices.Concat(s.Lines, o.Lines)}.Norm()
}

// Text is the NeedsApproval text for the missing access.
// ponytail: items join with ", "; a line holding ", " would split wrong in
// Parse (paths with it are not worth a quoting scheme).
func Text(missing []string) string { return Prefix + strings.Join(missing, ", ") }

// Parse reads what Text wrote back into a Set; ok is false for any other
// text.
func Parse(what string) (Set, bool) {
	rest, ok := strings.CutPrefix(what, Prefix)
	if !ok {
		return Set{}, false
	}
	var s Set
	for _, it := range strings.Split(rest, ", ") {
		if it != "" {
			s.Lines = append(s.Lines, it)
		}
	}
	return s.Norm(), true
}

type Leaf struct{ rows store.HostGrantStore }

func New(rows store.HostGrantStore) *Leaf { return &Leaf{rows: rows} }

// Row is the stack's grant row; errs.ErrNotFound when there is none.
func (l *Leaf) Row(ctx context.Context, stackID string) (store.HostGrant, error) {
	return l.rows.GetByStack(ctx, stackID)
}

// Of is the stack's approved set; empty when there is no row.
func (l *Leaf) Of(ctx context.Context, stackID string) (Set, error) {
	g, err := l.rows.GetByStack(ctx, stackID)
	if errors.Is(err, errs.ErrNotFound) {
		return Set{}, nil
	}
	return Set{Lines: lines(g.Lines)}.Norm(), err
}

// Check is nil when want is inside the stack's grant, else a NeedsApproval
// naming what is missing.
func (l *Leaf) Check(ctx context.Context, stackID string, want Set) error {
	have, err := l.Of(ctx, stackID)
	if err != nil {
		return err
	}
	if m := want.Missing(have); len(m) > 0 {
		return errs.NeedsApproval{Stack: stackID, What: Text(m)}
	}
	return nil
}

// Approve adds ask to the stack's grant (the row is the union, so another
// env's lines survive) and records who approved it. A forward auth line in
// ask supersedes the slug's older lines of the same host and port, so a
// changed address never leaves the old approval behind.
func (l *Leaf) Approve(ctx context.Context, stackID, userID string, ask Set) (store.HostGrant, error) {
	g, err := l.rows.GetByStack(ctx, stackID)
	fresh := errors.Is(err, errs.ErrNotFound)
	if fresh {
		g = store.HostGrant{ID: uuid.NewString(), StackID: stackID, CreatedAt: time.Now().UTC()}
	} else if err != nil {
		return g, err
	}
	have := lines(g.Lines)
	have = slices.DeleteFunc(have, func(ln string) bool {
		sl, p := Split(ln)
		old, ok := ParseFwd(p)
		return ok && slices.ContainsFunc(ask.Lines, func(a string) bool {
			as, ap := Split(a)
			nw, ok := ParseFwd(ap)
			return ok && as == sl && nw.Host == old.Host && nw.Port == old.Port
		})
	})
	// One ask never stores two addresses of one host and port: the first in
	// order stays.
	ask = ask.Norm()
	ask.Lines = slices.DeleteFunc(ask.Lines, func(a string) bool {
		as, ap := Split(a)
		nw, ok := ParseFwd(ap)
		return ok && slices.ContainsFunc(ask.Lines, func(b string) bool {
			bs, bp := Split(b)
			o, ok := ParseFwd(bp)
			return ok && b < a && bs == as && o.Host == nw.Host && o.Port == nw.Port
		})
	})
	u := Set{Lines: have}.Union(ask)
	g.Lines, g.ApprovedBy = strings.Join(u.Lines, "\n"), userID
	if fresh {
		return g, l.rows.Create(ctx, g)
	}
	return g, l.rows.Update(ctx, g)
}

// Revoke removes the tile's lines, or the whole row when tileSlug is "" or
// nothing is left. Running tiles stay; the next deploy asks again.
func (l *Leaf) Revoke(ctx context.Context, stackID, tileSlug string) error {
	g, err := l.rows.GetByStack(ctx, stackID)
	if err != nil {
		return err
	}
	var keep []string
	if tileSlug != "" {
		for _, ln := range lines(g.Lines) {
			if sl, _ := Split(ln); sl != tileSlug {
				keep = append(keep, ln)
			}
		}
	}
	if len(keep) == 0 {
		return l.rows.Delete(ctx, g.ID)
	}
	g.Lines = strings.Join(keep, "\n")
	return l.rows.Update(ctx, g)
}

// DropPerm removes every line, of any tile, whose perm is perm. A stack with
// no row is a no-op.
func (l *Leaf) DropPerm(ctx context.Context, stackID, perm string) error {
	g, err := l.rows.GetByStack(ctx, stackID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	var next []string
	for _, ln := range lines(g.Lines) {
		if _, p := Split(ln); Unpin(p) != perm {
			next = append(next, ln)
		}
	}
	if len(next) == len(lines(g.Lines)) {
		return nil
	}
	if len(next) == 0 {
		return l.rows.Delete(ctx, g.ID)
	}
	g.Lines = strings.Join(next, "\n")
	return l.rows.Update(ctx, g)
}

// Move rewrites the line from to to in place (the row keeps its approver and
// age) and reports whether it was there. A stack with no row is a no-op.
func (l *Leaf) Move(ctx context.Context, stackID, from, to string) (bool, error) {
	g, err := l.rows.GetByStack(ctx, stackID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	ls := lines(g.Lines)
	i := slices.Index(ls, from)
	if i < 0 {
		return false, nil
	}
	ls[i] = to
	g.Lines = strings.Join(Set{Lines: ls}.Norm().Lines, "\n")
	return true, l.rows.Update(ctx, g)
}

// Retain cuts the tile's lines down to keep in one write and reports whether
// anything changed; the row (with its approver and age) stays, and goes only
// when nothing is left. A stack with no row is a no-op.
func (l *Leaf) Retain(ctx context.Context, stackID, tileSlug string, keep []string) (bool, error) {
	g, err := l.rows.GetByStack(ctx, stackID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var next []string
	for _, ln := range lines(g.Lines) {
		sl, p := Split(ln)
		if sl != tileSlug || slices.Contains(keep, ln) || slices.Contains(keep, Line(sl, Unpin(p))) {
			next = append(next, ln)
		}
	}
	if len(next) == len(lines(g.Lines)) {
		return false, nil
	}
	if len(next) == 0 {
		return true, l.rows.Delete(ctx, g.ID)
	}
	g.Lines = strings.Join(next, "\n")
	return true, l.rows.Update(ctx, g)
}

// KeepFwd cuts slug's forward auth lines for host and port down to the one at
// ip, in one write on a fresh read of the row, and returns the lines it cut.
// Nothing is cut when that line is not there.
func (l *Leaf) KeepFwd(ctx context.Context, stackID, slug, host, port string, ip netip.Addr) (cut []string, err error) {
	g, err := l.rows.GetByStack(ctx, stackID)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var next, same []string
	for _, ln := range lines(g.Lines) {
		sl, p := Split(ln)
		if f, ok := ParseFwd(p); ok && sl == slug && f.Host == host && f.Port == port {
			same = append(same, ln)
			if f.IP != ip {
				cut = append(cut, ln)
			}
			continue
		}
		next = append(next, ln)
	}
	if len(cut) == 0 || len(cut) == len(same) {
		return nil, nil
	}
	for _, ln := range same {
		if !slices.Contains(cut, ln) {
			next = append(next, ln)
		}
	}
	g.Lines = strings.Join(Set{Lines: next}.Norm().Lines, "\n")
	return cut, l.rows.Update(ctx, g)
}

// All is every stack's grant row, for the admin list.
func (l *Leaf) All(ctx context.Context) ([]store.HostGrant, error) { return l.rows.List(ctx) }

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			if _, p := Split(l); strings.HasPrefix(p, Direct) {
				continue
			}
			out = append(out, l)
		}
	}
	return out
}
