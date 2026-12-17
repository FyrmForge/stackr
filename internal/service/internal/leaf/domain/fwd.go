package domain

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
)

const fwdField = "proxy.forward_auth.url"

// fwdHostRe is a plain host name: dot separated labels of letters, digits, -
// and _ (container names such as stackr-auth-1 or stackr_auth_1 pass).
var fwdHostRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?)*\.?$`)

// FwdHost is the grammar of a forward auth URL, no lookup: http or https, a
// plain host name or an IP literal without zone, no braces, a port 1..65535
// (default by scheme). User info is ignored: it is never sent. It runs on save and on every build, so
// nothing but a clean host and port ever reaches a grant line or the proxy.
func FwdHost(rawURL string) (host, port string, err error) {
	if err := CheckBraces(fwdField, rawURL); err != nil {
		return "", "", err
	}
	u, perr := url.Parse(rawURL)
	if perr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", "", errs.Invalidf(fwdField, "must be an http or https URL with a host")
	}
	host = strings.ToLower(u.Hostname())
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Zone() != "" {
			return "", "", errs.Invalidf(fwdField, "an address with a zone is not allowed")
		}
		host = a.String()
	} else if len(host) > 253 || !fwdHostRe.MatchString(host) {
		return "", "", errs.Invalidf(fwdField, "the host must be a plain name (letters, digits, - and _) or an IP address")
	}
	port = u.Port()
	if port == "" {
		return host, map[string]string{"http": "80", "https": "443"}[u.Scheme], nil
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", "", errs.Invalidf(fwdField, "the port must be 1 to 65535")
	}
	return host, strconv.Itoa(n), nil // ":0443" and ":443" are one approval
}

// lookupAddrs is the one resolver of forward auth hosts, a var so tests need
// no DNS.
var lookupAddrs = s3.Lookup

type lookupKey struct{}

// WithFwdLookup makes FwdLookup under ctx use f: a test hands its own DNS to
// one orchestrator, where the package var would be shared by parallel tests.
func WithFwdLookup(ctx context.Context, f func(context.Context, string) []netip.Addr) context.Context {
	return context.WithValue(ctx, lookupKey{}, f)
}

// FwdResolver is the lookup ctx carries (WithFwdLookup), nil for the system
// resolver; WithFwdLookup(ctx, nil) puts the system resolver back.
func FwdResolver(ctx context.Context) func(context.Context, string) []netip.Addr {
	f, _ := ctx.Value(lookupKey{}).(func(context.Context, string) []netip.Addr)
	return f
}

// FwdLookup is the addresses a forward auth host resolves to: unmapped,
// sorted, deduped, capped at 3s under ctx. An IP literal is itself.
func FwdLookup(ctx context.Context, host string) []netip.Addr {
	var as []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		as = []netip.Addr{a}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		look := lookupAddrs
		if f := FwdResolver(ctx); f != nil {
			look = f
		}
		as = slices.Clone(look(ctx, host))
	}
	for i := range as {
		as[i] = as[i].Unmap()
	}
	slices.SortFunc(as, netip.Addr.Compare)
	return slices.Compact(as)
}

// OrgHas says whether host is one of the org's container names. An entry
// ending in "-" stands for a tile whose containers could not be listed (its
// node is offline): replica names are "stackr-<slug>-<8 of the tile id>-<6 hex>"
// (deploy.replicaPrefix), so the prefix is fixed by that tile's own id and
// only a container of that tile can match it.
func OrgHas(names []string, host string) bool {
	return slices.ContainsFunc(names, func(n string) bool {
		if !strings.HasSuffix(n, "-") {
			return n == host
		}
		rest, ok := strings.CutPrefix(host, n)
		return ok && len(rest) == 6 && strings.Trim(rest, "0123456789abcdef") == ""
	})
}

// FwdUsable is the approved addresses a build may dial, sorted and unique:
// an approved one that is never allowed is ignored.
func FwdUsable(approved []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range approved {
		if a = a.Unmap(); a.IsValid() && !neverAllowed(a) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// FwdPick is the approved address a build dials when the tile holds several
// for one host and port: the one the answer names, else last (the one dialled
// before, if it is still approved and usable), else the first. Invalid when
// none is usable. The watch uses the same pick.
func FwdPick(approved, answer []netip.Addr, last netip.Addr) netip.Addr {
	us := FwdUsable(approved)
	if i := slices.IndexFunc(us, func(a netip.Addr) bool { return slices.Contains(answer, a) }); i >= 0 {
		return us[i]
	}
	if slices.Contains(us, last) {
		return last
	}
	if len(us) > 0 {
		return us[0]
	}
	return netip.Addr{}
}

// FwdTarget is where a build dials a forward auth URL. The zero value (nil
// Err) is a same-org tile, dialled by name; a valid IP is dialled at that
// address with the URL's host kept for Host and TLS; Err leaves the route out.
type FwdTarget struct {
	IP  netip.Addr
	Err error
}

// FwdLookupError: the host did not resolve.
type FwdLookupError struct{ Host string }

func (e *FwdLookupError) Error() string {
	return fmt.Sprintf("forward auth host %s does not resolve", e.Host)
}

// FwdApprovalError: the host is private and its address is not approved.
type FwdApprovalError struct{ Host, Addr string }

func (e *FwdApprovalError) Error() string {
	return fmt.Sprintf("forward auth to %s (%s) needs a server admin's approval", e.Addr, e.Host)
}

// FwdBlockedError: the host resolves to an address that is never allowed
// (loopback, link-local with cloud metadata, unspecified, multicast).
type FwdBlockedError struct{ Host, Addr string }

func (e *FwdBlockedError) Error() string {
	return fmt.Sprintf("forward auth host %s points at %s, which is never allowed", e.Host, e.Addr)
}

// ErrFwdPR: a preview environment never gets LAN access.
var ErrFwdPR = errors.New("a preview environment cannot use a private forward auth host")

// FwdPRError is ErrFwdPR with the host it refused, so the watch can bring the
// tile back once the host is public.
type FwdPRError struct{ Host string }

func (e *FwdPRError) Error() string        { return ErrFwdPR.Error() }
func (e *FwdPRError) Is(target error) bool { return target == ErrFwdPR }

func neverAllowed(a netip.Addr) bool {
	return a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast()
}

// ResolveFwd is what a build dials. approved are the IPs approved for this
// URL's host and port. Order: grammar; a same-org name; an approved IP (no
// lookup at all; with several, one lookup picks the one the answer names, else
// the first); else one lookup: all public is the first address, none is a
// *FwdLookupError, a never-allowed one is a *FwdBlockedError, a private one a
// *FwdApprovalError. An approved IP that is never allowed is ignored.
func ResolveFwd(ctx context.Context, rawURL string, orgNames []string, approved []netip.Addr) FwdTarget {
	return ResolveFwdLast(ctx, rawURL, orgNames, approved, netip.Addr{})
}

// ResolveFwdLast is ResolveFwd that, with several approved addresses and an
// answer naming none of them, keeps dialling last (see FwdPick).
func ResolveFwdLast(ctx context.Context, rawURL string, orgNames []string, approved []netip.Addr, last netip.Addr) FwdTarget {
	host, port, err := FwdHost(rawURL)
	if err != nil {
		return FwdTarget{Err: err}
	}
	if OrgHas(orgNames, host) {
		return FwdTarget{}
	}
	switch us := FwdUsable(approved); len(us) {
	case 0:
	case 1:
		return FwdTarget{IP: us[0]}
	default: // old data: several approvals for one host and port
		return FwdTarget{IP: FwdPick(us, FwdLookup(ctx, host), last)}
	}
	as := FwdLookup(ctx, host)
	if len(as) == 0 {
		return FwdTarget{Err: &FwdLookupError{Host: host}}
	}
	for _, a := range as {
		if neverAllowed(a) {
			return FwdTarget{Err: &FwdBlockedError{Host: host, Addr: a.String()}}
		}
	}
	if i := slices.IndexFunc(as, func(a netip.Addr) bool { return !s3.PublicIP(a) }); i >= 0 {
		return FwdTarget{Err: &FwdApprovalError{Host: host, Addr: net.JoinHostPort(as[i].String(), port)}}
	}
	return FwdTarget{IP: as[0]}
}

// FwdAsk is the pin "<host>@<ip>:<port>" a deploy asks for, "" for none (a
// public host, a same-org name, an unusable one). One lookup. An approved IP
// still among the answers returns the same pin, so a name with several
// addresses never asks again because of their order.
func FwdAsk(ctx context.Context, rawURL string, orgNames []string, approved []netip.Addr) string {
	host, port, err := FwdHost(rawURL)
	if err != nil || OrgHas(orgNames, host) {
		return ""
	}
	as := FwdLookup(ctx, host)
	if slices.ContainsFunc(as, neverAllowed) {
		return ""
	}
	pin := func(a netip.Addr) string { return host + "@" + net.JoinHostPort(a.String(), port) }
	for _, a := range as {
		if slices.Contains(approved, a) && !s3.PublicIP(a) {
			return pin(a)
		}
	}
	for _, a := range as {
		if !s3.PublicIP(a) {
			return pin(a)
		}
	}
	return ""
}

// leftOut is the build error of one held row, naming its address.
type leftOut struct {
	host string
	err  error
}

func (e *leftOut) Error() string { return "domain " + e.host + " is held: " + e.err.Error() }
func (e *leftOut) Unwrap() error { return e.err }

// Held is one row the proxy answers 503 for: its host and path, one plain
// sentence of why, and the cause.
type Held struct {
	Addr, Why string
	Err       error
}

// HeldRows is every held row inside err (a build's tile error, however
// wrapped or joined), in the order they were found.
func HeldRows(err error) []Held {
	var out []Held
	var walk func(error)
	walk = func(e error) {
		switch x := e.(type) {
		case nil:
		case *leftOut:
			out = append(out, Held{x.host, LeftOutWhy(x), x.err})
		case interface{ Unwrap() []error }:
			for _, c := range x.Unwrap() {
				walk(c)
			}
		case interface{ Unwrap() error }:
			walk(x.Unwrap())
		}
	}
	walk(err)
	return out
}

// errBadProxy marks a row whose proxy_json cannot be read.
var errBadProxy = errors.New("proxy settings cannot be read")

// LeftOutWhy is one short plain sentence for why a row is held, for the domain
// row and the problem; never raw parser or Docker text.
func LeftOutWhy(err error) string {
	host := ""
	var lo *leftOut
	if errors.As(err, &lo) {
		host = lo.host
	}
	var lk *FwdLookupError
	var ap *FwdApprovalError
	var bl *FwdBlockedError
	var inv errs.Invalid
	switch {
	case errors.As(err, &ap):
		return typedText(err) + ". A deploy asks for it."
	case errors.As(err, &lk), errors.As(err, &bl), errors.Is(err, ErrFwdPR):
		return typedText(err)
	case errors.Is(err, errBadProxy):
		return "the proxy settings of " + host + " cannot be read"
	case errors.As(err, &inv):
		return host + ": " + inv.Msg
	case host != "":
		return "the route of " + host + " cannot be built"
	}
	return "a domain of this tile cannot be served"
}

// typedText is the message of the typed error inside err, without the
// "domain x is held" wrapper.
func typedText(err error) string {
	var lo *leftOut
	if errors.As(err, &lo) {
		return lo.err.Error()
	}
	return err.Error()
}
