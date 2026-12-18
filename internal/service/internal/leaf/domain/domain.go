// Package domain owns domains: the row, its Caddy route (the whole Caddy
// config is built here, from every tile's rows plus facts) and the tile's
// ingress network, created with the first domain and removed with the last.
// Pushing goes through Syncer so concurrent saves collapse into one run.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/idna"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Docker is the slice of the wrapper the ingress network needs.
type Docker interface {
	EnsureNetwork(ctx context.Context, name string, subnet netip.Prefix, labels map[string]string) error
	UsedSubnets(ctx context.Context) ([]netip.Prefix, error)
	RemoveNetwork(ctx context.Context, name string) error
	Connect(ctx context.Context, netName, containerID string, aliases []string, ipv4 string) error
	Disconnect(ctx context.Context, netName, containerID string) error
	NetworkMembers(ctx context.Context, name string) ([]string, error)
	MemberAddr(ctx context.Context, netName, containerID string) (ip, cidr string, err error)
	Inspect(ctx context.Context, id string) (docker.Detail, error)
}

type Leaf struct {
	domains store.DomainStore
	docker  Docker
	proxy   string                                // the proxy container; joins every ingress network
	res     docker.Reserver                       // leaf/node; set by WithSubnets
	ctl     func(context.Context) (string, error) // the controller's node id; set by WithController
	// orgNames: the replica names of every tile in a tile's org, the only
	// private hosts a forward-auth URL may name; set by WithOrgNames.
	orgNames func(ctx context.Context, tileID string) ([]string, error)
	// approved: the IPs approved for a tile's forward auth to host and port;
	// set by WithApproved. A host already approved needs no lookup to save.
	approved func(ctx context.Context, tileID, host, port string) ([]netip.Addr, error)
	// orgOf is the org of a tile; set by WithOrgOf. The tile ingress of one
	// host is shared between its rows only inside one org.
	orgOf func(ctx context.Context, tileID string) (string, error)
	// tileName is the name of a tile, for the message that names the row an
	// address clashes with; set by WithTileName.
	tileName func(ctx context.Context, tileID string) string
	// postClear judges the rows of a host after an edit cleared its explicit
	// ingress (that value is written to every row of the host, so every row
	// then falls back to its own tier's default); see SetPostClear.
	postClear atomic.Pointer[func(ctx context.Context, rows []store.Domain) error]
}

// SetPostClear sets the check an edit that clears a host's explicit ingress
// has to pass: it sees every row of the host as they will be saved and may
// refuse the edit. Safe to call while edits run.
func (l *Leaf) SetPostClear(f func(ctx context.Context, rows []store.Domain) error) {
	l.postClear.Store(&f)
}

// WithOrgNames sets who names the tiles of a tile's org. Without it a
// forward-auth URL may only name public hosts.
func (l *Leaf) WithOrgNames(f func(ctx context.Context, tileID string) ([]string, error)) *Leaf {
	l.orgNames = f
	return l
}

// WithApproved sets how the approved addresses of a tile's forward auth host
// and port are read. Without it nothing is approved.
func (l *Leaf) WithApproved(f func(ctx context.Context, tileID, host, port string) ([]netip.Addr, error)) *Leaf {
	l.approved = f
	return l
}

// WithOrgOf sets how a tile's org is found, for the tile ingress shared by the
// rows of one host. Without it every row of a host counts as one org.
func (l *Leaf) WithOrgOf(f func(ctx context.Context, tileID string) (string, error)) *Leaf {
	l.orgOf = f
	return l
}

// sameOrg is whether two tiles are in one org; without orgOf every tile is,
// and a tile whose org cannot be read counts as another's.
func (l *Leaf) sameOrg(ctx context.Context, a, b string) bool {
	if l.orgOf == nil || a == b {
		return true
	}
	oa, err := l.orgOf(ctx, a)
	if err != nil {
		return false
	}
	ob, err := l.orgOf(ctx, b)
	return err == nil && oa == ob
}

