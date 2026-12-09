package params

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
)

// The one resolver behind deploy, previews and CLI export:
//
//	${{ params.<collection>.<name> }}      env then stack, nearest wins, stops at stack
//	${{ org.params.<collection>.<name> }}  org, deliberately
//	${{ params.<collection>[<env>].<name> }}      another env's block ("pr" for the PR block)
//	${{ org.params.<collection>[<tier>].<name> }} another tier's org block
//	${{ self.<output> }}                   the consumer's own outputs
//	${{ tile.<slug>.<output> }}            sibling tile or slice tile, same env
//	${{ stackr.<NAME> }}                   what the server says about itself
//	${{ org.backups.<name> }}              a backup destination
//	${{ server.params.<collection>.<name> }}  the server scope, in the server file only
//	${{ env.name }}                        the consumer's env slug (provision_from only)
//
// An unset param is errs.Unset (the job parks); every other failure is a
// hard error carrying the ref as written. Nothing unresolved ever reaches a
// container. stack.<slug> and org.<slug> tile refs are gone (Removed): an
// instance elsewhere is reached through a slice tile in this env.

// refRe captures the body loosely: a malformed body must be an error, never
// left in place as literal text.
var refRe = regexp.MustCompile(`\$\{\{([^}]*)\}\}`)

func HasRef(s string) bool { return refRe.MatchString(s) }