// WithTileName sets how a tile's name is found, for the clash message.
func (l *Leaf) WithTileName(f func(ctx context.Context, tileID string) string) *Leaf {
	l.tileName = f
	return l
}

func New(domains store.DomainStore, d Docker, proxyContainer string) *Leaf {
	return &Leaf{domains: domains, docker: d, proxy: proxyContainer}
}

// WithController sets how the leaf finds the controller. The proxy and every
// ingress network live there (step 5 gives other nodes their own), so every
// Docker call of this leaf is controller-only work; without it ctx is left
// as the caller made it.
func (l *Leaf) WithController(f func(context.Context) (string, error)) *Leaf {
	l.ctl = f
	return l
}

// onController is ctx for a controller-only Docker call.
func (l *Leaf) onController(ctx context.Context) (context.Context, error) {
	if l.ctl == nil {
		return ctx, nil
	}
	id, err := l.ctl(ctx)
	if err != nil {
		return ctx, err
	}
	return docker.WithNode(ctx, id), nil
}

// WithSubnets sets who reserves an ingress network's /24 from the range of
// the node in ctx (leaf/node). Without it a network that must be made cannot
// get a subnet.
func (l *Leaf) WithSubnets(r docker.Reserver) *Leaf {
	l.res = r
	return l
}

// Spec is one domain as the stack file, form or API gives it. Always the
// whole domain: Update replaces, it never patches.
type Spec struct {
	Host       string
	Path       string
	Port       int   // the resolved container port; the flow applies the tile's default
	HTTPS      *bool // nil = true
	ForceHTTPS *bool // nil = true
	RedirectTo string
	Auto       bool    // a generated host; renders exactly like a hand-attached one
	ResourceID *string // the domain resource that named an auto or apex host; nil for a literal
	Extras     Extras
	RawCaddy   string // admin-only: replaces the generated route verbatim
	// Records is the custom DNS records declared on the host, checked by
	// the service; the row keeps them as given.
	Records []store.CustomRecord
	// TileIngress is the ingress the address names; "" = its domain's default.
	TileIngress string
	// KeepTileIngress, on an update, says the caller named none and means to
	// keep the saved one (the service reads it; fill ignores it).
	KeepTileIngress bool
	// Confirm is the code of the refusal that listed the addresses this row
	// flips between public and private (the service reads it; fill ignores it).
	Confirm string
}

// On is the one nil-vs-false rule for HTTPS (B31): unset means on.
func On(b *bool) bool { return b == nil || *b }

// Extras are the named, safe-by-construction proxy knobs (stored as
// domains.proxy_json).
type Extras struct {
	BasicAuth   *BasicAuth        `json:"basic_auth,omitempty"`
	Websockets  bool              `json:"websockets,omitempty"`
	MaxBodyMB   int               `json:"max_body_mb,omitempty"`
	Timeouts    *Timeouts         `json:"timeouts,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Methods     []string          `json:"methods,omitempty"`
	StripPrefix bool              `json:"strip_prefix,omitempty"`
	SecHeaders  bool              `json:"sec_headers,omitempty"`
	ForwardAuth *ForwardAuth      `json:"forward_auth,omitempty"`
	// Through says whether the site must come through the trusted proxies:
	// "" or "server" follows the sites_through setting, "direct" opts out,
	// "proxy" requires them.
	Through string `json:"through,omitempty"`
	// Allow is who may visit: addresses, ranges and whole ${{ }} refs, stored
	// as written. nil = anyone; a written-out empty list is refused.
	Allow []string `json:"allow,omitempty"`
}

// Through values.
const (
	ThroughServer = "server"
	ThroughDirect = "direct"
	ThroughProxy  = "proxy"
)

// ThroughOf is Through with "server" folded to "" (the stored form).
func ThroughOf(s string) string {
	if s == ThroughServer {
		return ""
	}
	return s
}

// ForwardAuth hands each request to an auth provider by its public URL first;
// a 2xx lets it through with CopyHeaders copied onto the request.
type ForwardAuth struct {
	URL         string   `json:"url"`
	CopyHeaders []string `json:"copy_headers,omitempty"`
}

// BasicAuth: Password may be a ${{ }} ref, expanded at build time.
type BasicAuth struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// Timeouts are seconds on the upstream transport; 0 = Caddy's default.
type Timeouts struct {
	Dial  int `json:"dial,omitempty"`
	Read  int `json:"read,omitempty"`
	Write int `json:"write,omitempty"`
}

var (
	hostRe   = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	methodRe = regexp.MustCompile(`^[A-Z]+$`)
)

// HostUpstream is the host as the proxy sees it (it resolves to host-gateway):
// the upstream of a tile on the host network.
const HostUpstream = "stackr"

// Ingress is the tile's ingress network: its replicas and the proxy, nothing else.
func Ingress(tileID string) string { return "stackr-ingress-" + tileID }

func (l *Leaf) Get(ctx context.Context, id string) (store.Domain, error) {
	return l.domains.Get(ctx, id)
}

func (l *Leaf) List(ctx context.Context) ([]store.Domain, error) { return l.domains.List(ctx) }

func (l *Leaf) ListByTile(ctx context.Context, tileID string) ([]store.Domain, error) {
	return l.domains.ListByTile(ctx, tileID)
}

// Attach adds a domain to a tile. The first one opens the tile's ingress
// network and joins the proxy and the tile's running replicas (a fact) to it.
// dns01 says whether a wildcard host is under a managed DNS domain; if not it
// cannot get a certificate, so a wildcard with HTTPS is refused.
func (l *Leaf) Attach(ctx context.Context, tileID string, s Spec, dns01 bool, replicas []string) (store.Domain, error) {
	d := store.Domain{ID: uuid.NewString(), TileID: tileID, CreatedAt: time.Now().UTC()}
	if err := l.fill(ctx, &d, s, dns01); err != nil {
		return d, err
	}
	have, err := l.domains.ListByTile(ctx, tileID)
	if err != nil {
		return d, err
	}
	d.Position = len(have)
	if len(have) == 0 {
		if err := l.OpenIngress(ctx, tileID, replicas); err != nil {
			return d, err
		}
	}
	if err := l.joinHost(ctx, &d); err != nil {
		return d, err
	}
	if err := l.domains.Create(ctx, d); err != nil {
		return d, err
	}
	return d, l.alignHost(ctx, d)
}

// Update replaces a domain with s; tile and position stay.
func (l *Leaf) Update(ctx context.Context, d store.Domain, s Spec, dns01 bool) (store.Domain, error) {
	was := d
	if err := l.fill(ctx, &d, s, dns01); err != nil {
		return d, err
	}
	moved := d.Host != was.Host
	if moved {
		if err := l.joinHost(ctx, &d); err != nil {
			return d, err
		}
	}
	if f := l.postClear.Load(); f != nil && !moved && was.TileIngress != "" && d.TileIngress == "" {
		sibs, err := l.siblings(ctx, d)
		if err != nil {
			return d, err
		}
		rows := []store.Domain{d}
		for _, o := range sibs {
			o.TileIngress = ""
			rows = append(rows, o)
		}
		if err := (*f)(ctx, rows); err != nil {
			return d, err
		}
	}
	if err := l.domains.Update(ctx, d); err != nil {
		return d, err
	}
	if moved || d.TileIngress != was.TileIngress {
		return d, l.alignHost(ctx, d)
	}
	return d, nil
}

// Detach removes a domain; the last one closes the tile's ingress network.
func (l *Leaf) Detach(ctx context.Context, d store.Domain) error {
	if err := l.domains.Delete(ctx, d.ID); err != nil {
		return err
	}
	left, err := l.domains.ListByTile(ctx, d.TileID)
	if err != nil || len(left) > 0 {
		return err
	}
	return l.CloseIngress(ctx, d.TileID)
}

// OpenIngress creates the tile's ingress network and connects the proxy and
// the given replicas. Idempotent.
func (l *Leaf) OpenIngress(ctx context.Context, tileID string, replicas []string) error {
	ctx, err := l.onController(ctx)
	if err != nil {
		return err
	}
	net := Ingress(tileID)
	labels := map[string]string{"stackr.tile": tileID}
	if _, err := docker.EnsureReserved(ctx, l.docker, l.res, net, labels, nil, nil); err != nil {
		return err
	}
	if err := l.docker.Connect(ctx, net, l.proxy, nil, ""); err != nil {
		return err
	}
	for _, c := range replicas {
		if err := l.docker.Connect(ctx, net, c, nil, ""); err != nil {
			return err
		}
	}
	return nil
}

// ReopenIngress puts the proxy back on every ingress network a domain row
// names. A recreated proxy container (an installer re-run after a
// `docker rm`) starts on none of them, and every route 502s until each
// tile redeploys; boot calls this before the first push. Idempotent.
func (l *Leaf) ReopenIngress(ctx context.Context) error {
	ds, err := l.domains.List(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, d := range ds {
		if seen[d.TileID] {
			continue
		}
		seen[d.TileID] = true
		if err := l.OpenIngress(ctx, d.TileID, nil); err != nil {
			return err
		}
	}
	return nil
}

// ProxyAddrs are the proxy container's IPs, one per network it has joined;
// none when it is not there.
func (l *Leaf) ProxyAddrs(ctx context.Context) ([]string, error) {
	ctx, err := l.onController(ctx)
	if err != nil {
		return nil, err
	}
	d, err := l.docker.Inspect(ctx, l.proxy)
	if errors.Is(err, docker.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(d.Networks))
	for _, ip := range d.Networks {
		if ip != "" {
			out = append(out, ip)
		}
	}
	return out, nil
}

// ProxyOn is what stackr.PROXY_IP and stackr.PROXY_CIDR read for tile
// tileID: the proxy's address on the tile's ingress network, and that
// network's subnet. The network opens first (the deploy joins it later,
// after the env is resolved). "" for a tile with no domain: the proxy never
// reaches it.
// ponytail: the IP is read at deploy; a recreated proxy may rejoin with
// another one until the tile redeploys. The subnet stays, so trust that.
func (l *Leaf) ProxyOn(ctx context.Context, tileID string) (ip, cidr string, err error) {
	ds, err := l.domains.ListByTile(ctx, tileID)
	if err != nil || len(ds) == 0 {
		return "", "", err
	}
	if err := l.OpenIngress(ctx, tileID, nil); err != nil {
		return "", "", err
	}
	if ctx, err = l.onController(ctx); err != nil {
		return "", "", err
	}
	d, err := l.docker.Inspect(ctx, l.proxy)
	if errors.Is(err, docker.ErrNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return l.docker.MemberAddr(ctx, Ingress(tileID), d.ID)
}

// CloseIngress disconnects every member of the tile's ingress network and
// removes it. Idempotent; the tile-delete flow calls it too, since the row
// cascade never reaches Detach.
func (l *Leaf) CloseIngress(ctx context.Context, tileID string) error {
	ctx, err := l.onController(ctx)
	if err != nil {
		return err
	}
	net := Ingress(tileID)
	members, err := l.docker.NetworkMembers(ctx, net)
	if err != nil {
		return err
	}
	for _, c := range members {
		if err := l.docker.Disconnect(ctx, net, c); err != nil {
			return err
		}
	}
	return l.docker.RemoveNetwork(ctx, net)
}

func (l *Leaf) fill(ctx context.Context, d *store.Domain, s Spec, dns01 bool) error {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s.Host)), ".") // the dotted form is never stored
	if err := CheckHost(host); err != nil {
		return errs.Invalidf("host", "%q is not a host name", s.Host)
	}
	if err := checkHostLength(host); err != nil {
		return err
	}
	path, err := CleanPath(s.Path)
	if err == nil && strings.Contains(strings.TrimSpace(s.Path), " ") {
		err = errs.Invalidf("path", "a path has no spaces, write %%20")
	}
	if err != nil {
		return err
	}
	if path == "" {
		if p := strings.TrimSpace(s.Path); p != "" && p != "/" {
			return errs.Invalidf("path", "that path is the whole host, leave the path empty")
		}
	}
	path = strings.ReplaceAll(path, " ", "%20") // stored as the URL writes it; the build reads it back
	https, force := On(s.HTTPS), On(s.ForceHTTPS)
	if https && strings.HasPrefix(host, "*.") && !dns01 {
		return errs.Invalidf("host", "a wildcard host needs a managed DNS domain for its certificate")
	}
	redirect := strings.ToLower(strings.TrimSpace(s.RedirectTo))
	if redirect != "" && (!hostRe.MatchString(redirect) || strings.HasPrefix(redirect, "*.")) {
		return errs.Invalidf("redirect_to", "%q is not a host name", s.RedirectTo)
	}
	if redirect == "" && (s.Port < 1 || s.Port > 65535) {
		return errs.Invalidf("port", "the container port must be 1 to 65535")
	}
	raw := strings.TrimSpace(s.RawCaddy)
	if err := checkExtras(s.Extras, raw != ""); err != nil {
		return err
	}
	if fa := s.Extras.ForwardAuth; fa != nil {
		if err := l.checkFwdTarget(ctx, *d, fa.URL); err != nil {
			return err
		}
	}
	s.Extras.Through = ThroughOf(s.Extras.Through)
	if raw != "" {
		if err := checkRaw(raw); err != nil {
			return errs.Invalidf("raw_caddy", "%s", err.Error())
		}
	}
	all, err := l.domains.List(ctx)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(all, func(o store.Domain) bool {
		return o.ID != d.ID && strings.EqualFold(o.Host, host) && PathKey(o.Path) == PathKey(path)
	}); i >= 0 {
		if !l.sameOrg(ctx, d.TileID, all[i].TileID) {
			return errs.Conflictf("%s%s is already used by another organization", host, path) // nothing of theirs is named
		}
		on := "another tile"
		if l.tileName != nil {
			on = "tile " + l.tileName(ctx, all[i].TileID)
		}
		return errs.Conflictf("%s%s already exists on %s (upper and lower case count as the same)", all[i].Host, all[i].Path, on)
	}
	extras, _ := json.Marshal(s.Extras)
	d.Host = host
	d.Path = path
	d.ContainerPort = s.Port
	d.HTTPS = https
	d.ForceHTTPS = force
	d.RedirectTo = redirect
	d.Auto = s.Auto
	d.ResourceID = s.ResourceID
	d.ProxyJSON = string(extras)
	d.RawCaddy = raw
	d.Records = s.Records
	d.TileIngress = strings.TrimSpace(s.TileIngress)
	return nil
}

// checkFwdTarget refuses a new forward auth URL that cannot be served: one
// that does not resolve, or names a loopback or link-local address. A URL the
// row already holds is not looked at again, so a row can be edited or promoted
// while DNS is down. A private host is accepted; the deploy asks for approval.
// One lookup, under the request's ctx; the org's tile names are listed only
// when that lookup alone does not settle it.
func (l *Leaf) checkFwdTarget(ctx context.Context, d store.Domain, rawURL string) error {
	if old, err := ExtrasOf(d); err == nil && old.ForwardAuth != nil && old.ForwardAuth.URL == rawURL {
		return nil
	}
	var approved []netip.Addr
	if l.approved != nil {
		if host, port, herr := FwdHost(rawURL); herr == nil {
			var aerr error
			if approved, aerr = l.approved(ctx, d.TileID, host, port); aerr != nil {
				return aerr
			}
		}
	}
	err := ResolveFwd(ctx, rawURL, nil, approved).Err
	var ap *FwdApprovalError
	if err == nil || errors.As(err, &ap) {
		return nil
	}
	var lk *FwdLookupError
	if errors.As(err, &lk) && l.orgNames != nil {
		names, nerr := l.orgNames(ctx, d.TileID)
		if nerr != nil {
			return nerr
		}
		if OrgHas(names, lk.Host) {
			return nil
		}
	}
	if _, ok := errs.IsInvalid(err); ok {
		return err
	}
	return errs.Invalidf(fwdField, "%s", err.Error())
}

func checkExtras(e Extras, raw bool) error {
	if err := CheckGuard(e, raw); err != nil {
		return err
	}
	return checkRest(e)
}

// CheckGuard validates through and allow; raw says the row carries raw Caddy
// config, which takes neither. The plan calls it too, so a bad file is
// refused at plan time.
func CheckGuard(e Extras, raw bool) error {
	switch e.Through {
	case "", ThroughServer, ThroughDirect, ThroughProxy:
	default:
		return errs.Invalidf("proxy.through", "must be server, direct or proxy")
	}
	if e.Allow != nil {
		if _, _, _, err := allowlist.Parse(e.Allow); err != nil {
			return errs.Invalidf("proxy.allow", "%s", err.Error())
		}
	}
	if raw && (e.Through != "" || e.Allow != nil) {
		return errs.Invalidf("proxy.through", "a raw Caddy route cannot take through or allow; its matcher may not be the host and path")
	}
	return nil
}

// CheckHost is whether h is a host name Caddy's host matcher will take: the
// shape of a name, and its punycode labels (a bad one, xn--z.example.net, makes
// Caddy refuse the whole config of the node).
func CheckHost(h string) error {
	if !hostRe.MatchString(h) {
		return errors.New("not a host name")
	}
	return checkIDNA(h)
}

// checkHostLength is DNS's limit: 253 characters, 63 in a label.
func checkHostLength(h string) error {
	if len(h) > 253 {
		return errs.Invalidf("host", "a host name has at most 253 characters")
	}
	for _, l := range strings.Split(h, ".") {
		if len(l) > 63 {
			return errs.Invalidf("host", "a part of a host name has at most 63 characters")
		}
	}
	return nil
}

// checkIDNA is the one thing about a stored host that Caddy refuses to load.
func checkIDNA(h string) error {
	_, err := idna.ToASCII(h)
	return err
}

// checkRaw is the shape Caddy needs of a raw route: one JSON object, a
// "match" list of objects and a "handle" list of objects that each name a
// handler. Whether the handler exists only Caddy can say.
func checkRaw(raw string) error {
	// Caddy decodes a route strictly: a key it does not know or one of the
	// wrong type fails the whole config before any route is set up.
	var r struct {
		Group    string                       `json:"group"`
		Match    []map[string]json.RawMessage `json:"match"`
		Handle   []map[string]json.RawMessage `json:"handle"`
		Terminal bool                         `json:"terminal"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if !json.Valid([]byte(raw)) || dec.Decode(&r) != nil { // Valid also refuses what follows the object
		return errors.New("raw Caddy config must be one JSON route object with match and handle as lists of objects")
	}
	for _, h := range r.Handle {
		var name string
		if json.Unmarshal(h["handler"], &name) != nil || name == "" {
			return errors.New("every handler of a raw Caddy route needs a \"handler\" name")
		}
	}
	return nil
}