// Refs are the bodies in a value, in order.
func Refs(s string) []string {
	var out []string
	for _, m := range refRe.FindAllStringSubmatch(s, -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}

type Kind string

const (
	KindParam    Kind = "param"
	KindOrgParam Kind = "org_param"
	KindSelf     Kind = "self"
	KindTile     Kind = "tile"
	KindStackr   Kind = "stackr"
	KindBackup   Kind = "backup"
	KindEnv      Kind = "env"
	// KindServerParam is a server-scope param or secret. Only the server
	// file's own items may read it (InServerFile): an org never reads one.
	KindServerParam Kind = "server_param"
)

type Ref struct {
	Kind   Kind
	Slug   string // tile slug, or the param collection
	Env    string // the [x] qualifier of a param ref: an env or tier slug, or "pr"; "" when absent
	Name   string // output, param name, stackr NAME, backup name
	Source string // the ref as written; every error carries it
}

// The closed set of stackr.<NAME>: an unknown name is a typo, never "".
const (
	ProxyIP   = "PROXY_IP"
	ProxyCIDR = "PROXY_CIDR"
)

var platformNames = map[string]bool{ProxyIP: true, ProxyCIDR: true}

// Removed is a ref form DECIDE 194 took out; the message names what
// replaces it.
type Removed struct {
	Source string // the ref as written
	Form   string // "stack.<slug>" or "org.<slug>"
}

func (e Removed) Error() string {
	return e.Source + ": " + e.Form + " refs are gone; declare a slice tile, see DECIDE 194"
}

// Parse decodes one body (the text between ${{ and }}).
func Parse(body string) (Ref, error) {
	b := strings.TrimSpace(body)
	p := strings.Split(b, ".")
	r := Ref{Source: "${{ " + b + " }}"}
	// The [x] qualifier sits on the collection of params and org.params only.
	ci := -1
	switch {
	case len(p) == 3 && p[0] == "params":
		ci = 1
	case len(p) == 4 && p[0] == "org" && p[1] == "params":
		ci = 2
	}
	switch {
	case ci >= 0:
		if i := strings.IndexByte(p[ci], '['); i >= 0 {
			e := strings.TrimSuffix(p[ci][i+1:], "]")
			if e == p[ci][i+1:] || !slug.Valid(e) {
				return r, fmt.Errorf("%s: want %s[<env>], where <env> is a slug or pr", r.Source, p[ci][:i])
			}
			p[ci], r.Env = p[ci][:i], e
		}
	case strings.ContainsAny(b, "[]"):
		return r, fmt.Errorf("%s: an [env] qualifier is only valid on params.<collection>[<env>].<name> and org.params.<collection>[<tier>].<name>", r.Source)
	}
	switch {
	case len(p) == 3 && p[0] == "params":
		r.Kind, r.Slug, r.Name = KindParam, p[1], p[2]
	case len(p) == 4 && p[0] == "org" && p[1] == "params":
		r.Kind, r.Slug, r.Name = KindOrgParam, p[2], p[3]
	case len(p) == 4 && p[0] == "server" && p[1] == "params":
		r.Kind, r.Slug, r.Name = KindServerParam, p[2], p[3]
	case p[0] == "server":
		return r, fmt.Errorf("%s: want server.params.<collection>.<name>", r.Source)
	case len(p) == 3 && p[0] == "org" && p[1] == "backups":
		r.Kind, r.Name = KindBackup, p[2]
		if !slug.Valid(r.Name) {
			return r, fmt.Errorf("%s: %q is not a valid name", r.Source, r.Name)
		}
		return r, nil
	case len(p) == 2 && p[0] == "env":
		if p[1] != "name" {
			return r, fmt.Errorf("%s: the only env ref is ${{ env.name }}", r.Source)
		}
		r.Kind, r.Name = KindEnv, p[1]
		return r, nil
	case len(p) == 2 && p[0] == "self":
		r.Kind, r.Name = KindSelf, p[1]
	case len(p) == 2 && p[0] == "stackr":
		if !platformNames[p[1]] {
			return r, fmt.Errorf("%s: %q is not a stackr value (want %s or %s)", r.Source, p[1], ProxyCIDR, ProxyIP)
		}
		r.Kind, r.Name = KindStackr, p[1]
		return r, nil
	case len(p) == 3 && (p[0] == "tile" || p[0] == "stack" || p[0] == "org"):
		// Without this, ${{ org.params.x.y }} and a tile named params read alike.
		if p[1] == "params" {
			return r, fmt.Errorf("%s: params is reserved; write ${{ %s.params.<collection>.<name> }}", r.Source, p[0])
		}
		if p[0] != "tile" {
			return r, Removed{
				Source: r.Source,
				Form:   p[0] + "." + p[1],
			}
		}
		r.Kind, r.Slug, r.Name = KindTile, p[1], p[2]
		if !slug.Valid(r.Slug) {
			return r, fmt.Errorf("%s: %q is not a valid tile name", r.Source, r.Slug)
		}
	default:
		return r, fmt.Errorf("%s: want params.<collection>.<name>, org.params.<collection>.<name>, "+
			"self.<output>, tile.<slug>.<output>, stackr.<NAME>, org.backups.<name> or env.name", r.Source)
	}
	if (r.Kind == KindParam || r.Kind == KindOrgParam || r.Kind == KindServerParam) && !slug.ValidName(r.Slug) {
		return r, fmt.Errorf("%s: %q is not a valid collection name", r.Source, r.Slug)
	}
	// A tile's outputs are identifier shaped: url_pooled beside host and port.
	valid := slug.ValidName
	if r.Kind == KindTile || r.Kind == KindSelf {
		valid = slug.ValidEnvKey
	}
	if !valid(r.Name) {
		return r, fmt.Errorf("%s: %q is not a valid name", r.Source, r.Name)
	}
	return r, nil
}

// Where a ref sits decides which kinds it may use.
type Where string

const (
	InEnv        Where = "env"
	InCommand    Where = "command"
	InDomain     Where = "domain"      // params only, never a secret, never a tile output (a cycle)
	InBackupDest Where = "backup_dest" // org.backups only
	// InGate is a domain's basic-auth login: params, plain or secret. The
	// password is bcrypt-hashed before it reaches the proxy config.
	InGate Where = "gate"
	// InAllowList is an address list (published_allow, a domain's allow list):
	// stack and org params, never a secret, since the list shows in the panel
	// and the proxy config.
	InAllowList Where = "allow_list"
	// InProvisionFrom is a slice tile's target: params and env.name only.
	InProvisionFrom Where = "provision_from"
	// InServerFile is an item of stackr-server.yml (a backup dest key, later a
	// connector token): the only place server.params resolve.
	InServerFile Where = "server_file"
)

func allowed(w Where, k Kind) bool {
	switch w {
	case InEnv, InCommand:
		// ponytail: env.name is for provision_from; an env value could take
		// it too once someone needs the env's name in a container.
		return k != KindBackup && k != KindEnv && k != KindServerParam
	case InProvisionFrom:
		return k == KindParam || k == KindEnv
	case InDomain, InGate, InAllowList:
		return k == KindParam || k == KindOrgParam
	case InBackupDest:
		return k == KindBackup
	case InServerFile:
		return k == KindServerParam
	}
	return false
}

// Value is one param value and whether it is a secret.
type Value struct {
	V      string
	Secret bool
}

// Snapshot is everything the resolver may see, gathered by the caller first:
// the resolver makes no store call. Secret filtering happens while filling
// it (Values with secrets=false), never in here.
type Snapshot struct {
	Env       string           // the consumer's env slug, for ${{ env.name }}
	EnvParams map[string]Value // "<collection>.<name>", the consumer's own stack block (its env, or the stack pr block)
	OrgParams map[string]Value // the consumer's own org block (its tier, the org pr block, or the untiered org)
	// Tier is the consumer env's tier slug, "" when off-tier or a PR env. With
	// Env, it makes params.c[Env] and org.params.c[Tier] the own block.
	Tier string
	// Other holds the blocks a [x] ref may name, keyed "stack:<env>" and
	// "org:<tier>" ("stack:pr", "org:pr" for the PR blocks). A locked block has
	// no Values.
	Other map[string]Block
	// ServerParams is filled only for InServerFile; every other caller leaves
	// it nil, and the resolver refuses the ref before it looks.
	ServerParams map[string]Value
	Stackr       map[string]string // PROXY_IP / PROXY_CIDR
	Backups      map[string]string // backup name -> destination
	Self         Source
	Tiles        map[string]Source // by slug, the consumer's env
}

// Block is one stack or org param block as another env may see it.
type Block struct {
	Locked bool
	Values map[string]Value
}

// Source is one referenceable tile: a service's built-in outputs, or a
// slice tile's as the consumer's binding holds them.
type Source struct {
	Outputs  map[string]string
	Slice    bool
	Operated bool   // an operated tile: no outputs of its own, refs read a slice cut from it
	Attached bool   // slice only: a binding exists for this consumer
	Network  string // network the consumer must join; "" on its own env network
	Host     string // "name:ip" ExtraHosts line instead of Network: the instance is on another node
	// ReadHost and ReadNetwork are what the *_read outputs of a postgres
	// slice need instead of Host and Network, when they differ: a standby on
	// the consumer's node (its network) or the primary's VIP under the read
	// alias (a hosts line). Both empty = the same as the others.
	ReadHost, ReadNetwork string
}

type Resolver struct {
	snap  Snapshot
	deps  map[string]bool
	nets  map[string]bool
	hosts map[string]bool
	plain bool // a gate ref read a plain (non-secret) value
}

func NewResolver(s Snapshot) *Resolver {
	return &Resolver{snap: s, deps: map[string]bool{}, nets: map[string]bool{}, hosts: map[string]bool{}}
}

// Deps are the slugs referenced; Networks the shared networks to join.
func (rr *Resolver) Deps() []string {
	return slices.Sorted(maps.Keys(rr.deps))
}

func (rr *Resolver) Networks() []string {
	return slices.Sorted(maps.Keys(rr.nets))
}

// Hosts are the ExtraHosts lines for instances on other nodes.
func (rr *Resolver) Hosts() []string {
	return slices.Sorted(maps.Keys(rr.hosts))
}

// Expand substitutes every ref in one string sitting at w. Any failure is an
// error and no value, never a half-expanded string.
func (rr *Resolver) Expand(w Where, val string) (string, error) {
	if !HasRef(val) {
		return val, nil
	}
	var firstErr error
	out := refRe.ReplaceAllStringFunc(val, func(m string) string {
		v, err := rr.one(w, refRe.FindStringSubmatch(m)[1])
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return v
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

// ExpandGate is Expand at InGate, and whether a plain variable fed it.
func (rr *Resolver) ExpandGate(val string) (string, bool, error) {
	rr.plain = false
	v, err := rr.Expand(InGate, val)
	return v, rr.plain, err
}

func serverRefErr(r Ref, w Where) error {
	return fmt.Errorf("%s: server params are readable only in the server file (stackr-server.yml), never in %s", r.Source, w)
}

// RefuseServerRefs is the save-time half of that rule: an error for the first
// server ref in vals, with the text Expand gives at deploy.
func RefuseServerRefs(w Where, vals ...string) error {
	for _, v := range vals {
		for _, b := range Refs(v) {
			if r, err := Parse(b); err == nil && r.Kind == KindServerParam {
				return serverRefErr(r, w)
			}
		}
	}
	return nil
}

func (rr *Resolver) one(w Where, body string) (string, error) {
	r, err := Parse(body)
	if err != nil {
		return "", err
	}
	if r.Kind == KindServerParam && w != InServerFile {
		return "", serverRefErr(r, w)
	}
	if !allowed(w, r.Kind) {
		return "", fmt.Errorf("%s: a %s ref is not allowed in %s", r.Source, r.Kind, w)
	}
	return rr.lookup(w, r)
}

func (rr *Resolver) lookup(w Where, r Ref) (string, error) {
	key := r.Slug + "." + r.Name
	param := func(v Value, ok bool, unset string) (string, error) {
		switch {
		case !ok:
			return "", errs.Unset{Param: unset}
		case v.Secret && w == InDomain:
			return "", fmt.Errorf("%s: %s is a secret, and a domain is public", r.Source, key)
		case v.Secret && w == InAllowList:
			return "", fmt.Errorf("%s: %s is a secret, and an allow list shows in the panel and the proxy config", r.Source, key)
		case v.Secret && w == InProvisionFrom:
			return "", fmt.Errorf("%s: %s is a secret, and a provision_from target reaches plans and logs", r.Source, key)
		}
		if w == InGate && !v.Secret {
			rr.plain = true
		}
		return v.V, nil
	}
	if r.Env != "" {
		return rr.qualified(r, param)
	}
	switch r.Kind {
	case KindParam:
		v, ok := rr.snap.EnvParams[key]
		return param(v, ok, key)
	case KindOrgParam:
		v, ok := rr.snap.OrgParams[key]
		return param(v, ok, "org."+key)
	case KindServerParam:
		v, ok := rr.snap.ServerParams[key]
		return param(v, ok, "server.params."+key)
	case KindStackr:
		if v := rr.snap.Stackr[r.Name]; v != "" {
			return v, nil
		}
		return "", fmt.Errorf("%s: only a tile with a domain has one; the proxy reaches the tile over that domain's network", r.Source)
	case KindEnv:
		if rr.snap.Env == "" {
			return "", fmt.Errorf("%s: no environment here", r.Source)
		}
		return rr.snap.Env, nil
	case KindBackup:
		if v, ok := rr.snap.Backups[r.Name]; ok {
			return v, nil
		}
		return "", fmt.Errorf("%s: this org has no backup destination named %q", r.Source, r.Name)
	case KindSelf:
		if v, ok := rr.snap.Self.Outputs[r.Name]; ok {
			return v, nil
		}
		return "", fmt.Errorf("%s: this tile publishes no output named %q; valid: %s", r.Source, r.Name, strings.Join(slices.Sorted(maps.Keys(rr.snap.Self.Outputs)), ", "))
	case KindTile:
		return rr.tile(r)
	}
	return "", fmt.Errorf("%s: unsupported reference", r.Source)
}

// qualified reads params.c[x].n and org.params.c[x].n: the own block, or one
// named in Other that is not locked.
func (rr *Resolver) qualified(r Ref, param func(Value, bool, string) (string, error)) (string, error) {
	key := r.Slug + "." + r.Name
	vals, unset, own, what, pre := rr.snap.EnvParams, r.Slug+"["+r.Env+"]."+r.Name, r.Env == rr.snap.Env, "env", "stack:"
	if r.Kind == KindOrgParam {
		vals, unset, own, what, pre = rr.snap.OrgParams, "org."+unset, rr.snap.Tier != "" && r.Env == rr.snap.Tier, "tier", "org:"
	}
	if !own {
		b, ok := rr.snap.Other[pre+r.Env]
		switch {
		case !ok:
			return "", fmt.Errorf("%s: no %s %s", r.Source, what, r.Env)
		case b.Locked:
			return "", fmt.Errorf("%s: %s is locked; unlock it to read it from here", r.Source, r.Env)
		}
		vals = b.Values
	}
	v, ok := vals[key]
	return param(v, ok, unset)
}

func (rr *Resolver) tile(r Ref) (string, error) {
	src, ok := rr.snap.Tiles[r.Slug]
	if !ok {
		return "", fmt.Errorf("%s: no tile or slice in this environment named %q", r.Source, r.Slug)
	}
	if src.Operated {
		return "", fmt.Errorf("%s: %s is an operated tile; refs read a slice cut from it (a slice tile with provision_from <stack>:<env>:%s)", r.Source, r.Slug, r.Slug)
	}
	// Referencing is not access: the consumer's deploy mints its binding.
	if src.Slice && !src.Attached {
		return "", fmt.Errorf("%s: slice %s is not bound to this tile", r.Source, r.Slug)
	}
	v, ok := src.Outputs[r.Name]
	if !ok {
		return "", fmt.Errorf("%s: %s publishes no output named %q; valid: %s", r.Source, r.Slug, r.Name, strings.Join(slices.Sorted(maps.Keys(src.Outputs)), ", "))
	}
	rr.deps[r.Slug] = true
	// Blank: the instance never deployed; joining "" would fail on the
	// network instead of on the dependency.
	host, net := src.Host, src.Network
	if strings.Contains(r.Name, "_read") && (src.ReadHost != "" || src.ReadNetwork != "") {
		host, net = src.ReadHost, src.ReadNetwork
	}
	if host != "" {
		rr.hosts[host] = true
	} else if net != "" {
		rr.nets[net] = true
	}
	return v, nil
}

// Endpoint is a service tile's address as stackr knows it.
type Endpoint struct {
	Alias    string // network alias (the slug today), resolves on shared networks too
	Port     int
	Protocol string // http | https | tcp
	Domains  []Domain
}

type Domain struct {
	Host     string
	HTTPS    bool
	Redirect bool
}

// Outputs is the built-in set a service tile publishes. An absent name is the
// contract: tcp has no url; public_* is absent until a non-redirect domain
// exists, so a ref to it fails the deploy instead of resolving to "".
func (e Endpoint) Outputs() map[string]string {
	if e.Port == 0 {
		return nil
	}
	port := strconv.Itoa(e.Port)
	proto := e.Protocol
	if proto == "" {
		proto = "http"
	}
	out := map[string]string{"host": e.Alias, "port": port}
	if proto == "http" || proto == "https" {
		out["url"] = proto + "://" + e.Alias + ":" + port
	}
	for _, d := range e.Domains {
		if d.Redirect {
			continue
		}
		scheme := "http"
		if d.HTTPS {
			scheme = "https"
		}
		out["public_url"], out["public_domain"] = scheme+"://"+d.Host, d.Host
		break
	}
	return out
}

// ServerRefs are the server params ("collection.name") a server-file item
// refs, in order. Any other ref form, or a malformed one, is an error: the
// server file reads server.params and nothing else. The caller checks each
// key against what exists, so a missing one blocks only its own item.
func ServerRefs(s string) ([]string, error) {
	var out []string
	for _, body := range Refs(s) {
		r, err := Parse(body)
		switch {
		case err != nil:
			return nil, err
		case r.Kind != KindServerParam:
			return nil, fmt.Errorf("%s: the server file reads only ${{ server.params.<collection>.<name> }}", r.Source)
		}
		out = append(out, r.Slug+"."+r.Name)
	}
	return out, nil
}