// maxSeconds bounds the timeouts of a row: Caddy refuses a duration it cannot
// hold (99999999999s), and a day is no useful timeout to go beyond.
const maxSeconds = 86400

// checkLimits refuses the numbers of a row that Caddy would refuse to load.
func checkLimits(e Extras) error {
	if t := e.Timeouts; t != nil && (t.Dial > maxSeconds || t.Read > maxSeconds || t.Write > maxSeconds) {
		return errs.Invalidf("proxy.timeouts", "must be %d seconds or less", maxSeconds)
	}
	if e.MaxBodyMB > maxBodyMB {
		return errs.Invalidf("proxy.max_body_mb", "must be %d or less", maxBodyMB)
	}
	return nil
}

const maxBodyMB = 1 << 20

// What Caddy itself cannot hold: a duration is nanoseconds in an int64, a body
// limit is bytes in one. A stored row below these (the save limits above are
// newer) serves as before.
const (
	caddySeconds = 1<<63/1000000000 - 1
	caddyBodyMB  = 1<<43 - 1
)

// checkCaddyLimits holds only what Caddy refuses or overflows.
func checkCaddyLimits(e Extras) error {
	if t := e.Timeouts; t != nil && (t.Dial > caddySeconds || t.Read > caddySeconds || t.Write > caddySeconds) {
		return errs.Invalidf("proxy.timeouts", "a timeout is too long for the proxy")
	}
	if e.MaxBodyMB > caddyBodyMB {
		return errs.Invalidf("proxy.max_body_mb", "the body limit is too large for the proxy")
	}
	return nil
}

func checkRest(e Extras) error {
	if err := checkLimits(e); err != nil {
		return err
	}
	if e.BasicAuth != nil && e.BasicAuth.User == "" {
		return errs.Invalidf("proxy.basic_auth.user", "basic auth needs a user")
	}
	if a := e.BasicAuth; a != nil && strings.Contains(a.User, ":") && !strings.Contains(a.User, "${{") {
		return errs.Invalidf("proxy.basic_auth.user", "a user has no colon, a browser would cut it there")
	}
	if e.MaxBodyMB < 0 {
		return errs.Invalidf("proxy.max_body_mb", "must not be negative")
	}
	if t := e.Timeouts; t != nil && (t.Dial < 0 || t.Read < 0 || t.Write < 0) {
		return errs.Invalidf("proxy.timeouts", "must not be negative")
	}
	if err := checkProxyStrings(e); err != nil {
		return err
	}
	for k := range e.Headers {
		if k == "" || strings.ContainsAny(k, " :\r\n") {
			return errs.Invalidf("proxy.headers", "%q is not a header name", k)
		}
	}
	for _, m := range e.Methods {
		if !methodRe.MatchString(m) {
			return errs.Invalidf("proxy.methods", "%q is not an HTTP method (upper case)", m)
		}
	}
	return nil
}

// ExtrasOf parses a row's proxy_json.
func ExtrasOf(d store.Domain) (Extras, error) {
	var e Extras
	if d.ProxyJSON == "" {
		return e, nil
	}
	if err := json.Unmarshal([]byte(d.ProxyJSON), &e); err != nil {
		return e, errors.New("domain " + d.Host + d.Path + ": proxy_json: " + err.Error())
	}
	return e, nil
}

// CheckBraces refuses `{` and `}` in a user string headed for Caddy, which
// expands placeholders in most of its strings ({env.X}, {file.X}).
func CheckBraces(field, s string) error {
	if strings.ContainsAny(s, "{}") {
		return errs.Invalidf(field, "must not contain { or }")
	}
	return nil
}

var headerTokenRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// checkProxyStrings is every user string that lands in the Caddy JSON, the
// ones Caddy would expand as placeholders or that name a header. checkExtras
// runs it on write; domainRoute runs it again on build, so a row that got
// into the store another way is held instead of served open.
// Grammar only: where the forward auth host leads is the build's Fwd map.
func checkProxyStrings(e Extras) error {
	if fa := e.ForwardAuth; fa != nil {
		if _, _, err := FwdHost(fa.URL); err != nil {
			return err
		}
		for _, n := range fa.CopyHeaders {
			if !headerTokenRe.MatchString(n) {
				return errs.Invalidf("proxy.forward_auth.copy_headers", "%q is not a header name", n)
			}
		}
	}
	for k, v := range e.Headers {
		if err := CheckBraces("proxy.headers", k+v); err != nil {
			return err
		}
	}
	return nil
}
