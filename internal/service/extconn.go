package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/imgcopy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/regfront"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Installing a connector somebody else wrote: plan (read the image, store
// nothing), install, update, move, set limits, remove. The kind of an install
// is "x-" plus its id, offered only to the level it was installed at.

const (
	// installWait is how long an install, update or move waits for the
	// container to answer its health check.
	installWait = 60 * time.Second
	// installPoll is the pause between two health checks of that wait.
	installPoll = time.Second
	// connectorMemoryMax and connectorCPUMax stop a typo from asking for a rack.
	connectorMemoryMax = 1 << 20 // MB
	connectorCPUMax    = 1024.0
	// installBudget bounds one install, update or move from the image copy to
	// the last health check. It runs on its own clock: a client that hangs up
	// does not roll back an install that was going well.
	installBudget = 10 * time.Minute
	// connectorKindPrefix is how the adapter names a kind: x-<install id>.
	connectorKindPrefix = "x-"
)

var digestOnly = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// xinstall is the state of the install verbs: one at a time per level, and the seams a
// test swaps for the outside registry.
type xinstall struct {
	mu     sync.Mutex
	levels map[string]*sync.Mutex // the install lock of each org id, "" = the server
	// resolve is the digest ref (no digest in it) points at; nil = the
	// registry's answer to a HEAD.
	resolve func(ctx context.Context, ref, user, pass string) (string, error)
	// read is the manifest of ref (pinned by digest); nil = extmanifest.Read.
	read func(ctx context.Context, ref, user, pass, arch string, builtin func(string) bool) (*extmanifest.Manifest, error)
	// wait and poll override installWait and installPoll when set.
	wait, poll time.Duration
	// held counts the digests of installs being updated: the old one must stay
	// in the registry until the update is done, for the rollback.
	held map[string]int
}

// keep marks digest as needed by an update that is running; call the result
// when it ends.
func (x *xinstall) keep(digest string) func() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.held == nil {
		x.held = map[string]int{}
	}
	x.held[digest]++
	return func() {
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.held[digest]--; x.held[digest] <= 0 {
			delete(x.held, digest)
		}
	}
}

// heldDigests are the digests an update in flight still needs.
func (x *xinstall) heldDigests() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]string, 0, len(x.held))
	for d := range x.held {
		out = append(out, d)
	}
	return out
}

// lock takes the install lock of one level (an org, or the server when org is
// nil) and returns its unlock: one slow registry holds up that level only.
func (x *xinstall) lock(org *string) func() {
	key := ""
	if org != nil {
		key = *org
	}
	x.mu.Lock()
	if x.levels == nil {
		x.levels = map[string]*sync.Mutex{}
	}
	l := x.levels[key]
	if l == nil {
		l = &sync.Mutex{}
		x.levels[key] = l
	}
	x.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// What a screen shows about an install, in plain words.
type (
	// ConnectorJob is one thing a connector does for stackr.
	ConnectorJob struct {
		Name  string `json:"name"`
		Words string `json:"words"`
	}
	// ConnectorPermission is a permission asked or granted, with its plain
	// words and the author's reason.
	ConnectorPermission struct {
		Name       string `json:"name"`
		Words      string `json:"words"`
		Reason     string `json:"reason"`
		Dangerous  bool   `json:"dangerous"`
		ServerOnly bool   `json:"server_only"`
	}
	// ConnectorHost is a host the connector says it reaches, and why.
	ConnectorHost struct {
		Host   string `json:"host"`
		Reason string `json:"reason"`
	}
	// ConnectorNodeOption is a node an install may run on. Why is set when
	// it cannot be picked now. Default is the controller.
	ConnectorNodeOption struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		Controller bool   `json:"controller"`
		Default    bool   `json:"default"`
		Why        string `json:"why,omitempty"`
	}
	// ConnectorChange is what an update changes against the running version.
	ConnectorChange struct {
		VersionFrom        string                `json:"version_from"`
		VersionTo          string                `json:"version_to"`
		PermissionsAdded   []ConnectorPermission `json:"permissions_added"`
		PermissionsRemoved []ConnectorPermission `json:"permissions_removed"`
		HostsAdded         []ConnectorHost       `json:"hosts_added"`
		HostsRemoved       []ConnectorHost       `json:"hosts_removed"`
		LimitsChanged      bool                  `json:"limits_changed"`
		MemoryFrom         int                   `json:"memory_from_mb"`
		MemoryTo           int                   `json:"memory_to_mb"`
		CPUFrom            float64               `json:"cpu_from"`
		CPUTo              float64               `json:"cpu_to"`
	}
)

// ConnectorPlan is everything the review screen shows before anything is
// stored. Image is the reference pinned by Digest: what an install sends back
// with the permissions the person approved.
type ConnectorPlan struct {
	Contract    int                   `json:"contract"`
	Level       string                `json:"level"` // "org" or "server"
	OrgID       *string               `json:"org_id"`
	InstallID   string                `json:"install_id,omitempty"` // an update's
	Name        string                `json:"name"`
	Label       string                `json:"label"`
	Hint        string                `json:"hint"`
	Version     string                `json:"version"`
	Jobs        []ConnectorJob        `json:"jobs"`
	Permissions []ConnectorPermission `json:"permissions"`
	Hosts       []ConnectorHost       `json:"hosts"`
	// HostsEnforced is false: stackr shows the hosts and does not hold the
	// connector to them yet.
	HostsEnforced bool    `json:"hosts_enforced"`
	Image         string  `json:"image"`
	Digest        string  `json:"digest"`
	MemoryMB      int     `json:"memory_mb"`
	CPU           float64 `json:"cpu"`
	Port          int     `json:"port"`
	LimitsNote    string  `json:"limits_note,omitempty"`
	// Nodes it may run on; for an update, the one it runs on is marked
	// Default instead of the controller.
	Nodes []ConnectorNodeOption `json:"nodes"`
	// SeesProviderLogins is true for a server level install: it will see
	// the provider logins of every org its connections are shared with.
	SeesProviderLogins bool `json:"sees_provider_logins"`
	// StackrProxy: it asks to reach stackr's private listener, which serves
	// every org's private sites. Server level installs only; shown flagged.
	StackrProxy bool `json:"stackr_proxy"`
	// Change is set on an update plan.
	Change           *ConnectorChange              `json:"change,omitempty"`
	SettingsRevision string                        `json:"settings_revision,omitempty"`
	Lifecycle        []ConnectorLifecycleStageView `json:"lifecycle,omitempty"`
}

// ConnectorProblem is an open warning of an install.
type ConnectorProblem struct {
	Name     string    `json:"name"` // "run" for the run loop's
	Severity string    `json:"severity"`
	Message  string    `json:"message"`
	Since    time.Time `json:"since"`
}

// ConnectorInstallView is one install with its status, for a card and a
// drawer. Running is the container's state, not a health probe; a failing
// probe shows as a problem.
type ConnectorInstallView struct {
	Contract    int                   `json:"contract"`
	ID          string                `json:"id"`
	OrgID       *string               `json:"org_id"`
	Level       string                `json:"level"`
	Kind        string                `json:"kind"`
	Name        string                `json:"name"`
	Label       string                `json:"label"`
	Hint        string                `json:"hint"`
	Version     string                `json:"version"`
	Image       string                `json:"image"`
	Digest      string                `json:"digest"`
	Source      string                `json:"source,omitempty"`
	NodeID      string                `json:"node_id"`
	NodeName    string                `json:"node"`
	MemoryMB    int                   `json:"memory_mb"`
	CPU         float64               `json:"cpu"`
	Port        int                   `json:"port"`
	LimitsNote  string                `json:"limits_note,omitempty"`
	Jobs        []ConnectorJob        `json:"jobs"`
	Permissions []ConnectorPermission `json:"permissions"`
	Hosts       []ConnectorHost       `json:"hosts"`
	// StackrProxy: it may reach stackr's private listener (see ConnectorPlan).
	StackrProxy bool               `json:"stackr_proxy"`
	Running     bool               `json:"running"`
	Status      string             `json:"status"`
	Since       *time.Time         `json:"since,omitempty"`
	Restarts    int                `json:"restarts"` // the container's restart count, from the same inspect
	Problems    []ConnectorProblem `json:"problems"`
	Connections int                `json:"connections"`
	// ManifestOK is false when the stored manifest no longer parses: the
	// kind is not offered until it is updated.
	ManifestOK bool                    `json:"manifest_ok"`
	CreatedAt  time.Time               `json:"created_at"`
	Lifecycle  *ConnectorLifecycleView `json:"lifecycle,omitempty"`
	// Catalog is what a connector list says about it, nil when none names it.
	Catalog *CatalogMatch `json:"catalog,omitempty"`
	// LastLifecycle is available while the connector has no active run.
	LastLifecycle *ConnectorLifecycleOutcome `json:"last_lifecycle,omitempty"`
}

// ConnectorPlanIn is what a plan reads. OrgID nil = a server level install.
// The login is used for the read only and is never stored or shown.
type ConnectorPlanIn struct {
	// SupportsLifecycle is set by callers that display lifecycle review details.
	SupportsLifecycle bool    `json:"-"`
	OrgID             *string `json:"-"`
	Image             string  `json:"image"`
	User              string  `json:"user,omitempty"`
	Password          string  `json:"password,omitempty"`
	// List (id or name) narrows a bare word image to one connector list.
	List string `json:"list,omitempty"`
}

// ConnectorInstallIn is an install: the image reference, the digest the
// person reviewed, where it runs, its limits (0 = the manifest's) and the
// permissions approved. Nothing else comes from the client.
type ConnectorInstallIn struct {
	SupportsLifecycle bool     `json:"-"`
	OrgID             *string  `json:"-"`
	Image             string   `json:"image"`
	Digest            string   `json:"digest"`
	Source            string   `json:"source,omitempty"` // the reference as typed, to show back; Image when empty
	NodeID            string   `json:"node_id,omitempty"`
	MemoryMB          int      `json:"memory_mb,omitempty"`
	CPU               float64  `json:"cpu,omitempty"`
	Approved          []string `json:"approved"`
	User              string   `json:"user,omitempty"`
	Password          string   `json:"password,omitempty"`
	// List (id or name) narrows a bare word image to one connector list.
	List string `json:"list,omitempty"`
}

// ConnectorUpdateIn is an update: the new reference, the digest reviewed and
// the permissions approved. Limits and node stay as they are.
type ConnectorUpdateIn struct {
	SupportsLifecycle bool     `json:"-"`
	Image             string   `json:"image"`
	Digest            string   `json:"digest"`
	Source            string   `json:"source,omitempty"` // the reference as typed, to show back; Image when empty
	Approved          []string `json:"approved"`
	User              string   `json:"user,omitempty"`
	Password          string   `json:"password,omitempty"`
	SettingsRevision  string   `json:"settings_revision,omitempty"`
}

func levelOf(org *string) string {
	if org == nil {
		return "server"
	}
	return "org"
}

// connAuth is nil when by may manage installs of the org (nil = the server):
// an org owner for their org, a stackr admin for either.
func (o *Orchestrator) connAuth(by *Principal, org *string) error {
	if by == nil {
		return errs.ErrRefused
	}
	if org == nil {
		return authz.Can(by.Access, "connector.admin", authz.Resource{})
	}
	return authz.Can(by.Access, "connector.manage", authz.Resource{OrgID: *org})
}

// installAuth loads an install of the level org names (nil = the server) and
// checks by may manage it. An install of another level or org is not found,
// and a stranger to its org gets the same.
func (o *Orchestrator) installAuth(ctx context.Context, by *Principal, org *string, id string) (store.ConnectorInstall, error) {
	in, err := o.extconn.Get(ctx, id)
	if err != nil {
		return in, err
	}
	if (in.OrgID == nil) != (org == nil) || in.OrgID != nil && *in.OrgID != *org {
		return in, errs.ErrNotFound
	}
	return in, o.connAuth(by, in.OrgID)
}

func (o *Orchestrator) builtinKind(name string) bool {
	for _, e := range o.kinds.Entries() {
		if e.Owner.Scope == connectors.Builtin && (e.Kind.Name() == name || extmanifest.NormalLabel(e.Kind.Label()) == name) {
			return true
		}
	}
	return false
}

// sourceOf is the reference as the person typed it, kept to show back and to
// prefill the update. Only one that names the same repository as the pinned
// plan is kept, with nothing after it but a plain tag and the pinned digest,
// so free text, another tag and a login in front of the host never are.
func sourceOf(pinned, digest string, refs ...string) string {
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" || len(ref) > 300 || pinRef(ref, digest) != pinned {
			continue
		}
		if m := sourceTail.FindStringSubmatch(ref[len(strings.SplitN(pinned, "@", 2)[0]):]); m != nil && (m[2] == "" || m[2] == digest) {
			return ref
		}
	}
	return ""
}

var sourceTail = regexp.MustCompile(`^(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@(sha256:[a-f0-9]{64}))?$`)

// pinRef is ref (a tag, or none) pinned to digest: repo@digest.
func pinRef(ref, digest string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref + "@" + digest
}

// readImage resolves ref to a digest (reviewed, when the caller has one) and
// reads and checks the manifest there. The login goes to the registry and
// nowhere else.
func (o *Orchestrator) readImage(ctx context.Context, ref, reviewed, user, pass string, lifecycle bool) (pinned, digest string, m *extmanifest.Manifest, err error) {
	ref = strings.TrimSpace(ref)
	name, have, _ := strings.Cut(ref, "@")
	if ref == "" || len(ref) > 300 || strings.ContainsAny(ref, " \t\r\n") || !lregistry.ValidRef(name) {
		return "", "", nil, errs.Invalidf("image", "Give the image name, such as ghcr.io/acme/connector:1.")
	}
	digest = reviewed
	if digest == "" {
		digest = have
	}
	switch {
	case digest == "" && reviewed == "":
		resolve := o.xinst.resolve
		if resolve == nil {
			resolve = lregistry.Digest
		}
		if digest, err = resolve(ctx, name, user, pass); err != nil {
			return "", "", nil, imageErr(err)
		}
	case reviewed != "" && have != "" && have != reviewed:
		return "", "", nil, errs.Invalidf("digest", "That is not the version that was reviewed. Review the install again.")
	}
	if !digestOnly.MatchString(digest) {
		return "", "", nil, errs.Invalidf("digest", "That is not an image digest.")
	}
	pinned = pinRef(name, digest)
	m, err = o.readAt(ctx, pinned, user, pass, runtime.GOARCH, lifecycle)
	if err != nil {
		return "", "", nil, err
	}
	return pinned, digest, m, nil
}

// readAt reads and checks the manifest of the pinned image for one CPU type.
func (o *Orchestrator) readAt(ctx context.Context, pinned, user, pass, arch string, lifecycle bool) (*extmanifest.Manifest, error) {
	read := o.xinst.read
	if read == nil {
		read = extmanifest.Read
		if lifecycle {
			read = extmanifest.ReadWithLifecycle
		}
	}
	m, err := read(ctx, pinned, user, pass, arch, o.builtinKind)
	if err != nil {
		var ref *extmanifest.Refusal
		if errors.As(err, &ref) {
			msg := ref.Msg
			if ref.Key == "image" { // about the image, not a key of its manifest: a plain sentence
				msg = sentence(strings.TrimPrefix(msg, "image: "))
			}
			return nil, errs.Invalidf("image", "%s", msg)
		}
		return nil, imageErr(err)
	}
	if m.Lifecycle != nil && !lifecycle {
		return nil, errs.Invalidf("image", "This installation requires the connector lifecycle contract.")
	}
	return m, nil
}

// sameOnNode refuses an install on a node of another CPU type than the
// controller's when a multi platform image carries a different manifest there.
func (o *Orchestrator) sameOnNode(ctx context.Context, nodeID, pinned, user, pass string, shown *extmanifest.Manifest) error {
	arch := o.nodeArch(ctx, nodeID)
	if arch == "" || arch == runtime.GOARCH {
		return nil
	}
	m, err := o.readAt(ctx, pinned, user, pass, arch, shown.Lifecycle != nil)
	if err != nil {
		return err
	}
	if m.Raw != shown.Raw {
		return errs.Conflictf("This image's manifest is different on that node's platform.")
	}
	return nil
}

func imageErr(err error) error {
	switch {
	case errors.Is(err, lregistry.ErrUnauthorized):
		return errs.Invalidf("image", "The registry refused the login, or the image is private.")
	case errors.Is(err, lregistry.ErrNotFound):
		return errs.Invalidf("image", "The registry has no such image.")
	}
	return errs.Conflictf("The image could not be read from its registry.")
}

func permissionsOf(m *extmanifest.Manifest) []ConnectorPermission {
	out := []ConnectorPermission{}
	for _, a := range m.Permissions {
		p, _ := extmanifest.PermissionByName(a.Name)
		out = append(out, ConnectorPermission{Name: a.Name, Words: p.Words, Reason: a.Reason, Dangerous: p.Dangerous, ServerOnly: p.ServerOnly})
	}
	out = append(out, connectorPublicPermissions(m)...)
	if asksConnectorRemovalAccounts(m) {
		out = append(out, connectorRemovalAccountPermission())
	}
	return out
}

// jobsOf is the jobs a manifest declares in words. A connector whose ingresses
// are all private puts sites on a private network, not on the internet.
func jobsOf(m *extmanifest.Manifest) []ConnectorJob {
	out := []ConnectorJob{}
	for _, name := range m.Jobs {
		for _, j := range extmanifest.Jobs {
			if j.Name != name {
				continue
			}
			words := j.Words
			if name == "tile_ingress" && len(m.TileIngress) > 0 && !slices.ContainsFunc(m.TileIngress, func(t extmanifest.TileIngress) bool { return !t.Private() }) {
				words = "Puts your sites on your tailnet"
			}
			out = append(out, ConnectorJob{Name: j.Name, Words: words})
		}
	}
	return out
}

// ConnectorKindName is the kind name of install id's connections.
func ConnectorKindName(id string) string { return connectorKindPrefix + id }

func hostsOf(m *extmanifest.Manifest) []ConnectorHost {
	out := []ConnectorHost{}
	for _, n := range m.Network {
		if n.Out != "" { // stackr_proxy is no host: the plan flags it
			out = append(out, ConnectorHost{Host: n.Out, Reason: n.Reason})
		}
	}
	return out
}

// nodeOptions are the nodes an install of org may run on: every node for the
// server level, the nodes open to the org otherwise. current is the node an
// update marks as the default ("" = the controller).
func (o *Orchestrator) nodeOptions(ctx context.Context, org *string, current string) ([]ConnectorNodeOption, error) {
	ns, err := o.nodeLeaf().List(ctx)
	if err != nil {
		return nil, err
	}
	ctl, err := o.controllerID(ctx)
	if err != nil {
		return nil, err
	}
	if current == "" {
		current = ctl
	}
	out := []ConnectorNodeOption{}
	for _, n := range ns {
		if n.Status == node.StatusPending || n.Status == node.StatusJoined {
			continue
		}
		if org != nil {
			if ok, err := o.nodeOpenToOrg(ctx, n.ID, *org); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
		}
		opt := ConnectorNodeOption{ID: n.ID, Name: n.Name, Controller: n.ID == ctl, Default: n.ID == current}
		nctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := o.NodeRunsConnectors(nctx, n.ID); err != nil {
			opt.Why = nodeWhy(err)
		}
		cancel()
		out = append(out, opt)
	}
	slices.SortStableFunc(out, func(a, b ConnectorNodeOption) int {
		if a.Default != b.Default {
			if a.Default {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func nodeWhy(err error) string {
	var down *NodeDownError
	switch {
	case errors.As(err, &down):
		return "It is offline."
	case errors.Is(err, ErrConnectorNodeOld):
		return ErrConnectorNodeOld.Msg
	}
	return "It cannot run connectors now."
}

// ConnectorNodes are the nodes an install of a level may run on, with the
// reason one cannot be picked now. installID, when set, marks the node that
// install runs on as the default; else the controller is.
func (o *Orchestrator) ConnectorNodes(ctx context.Context, by *Principal, org *string, installID string) ([]ConnectorNodeOption, error) {
	if err := o.connAuth(by, org); err != nil {
		return nil, err
	}
	current := ""
	if installID != "" {
		in, err := o.installAuth(ctx, by, org, installID)
		if err != nil {
			return nil, err
		}
		current = in.NodeID
	}
	return o.nodeOptions(ctx, org, current)
}

// planOf reads the image and makes the review. reviewed is "" when the person
// has not yet seen a digest. A permission only a server level install may
// have is refused at org level here, so the review never offers it.
func (o *Orchestrator) planOf(ctx context.Context, org *string, self, image, reviewed, user, pass string) (ConnectorPlan, *extmanifest.Manifest, error) {
	return o.planConnectorImage(ctx, org, self, image, reviewed, user, pass, false)
}

func (o *Orchestrator) planConnectorImage(ctx context.Context, org *string, self, image, reviewed, user, pass string, lifecycle bool) (ConnectorPlan, *extmanifest.Manifest, error) {
	pinned, digest, m, err := o.readImage(ctx, image, reviewed, user, pass, lifecycle)
	if err != nil {
		return ConnectorPlan{}, nil, err
	}
	perms := permissionsOf(m)
	if org != nil {
		for _, p := range perms {
			if p.ServerOnly {
				return ConnectorPlan{}, nil, errs.Refusedf("%s asks for %q, which only a server level install may have.", m.Label, p.Name)
			}
		}
	}
	if err := o.checkTailscaleInstall(ctx, org, self, m); err != nil {
		return ConnectorPlan{}, nil, err
	}
	// an org's ways of reaching a tile are its DNS connection's
	if org != nil && slices.Contains(m.Jobs, "tile_ingress") && !slices.Contains(m.Jobs, "dns") {
		return ConnectorPlan{}, nil, errs.Refusedf("%s offers ingresses without managing DNS, which only a server level install may do.", m.Label)
	}
	if err := o.checkIngressNames(org, self, m); err != nil {
		return ConnectorPlan{}, nil, err
	}
	// one install of a connector per level: two could not be told apart
	var have []store.ConnectorInstall
	if org != nil {
		have, err = o.extconn.ListByOrg(ctx, *org)
	} else {
		have, err = o.extconn.ListServer(ctx)
	}
	if err != nil {
		return ConnectorPlan{}, nil, err
	}
	if slices.ContainsFunc(have, func(x store.ConnectorInstall) bool { return x.Name == m.Name && x.ID != self }) {
		return ConnectorPlan{}, nil, errs.Conflictf("%s is already installed here. Update it instead.", m.Label)
	}
	return ConnectorPlan{
		Contract: m.Contract, Lifecycle: lifecyclePlanOf(m),
		Level: levelOf(org), OrgID: org, Name: m.Name, Label: m.Label, Hint: m.Hint, Version: m.Version,
		Jobs: jobsOf(m), Permissions: perms, Hosts: hostsOf(m),
		Image: pinned, Digest: digest,
		MemoryMB: m.Run.MemoryMB, CPU: m.Run.CPU, Port: m.Run.Port, LimitsNote: m.Run.LimitsNote,
		SeesProviderLogins: org == nil,
		StackrProxy:        hasStackrProxy(m),
	}, m, nil
}

func hasStackrProxy(m *extmanifest.Manifest) bool {
	_, old := m.StackrProxy()
	return old || declaresTailscale(m) && m.CanServePrivateIngress()
}

// ingressOnlyServer says install kind entry e is a server level install with
// the tile_ingress job and no dns job: the kind whose ingresses join every
// zone's list.
func ingressOnlyServer(e connectors.Entry) bool {
	caps := connectors.Caps(e.Kind)
	return e.Owner.Scope == connectors.ServerScope && slices.Contains(caps, connectors.CapTileIngress) && !slices.Contains(caps, connectors.CapDNS)
}

// checkIngressNames refuses a manifest whose ingress name another connector
// offers where the two would share a list: ingress names are unique across
// connectors, and a server level ingress only install joins every zone's
// list, so it must not repeat any name (nor may another connector repeat
// its). self is the install updated, "" for a new one.
func (o *Orchestrator) checkIngressNames(org *string, self string, m *extmanifest.Manifest) error {
	if len(m.TileIngress) == 0 {
		return nil
	}
	newOnly := org == nil && !slices.Contains(m.Jobs, "dns")
	for _, e := range o.kinds.Entries() {
		if e.Kind.Name() == connectorKindPrefix+self {
			continue
		}
		if !newOnly && !ingressOnlyServer(e) {
			continue
		}
		ti, ok := connectors.TileIngressOf(e.Kind.New())
		if !ok {
			continue
		}
		for _, have := range ti.Ingresses() {
			if slices.ContainsFunc(m.TileIngress, func(t extmanifest.TileIngress) bool { return t.Name == have.Name }) {
				return errs.Conflictf("%s offers an ingress called %q, which %s already offers. Ingress names are unique.", m.Label, have.Name, e.Kind.Label())
			}
		}
	}
	return nil
}

// PlanConnectorInstall reads the image and answers with everything the
// install screen shows. Nothing is stored and nothing is imported.
func (o *Orchestrator) PlanConnectorInstall(ctx context.Context, by *Principal, in ConnectorPlanIn) (ConnectorPlan, error) {
	if err := o.connAuth(by, in.OrgID); err != nil {
		return ConnectorPlan{}, err
	}
	if err := o.orgExists(ctx, in.OrgID); err != nil {
		return ConnectorPlan{}, err
	}
	image, from, err := o.catalogImage(ctx, in.Image, in.List)
	if err != nil {
		return ConnectorPlan{}, err
	}
	p, _, err := o.planConnectorImage(ctx, in.OrgID, "", image, "", in.User, in.Password, in.SupportsLifecycle)
	if err != nil {
		return p, fromList(err, from, image)
	}
	p.Nodes, err = o.nodeOptions(ctx, in.OrgID, "")
	return p, err
}

func (o *Orchestrator) orgExists(ctx context.Context, org *string) error {
	if org == nil {
		return nil
	}
	_, err := o.store.Orgs.Get(ctx, *org)
	return err
}

// approvedCovers is nil when approved is exactly the permissions m asks: one
// left out or one it never asked for is a changed review.
func approvedCovers(m *extmanifest.Manifest, approved []string) error {
	return approvedConnectorPermissions(m.Label, permissionsOf(m), approved)
}

func approvedConnectorPermissions(label string, asks []ConnectorPermission, approved []string) error {
	for _, a := range asks {
		if !slices.Contains(approved, a.Name) {
			return errs.Invalidf("approved", "%s asks for %q, which was not approved.", label, a.Name)
		}
	}
	for _, n := range approved {
		if !slices.ContainsFunc(asks, func(a ConnectorPermission) bool { return a.Name == n }) {
			return errs.Invalidf("approved", "%s does not ask for %q. Review the permissions again.", label, n)
		}
	}
	return nil
}

func grantsOf(id string, m *extmanifest.Manifest) []store.ConnectorGrant {
	asks := permissionsOf(m)
	out := make([]store.ConnectorGrant, 0, len(asks))
	for _, a := range asks {
		out = append(out, store.ConnectorGrant{InstallID: id, Permission: a.Name, Reason: a.Reason})
	}
	return out
}

// importInstall copies the image at pinned into the cluster registry, keeping
// its digest. An org's install lands under the org's name; a server level one
// under regfront.ConnectorsOrg, which has no org row and no org may pull or run. The login
// is used for this copy only.
func (o *Orchestrator) importInstall(ctx context.Context, org *string, pinned, user, pass, by string) (localRef, digest string, err error) {
	// the image is somebody else's: its registry may not send the copy to an internal address
	req := registry.ImportRequest{OrgSlug: regfront.ConnectorsOrg, Ref: pinned, Platforms: o.clusterPlatforms(ctx), By: by, SrcTransport: lregistry.HTTP.Transport}
	if org != nil {
		og, err := o.store.Orgs.Get(ctx, *org)
		if err != nil {
			return "", "", err
		}
		req.OrgID, req.OrgSlug = og.ID, og.Slug
	}
	if pass != "" {
		req.Auth = authn.FromConfig(authn.AuthConfig{Username: user, Password: pass})
	}
	res, err := o.regs.Import(ctx, req)
	if no := (*imgcopy.DeniedError)(nil); errors.As(err, &no) {
		return "", "", errors.New("the registry refused the login, or the image is private")
	}
	if err != nil {
		return "", "", fmt.Errorf("the image could not be copied into the cluster registry: %w", err)
	}
	return res.LocalRef, res.Digest, nil
}

// nodeFor is the node an install of org may run on: the controller when none
// is named. It must be open to the org, run connectors, and fit the limits.
func (o *Orchestrator) nodeFor(ctx context.Context, org *string, nodeID string, cpu float64, memMB int) (store.Node, error) {
	if nodeID == "" {
		id, err := o.controllerID(ctx)
		if err != nil {
			return store.Node{}, err
		}
		nodeID = id
	}
	n, err := o.store.Nodes.Get(ctx, nodeID)
	if errors.Is(err, errs.ErrNotFound) {
		return n, errs.Invalidf("node_id", "That server is not known.")
	}
	if err != nil {
		return n, err
	}
	if org != nil {
		if ok, err := o.nodeOpenToOrg(ctx, n.ID, *org); err != nil {
			return n, err
		} else if !ok {
			return n, errs.Invalidf("node_id", "That server is not open to this org.")
		}
	}
	if err := o.NodeRunsConnectors(ctx, n.ID); err != nil {
		if down := (*NodeDownError)(nil); errors.As(err, &down) {
			return n, errs.Conflictf("%s is offline.", n.Name)
		}
		return n, err
	}
	return n, o.checkLimits(ctx, n, cpu, memMB, "cpu", "memory")
}

func checkInstallLimits(memMB int, cpu float64) error {
	if memMB < 16 || memMB > connectorMemoryMax {
		return errs.Invalidf("memory_mb", "Give the memory in MB, at least 16.")
	}
	if cpu < 0.05 || cpu > connectorCPUMax {
		return errs.Invalidf("cpu", "Give the CPU in cores, at least 0.05.")
	}
	return nil
}

// stepFail is the plain error of a step that did not work. Docker's and the
// registry's words are kept, they never hold a token or a login.
func stepFail(what, step string, err error) error {
	return errs.Conflictf("%s stopped while %s: %s", what, step, oneLine(err.Error()))
}

// waitHealthy polls the install's health check until it answers or the wait
// is over.
func (o *Orchestrator) waitHealthy(ctx context.Context, id string) error {
	wait, poll := installWait, installPoll
	if o.xinst.wait > 0 {
		wait = o.xinst.wait
	}
	if o.xinst.poll > 0 {
		poll = o.xinst.poll
	}
	end := time.Now().Add(wait)
	for {
		err := o.ConnectorHealthy(ctx, id)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(end) {
			return fmt.Errorf("it did not answer its health check in %d seconds (%s)", int(wait/time.Second), oneLine(err.Error()))
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
}

// addInstallKind registers the kind of an install, calling it through
// CallInstall.
func (o *Orchestrator) addInstallKind(in store.ConnectorInstall, m *extmanifest.Manifest) error {
	k, owner := o.installKind(in, m)
	return o.AddConnectorKind(k, owner)
}

// installKind is the kind of an install and who owns it.
func (o *Orchestrator) installKind(in store.ConnectorInstall, m *extmanifest.Manifest) (*adapter.Kind, ConnectorOwner) {
	call := func(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
		return o.CallInstall(ctx, in.ID, method, path, body)
	}
	owner := ConnectorOwner{Scope: connectors.ServerScope}
	if in.OrgID != nil {
		owner = ConnectorOwner{Scope: connectors.OrgScope, Org: *in.OrgID}
	}
	return adapter.NewKind(in.ID, m, call), owner
}

// registerInstalledKinds gives every stored install its kind, before the
// first connector check, even when its container is down. A manifest that no
// longer parses (stackr got stricter) opens a problem for that install and
// leaves its kind out; the start goes on.
func (o *Orchestrator) registerInstalledKinds(ctx context.Context) {
	rows, err := o.extconn.ListAll(ctx)
	if err != nil {
		slog.Warn("connectors: installs not read", "err", err)
		return
	}
	for _, in := range rows {
		if err := o.connectorServingAvailable(ctx, in.ID, extmanifest.DeclaresLifecycle([]byte(in.Manifest))); err != nil {
			continue
		}
		key := "alert.xconn." + in.ID + ".manifest"
		m, err := extmanifest.ParseWithLifecycle([]byte(in.Manifest), o.builtinKind)
		if err != nil {
			slog.Warn("connectors: stored manifest refused", "install", in.ID, "name", in.Name, "err", err)
			o.openProblem(ctx, key, SevWarning, fmt.Sprintf("%s has a manifest this stackr no longer accepts: %v Update it to a newer version.", in.Label, err))
			continue
		}
		o.clearProblem(ctx, key)
		if err := o.addInstallKind(in, m); err != nil {
			slog.Warn("connectors: kind not registered", "install", in.ID, "name", in.Name, "err", err)
		}
	}
}

// clearInstallProblems drops every warning row of an install.
func (o *Orchestrator) clearInstallProblems(ctx context.Context, id string) {
	for _, prefix := range []string{"problem.xconn." + id + ".", "alert.xconn." + id + "."} {
		rows, err := o.store.Settings.ListPrefix(ctx, prefix)
		if err != nil {
			continue
		}
		for k := range rows {
			_ = o.store.Settings.Delete(ctx, k)
		}
	}
}

// connectorActorPrefix starts the actor id of a security log row a connector
// wrote by calling the connector API: the install's id after it ("" when the
// token matched no install).
const connectorActorPrefix = "connector:"

// ConnectorActorID is the actor id of the install in the security log.
func ConnectorActorID(installID string) string { return connectorActorPrefix + installID }

// IsConnectorActor says an actor id is a connector's, not a user's.
func IsConnectorActor(actorID string) bool { return strings.HasPrefix(actorID, connectorActorPrefix) }

// ConnectorActors names the installs that can appear as actors in the
// security log, by actor id.
func (o *Orchestrator) ConnectorActors(ctx context.Context) (map[string]string, error) {
	rows, err := o.extconn.ListAll(ctx)
	out := make(map[string]string, len(rows))
	for _, in := range rows {
		out[ConnectorActorID(in.ID)] = in.Label
	}
	return out, err
}

func (o *Orchestrator) auditInstall(ctx context.Context, by *Principal, action string, in store.ConnectorInstall, detail string) {
	ev := securitylog.Event{Action: action, TargetKind: "connector_install", TargetID: in.ID, Detail: oneLine(detail)}
	if by != nil {
		ev.ActorID, ev.KeyID = by.User.ID, by.KeyID
	}
	if err := securitylog.New(o.store.SecurityEvents).Append(context.WithoutCancel(ctx), ev); err != nil {
		slog.Error("audit", "action", action, "error", err.Error())
	}
}

// InstallConnector reads the reviewed digest again and checks every required
// approval. Lifecycle installations queue their first step. Legacy
// installations wait for readiness and are undone if startup fails.
func (o *Orchestrator) InstallConnector(ctx context.Context, by *Principal, in ConnectorInstallIn) (ConnectorInstallView, error) {
	if err := o.connAuth(by, in.OrgID); err != nil {
		return ConnectorInstallView{}, err
	}
	if err := o.orgExists(ctx, in.OrgID); err != nil {
		return ConnectorInstallView{}, err
	}
	if in.Digest == "" {
		return ConnectorInstallView{}, errs.Invalidf("digest", "Send the digest of the plan you reviewed.")
	}
	defer o.xinst.lock(in.OrgID)()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installBudget)
	defer cancel()
	defer o.xinst.keep(in.Digest)()
	image, from, err := o.catalogImage(ctx, in.Image, in.List)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	in.Image = image // a list's image is what is kept as the source
	row, m, n, err := o.prepareConnectorInstall(ctx, by, in)
	if err != nil {
		return ConnectorInstallView{}, fromList(err, from, image)
	}
	if m.Lifecycle != nil {
		run, err := o.queueConnectorInstallLifecycle(ctx, by, row, m)
		if err != nil {
			return ConnectorInstallView{}, err
		}
		return o.connectorLifecycleInstallView(ctx, run)
	}
	err = o.extconnTx(ctx, func(l *extconn.Leaf) error {
		var err error
		row, err = l.Create(ctx, row)
		if err != nil {
			return err
		}
		return l.SetGrants(ctx, row.ID, grantsOf(row.ID, m))
	})
	if err != nil {
		return ConnectorInstallView{}, stepFail(m.Label, "saving the install", err)
	}
	undo := func() {
		uctx := context.WithoutCancel(ctx)
		if b, ok, _ := o.tsBindingOf(uctx); ok && b.InstallID == row.ID {
			_ = o.dropTSBinding(uctx)
		}
		o.RemoveConnectorKind(connectorKindPrefix + row.ID)
		_ = o.RemoveConnectorRuntime(uctx, row.ID, n.ID)
		_ = o.extconn.Delete(uctx, row.ID)
		o.clearInstallProblems(uctx, row.ID)
	}
	fail := func(step string, err error) (ConnectorInstallView, error) {
		undo()
		return ConnectorInstallView{}, stepFail(m.Label, step, err)
	}
	if err := o.bindTailscale(ctx, row.ID, m); err != nil {
		return fail("binding it", err)
	}
	if err := o.EnsureConnector(ctx, row.ID); err != nil {
		return fail("starting it", err)
	}
	if err := o.waitHealthy(ctx, row.ID); err != nil {
		return fail("waiting for it to answer", err)
	}
	if err := o.addInstallKind(row, m); err != nil {
		return fail("adding its kind", err)
	}
	o.auditInstall(ctx, by, securitylog.ConnectorInstall, row,
		fmt.Sprintf("level=%s image=%s digest=%s node=%s", levelOf(in.OrgID), row.Image, in.Digest, n.Name))
	return o.installView(ctx, row), nil
}

func (o *Orchestrator) prepareConnectorInstall(ctx context.Context, by *Principal, in ConnectorInstallIn) (row store.ConnectorInstall, m *extmanifest.Manifest, n store.Node, err error) {
	pl, m, err := o.planConnectorImage(ctx, in.OrgID, "", in.Image, in.Digest, in.User, in.Password, in.SupportsLifecycle)
	if err != nil {
		return row, m, n, err
	}
	if err := approvedCovers(m, in.Approved); err != nil {
		return row, m, n, err
	}
	mem, cpu := cmpOr(in.MemoryMB, m.Run.MemoryMB), cmpOrF(in.CPU, m.Run.CPU)
	if err := checkInstallLimits(mem, cpu); err != nil {
		return row, m, n, err
	}
	if declaresTailscale(m) {
		def, err := o.DefaultIngress(ctx)
		if err != nil {
			return row, m, n, err
		}
		if in.NodeID != "" && in.NodeID != def {
			return row, m, n, errs.Refusedf("The Tailscale connector runs on the default ingress server, where the proxy is. Pick that server, or leave the server out.")
		}
		in.NodeID = def
	}
	n, err = o.nodeFor(ctx, in.OrgID, in.NodeID, cpu, mem)
	if err != nil {
		return row, m, n, err
	}
	if err := o.sameOnNode(ctx, n.ID, pl.Image, in.User, in.Password, m); err != nil {
		return row, m, n, err
	}
	actor := ""
	if by != nil {
		actor = by.User.ID
	}
	local, got, err := o.importInstall(ctx, in.OrgID, pl.Image, in.User, in.Password, actor)
	if err != nil {
		return row, m, n, stepFail(m.Label, "copying its image", err)
	}
	if got != in.Digest {
		return row, m, n, errs.Conflictf("The image no longer matches the one that was reviewed. Review the install again.")
	}

	row = store.ConnectorInstall{
		OrgID: in.OrgID, Name: m.Name, Label: m.Label, Image: local, Digest: in.Digest,
		Source: sourceOf(pl.Image, in.Digest, in.Source, in.Image), Manifest: m.Raw,
		NodeID: n.ID, Port: m.Run.Port, MemoryMB: mem, CPULimit: cpu,
	}
	return row, m, n, nil
}

func cmpOr(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

func cmpOrF(a, b float64) float64 {
	if a != 0 {
		return a
	}
	return b
}

// connectionsOf counts the connections of a kind at every level.
func (o *Orchestrator) connectionsOf(ctx context.Context, kind string) (int, error) {
	return o.store.Connectors.CountByKind(ctx, kind)
}

// changeOf is what moves from the running version to the new one.
func changeOf(in store.ConnectorInstall, old, m *extmanifest.Manifest) *ConnectorChange {
	c := &ConnectorChange{
		VersionTo: m.Version, PermissionsAdded: []ConnectorPermission{}, PermissionsRemoved: []ConnectorPermission{},
		HostsAdded: []ConnectorHost{}, HostsRemoved: []ConnectorHost{},
		MemoryTo: m.Run.MemoryMB, CPUTo: m.Run.CPU,
	}
	var oldPerms []ConnectorPermission
	var oldHosts []ConnectorHost
	if old != nil {
		c.VersionFrom, c.MemoryFrom, c.CPUFrom = old.Version, old.Run.MemoryMB, old.Run.CPU
		oldPerms, oldHosts = permissionsOf(old), hostsOf(old)
	} else {
		c.MemoryFrom, c.CPUFrom = in.MemoryMB, in.CPULimit
	}
	newPerms, newHosts := permissionsOf(m), hostsOf(m)
	hasP := func(l []ConnectorPermission, n string) bool {
		return slices.ContainsFunc(l, func(p ConnectorPermission) bool { return p.Name == n })
	}
	hasH := func(l []ConnectorHost, h string) bool {
		return slices.ContainsFunc(l, func(x ConnectorHost) bool { return x.Host == h })
	}
	for _, p := range newPerms {
		if !hasP(oldPerms, p.Name) {
			c.PermissionsAdded = append(c.PermissionsAdded, p)
		}
	}
	for _, p := range oldPerms {
		if !hasP(newPerms, p.Name) {
			c.PermissionsRemoved = append(c.PermissionsRemoved, p)
		}
	}
	for _, h := range newHosts {
		if !hasH(oldHosts, h.Host) {
			c.HostsAdded = append(c.HostsAdded, h)
		}
	}
	for _, h := range oldHosts {
		if !hasH(newHosts, h.Host) {
			c.HostsRemoved = append(c.HostsRemoved, h)
		}
	}
	c.LimitsChanged = c.MemoryFrom != c.MemoryTo || c.CPUFrom != c.CPUTo
	return c
}

func (o *Orchestrator) parseStored(in store.ConnectorInstall) (*extmanifest.Manifest, error) {
	return extmanifest.ParseWithLifecycle([]byte(in.Manifest), o.builtinKind)
}

// PlanConnectorUpdate reads the image an install would move to and answers
// with the review of it and what changes against the running version. Nothing
// is stored.
func (o *Orchestrator) PlanConnectorUpdate(ctx context.Context, by *Principal, org *string, id string, req ConnectorPlanIn) (ConnectorPlan, error) {
	in, err := o.installAuth(ctx, by, org, id)
	if err != nil {
		return ConnectorPlan{}, err
	}
	isLifecycle := extmanifest.DeclaresLifecycle([]byte(in.Manifest))
	if isLifecycle && !req.SupportsLifecycle {
		return ConnectorPlan{}, errs.Conflictf("This connector requires a lifecycle upgrade.")
	}
	if err := o.connectorServingAvailable(ctx, id, isLifecycle); err != nil {
		return ConnectorPlan{}, err
	}
	p, m, err := o.planConnectorImage(ctx, in.OrgID, in.ID, req.Image, "", req.User, req.Password, isLifecycle || req.SupportsLifecycle)
	if err != nil {
		return p, err
	}
	if m.Name != in.Name {
		return p, errs.Conflictf("That image is %s, not %s.", m.Label, in.Label)
	}
	old, _ := o.parseStored(in)
	if m.Lifecycle != nil {
		if !isLifecycle && (!declaresTailscale(m) || !o.IsTailscaleInstall(ctx, id)) {
			return p, errs.Conflictf("This legacy connector does not support migration to the lifecycle contract.")
		}
		if err := connectorLocalUpgrade(m); err != nil {
			return p, err
		}
		if old == nil || old.Version == "" || m.Version == "" || p.Digest == in.Digest {
			return p, errs.Conflictf("Choose a different reviewed image of this lifecycle connector.")
		}
		settings, err := o.store.Connectors.SettingsByKind(ctx, connectorKindPrefix+id)
		if err != nil {
			return p, err
		}
		p.SettingsRevision = connectorUpgradeRevision(in, settings)
	}
	p.InstallID, p.Change = in.ID, changeOf(in, old, m)
	p.Nodes, err = o.nodeOptions(ctx, in.OrgID, in.NodeID)
	return p, err
}

// UpdateConnectorInstall checks the reviewed target before replacing the
// current runtime. A lifecycle upgrade queues the transition from the reviewed
// settings revision. A legacy update waits for the target to become healthy.
// The bound Tailscale install is marked updating for the whole move, and is
// refused while it is joining, moving or being removed.
func (o *Orchestrator) UpdateConnectorInstall(ctx context.Context, by *Principal, org *string, id string, req ConnectorUpdateIn) (ConnectorInstallView, error) {
	if _, err := o.installAuth(ctx, by, org, id); err != nil {
		return ConnectorInstallView{}, err
	}
	b, bound, err := o.tsBoundTo(ctx, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if !bound || req.Digest == "" {
		return o.updateConnectorInstall(ctx, by, org, id, req)
	}
	if err := o.startTSUpdate(ctx, b); err != nil {
		return ConnectorInstallView{}, err
	}
	v, err := o.updateConnectorInstall(ctx, by, org, id, req)
	if err == nil && b.ConnectorID == "" {
		o.ts.release(id) // no connection, no device to wait for
	}
	o.endTSUpdate(id, err)
	return v, err
}

// updateConnectorInstall is UpdateConnectorInstall under the caller's update
// mark.
func (o *Orchestrator) updateConnectorInstall(ctx context.Context, by *Principal, org *string, id string, req ConnectorUpdateIn) (ConnectorInstallView, error) {
	in, err := o.installAuth(ctx, by, org, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if req.Digest == "" {
		return ConnectorInstallView{}, errs.Invalidf("digest", "Send the digest of the plan you reviewed.")
	}
	useLifecycle := extmanifest.DeclaresLifecycle([]byte(in.Manifest))
	if !useLifecycle && req.SupportsLifecycle && o.IsTailscaleInstall(ctx, id) {
		_, target, err := o.planConnectorImage(ctx, in.OrgID, id, req.Image, req.Digest, req.User, req.Password, true)
		if err != nil {
			return ConnectorInstallView{}, err
		}
		useLifecycle = target.Lifecycle != nil
	}
	if useLifecycle {
		if !req.SupportsLifecycle {
			return ConnectorInstallView{}, errs.Conflictf("This connector requires a lifecycle upgrade.")
		}
		run, err := o.startConnectorUpgradeLifecycle(ctx, by, org, id, req)
		if err != nil {
			return ConnectorInstallView{}, err
		}
		o.ts.release(id) // the queued run says Updating from here
		return o.connectorLifecycleInstallView(ctx, run)
	}
	defer o.xinst.lock(org)()
	if err := o.connectorLifecycleAvailable(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installBudget)
	defer cancel()
	if in, err = o.extconn.Get(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	}
	if extmanifest.DeclaresLifecycle([]byte(in.Manifest)) {
		return ConnectorInstallView{}, errs.Conflictf("This connector requires a lifecycle upgrade.")
	}
	defer o.xinst.keep(in.Digest)()
	pl, m, err := o.planOf(ctx, in.OrgID, in.ID, req.Image, req.Digest, req.User, req.Password)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if m.Name != in.Name {
		return ConnectorInstallView{}, errs.Conflictf("That image is %s, not %s.", m.Label, in.Label)
	}
	if req.Digest == in.Digest {
		return ConnectorInstallView{}, errs.Conflictf("%s already runs that version.", in.Label)
	}
	if err := approvedCovers(m, req.Approved); err != nil {
		return ConnectorInstallView{}, err
	}
	if err := o.sameOnNode(ctx, in.NodeID, pl.Image, req.User, req.Password, m); err != nil {
		return ConnectorInstallView{}, err
	}
	actor := ""
	if by != nil {
		actor = by.User.ID
	}
	local, got, err := o.importInstall(ctx, in.OrgID, pl.Image, req.User, req.Password, actor)
	if err != nil {
		return ConnectorInstallView{}, stepFail(in.Label, "copying the new image", err)
	}
	if got != req.Digest {
		return ConnectorInstallView{}, errs.Conflictf("The image no longer matches the one that was reviewed. Review the update again.")
	}

	old := in
	oldGrants, err := o.extconn.Grants(ctx, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	oldEntry, hadKind := o.kinds.Entry(connectorKindPrefix + id)
	oldSet := func() {
		if hadKind {
			_ = o.ReplaceConnectorKind(oldEntry.Kind, oldEntry.Owner)
		} else {
			o.RemoveConnectorKind(connectorKindPrefix + id)
		}
	}
	back := func(step string, cause error) (ConnectorInstallView, error) {
		uctx := context.WithoutCancel(ctx)
		gerr := o.extconnTx(uctx, func(l *extconn.Leaf) error {
			cur, err := l.Get(uctx, id)
			if err != nil {
				return err
			}
			cur.Label, cur.Image, cur.Digest, cur.Source, cur.Manifest, cur.Port = old.Label, old.Image, old.Digest, old.Source, old.Manifest, old.Port
			if _, err := l.Update(uctx, cur); err != nil {
				return err
			}
			return l.SetGrants(uctx, id, oldGrants)
		})
		oldSet()
		if gerr == nil {
			gerr = o.EnsureConnector(uctx, id)
		}
		if gerr == nil {
			wctx, cancel := context.WithTimeout(uctx, o.waitFor())
			gerr = o.waitHealthy(wctx, id)
			cancel()
		}
		msg := "the old version is running again"
		if gerr != nil {
			msg = "the old version could not be put back: " + oneLine(gerr.Error())
		}
		return ConnectorInstallView{}, errs.Conflictf("The update of %s stopped while %s: %s. %s.", in.Label, step, oneLine(cause.Error()), strings.ToUpper(msg[:1])+msg[1:])
	}

	row := in
	row.Label, row.Image, row.Digest, row.Manifest, row.Port = m.Label, local, req.Digest, m.Raw, m.Run.Port
	row.Source = sourceOf(pl.Image, req.Digest, req.Source, req.Image)
	// one transaction: the token first so the old container's calls fail from
	// the moment the new permissions exist, and a stop in between leaves nothing
	if err := o.saveVersion(ctx, row, grantsOf(id, m)); err != nil {
		return back("saving the new version", err)
	}
	cur, err := o.extconn.Get(ctx, id)
	if err != nil {
		return back("saving the new version", err)
	}
	nk, owner := o.installKind(cur, m)
	if hadKind {
		adapter.Carry(nk, oldEntry.Kind)
	}
	if err := o.ReplaceConnectorKind(nk, owner); err != nil {
		return back("adding its kind", err)
	}
	if err := o.EnsureConnector(ctx, id); err != nil {
		return back("starting it", err)
	}
	if err := o.waitHealthy(ctx, id); err != nil {
		return back("waiting for it to answer", err)
	}
	o.clearProblem(ctx, "alert.xconn."+id+".manifest")
	o.auditInstall(ctx, by, securitylog.ConnectorUpdate, cur, fmt.Sprintf("image=%s digest=%s from=%s", local, req.Digest, old.Digest))
	return o.installView(ctx, cur), nil
}

// extconnTx runs fn on the install leaf bound to one transaction.
func (o *Orchestrator) extconnTx(ctx context.Context, fn func(*extconn.Leaf) error) error {
	return o.store.Tx(ctx, func(tx store.Tx) error {
		return fn(extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV))
	})
}

// saveVersion writes an update's row, new token and permissions together.
func (o *Orchestrator) saveVersion(ctx context.Context, row store.ConnectorInstall, grants []store.ConnectorGrant) error {
	return o.extconnTx(ctx, func(l *extconn.Leaf) error {
		if _, err := l.Update(ctx, row); err != nil {
			return err
		}
		if _, err := l.NewToken(ctx, row.ID); err != nil {
			return err
		}
		return l.SetGrants(ctx, row.ID, grants)
	})
}

func (o *Orchestrator) waitFor() time.Duration {
	if o.xinst.wait > 0 {
		return o.xinst.wait
	}
	return installWait
}

// RemoveConnectorInstall stops and deletes an install. It is refused while any
// connection of its kind exists, at any level.
func (o *Orchestrator) RemoveConnectorInstall(ctx context.Context, by *Principal, org *string, id string) error {
	_, err := o.removeConnectorInstall(ctx, by, org, id, false, false)
	return err
}

// RemoveConnectorInstallForce is RemoveConnectorInstall for an admin who
// finishes without the Tailscale cleanup: its entries must be removed by hand.
func (o *Orchestrator) RemoveConnectorInstallForce(ctx context.Context, by *Principal, org *string, id string) error {
	_, err := o.removeConnectorInstall(ctx, by, org, id, true, false)
	return err
}

// removeConnectorInstall returns the note for what is left to do by hand.
// trusted skips the caller check: only for a caller that has passed its own
// (the server connector delete, whose route is connector.admin).
func (o *Orchestrator) removeConnectorInstall(ctx context.Context, by *Principal, org *string, id string, force, trusted bool) (note string, err error) {
	var in store.ConnectorInstall
	if trusted {
		in, err = o.extconn.Get(ctx, id)
	} else {
		in, err = o.installAuth(ctx, by, org, id)
	}
	if err != nil {
		return "", err
	}
	defer o.xinst.lock(org)()
	if err := o.connectorLifecycleAvailable(ctx, id); err != nil {
		return "", err
	}
	// a request cut half way would leave the kind gone and the install there
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installBudget)
	defer cancel()
	if extmanifest.DeclaresLifecycle([]byte(in.Manifest)) {
		return "", errs.Conflictf("This connector requires lifecycle removal.")
	}
	if marker, exists, err := o.store.Settings.Get(ctx, tsUninstallKey); err != nil {
		return "", err
	} else if exists && marker == id {
		return "", tsRemovalReviewRequired()
	}
	if binding, bound, err := o.tsBindingOf(ctx); err != nil {
		return "", err
	} else if bound && binding.InstallID == id {
		return "", tsRemovalReviewRequired()
	}
	if in, err = o.extconn.Get(ctx, id); err != nil {
		return "", err
	}
	// The connections are counted under the level lock, then the kind goes and
	// they are counted again: a connection saved in between finds its kind gone
	// (AddConnector) and undoes itself, or shows in the second count.
	n, err := o.connectionsOf(ctx, connectorKindPrefix+id)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return "", errs.Conflictf("Remove its %s first.", plural(n, "connection"))
	}
	entry, hadKind := o.kinds.Entry(connectorKindPrefix + id)
	o.RemoveConnectorKind(connectorKindPrefix + id)
	putBack := func() {
		if hadKind {
			_ = o.AddConnectorKind(entry.Kind, entry.Owner)
		}
	}
	if n, err = o.connectionsOf(ctx, connectorKindPrefix+id); err != nil {
		putBack()
		return "", err
	}
	if n > 0 {
		putBack()
		return "", errs.Conflictf("Remove its %s first.", plural(n, "connection"))
	}
	// a node that is offline or forgotten cannot be asked: the row goes, and
	// the stray sweep removes the container and network if the node returns
	asked, err := o.nodeAskable(ctx, in.NodeID)
	if err == nil && asked {
		err = o.RemoveConnectorRuntime(ctx, id, in.NodeID)
	}
	if err != nil {
		putBack()
		return "", stepFail(in.Label, "stopping it", err)
	}
	if err := o.extconn.Delete(ctx, id); err != nil {
		putBack()
		return "", err
	}
	if b, ok, _ := o.tsBindingOf(ctx); ok && b.InstallID == id { // no connection was left to clean up
		_ = o.dropTSBinding(ctx)
	}
	o.clearInstallProblems(ctx, id)
	o.refreshBlocked(ctx) // the "cannot be served" texts say why now, not "being removed"
	o.auditInstall(ctx, by, securitylog.ConnectorRemove, in, fmt.Sprintf("image=%s digest=%s", in.Image, in.Digest))
	return note, nil
}

// nodeAskable is false for a node that is forgotten or an offline worker.
func (o *Orchestrator) nodeAskable(ctx context.Context, nodeID string) (bool, error) {
	n, err := o.store.Nodes.Get(ctx, nodeID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n.Role != node.Worker || n.Status == node.StatusOnline, nil
}

// SetConnectorLimits sets an install's memory (MB) and CPU (cores), checked
// against its node. The container is recreated with them.
func (o *Orchestrator) SetConnectorLimits(ctx context.Context, by *Principal, org *string, id string, memMB int, cpu float64) (ConnectorInstallView, error) {
	if _, err := o.installAuth(ctx, by, org, id); err != nil {
		return ConnectorInstallView{}, err
	}
	return o.setConnectorLimits(ctx, by, org, id, memMB, cpu)
}

// setConnectorLimits is SetConnectorLimits once the caller is authorized.
func (o *Orchestrator) setConnectorLimits(ctx context.Context, by *Principal, org *string, id string, memMB int, cpu float64) (ConnectorInstallView, error) {
	if err := checkInstallLimits(memMB, cpu); err != nil {
		return ConnectorInstallView{}, err
	}
	defer o.xinst.lock(org)()
	if err := o.connectorLifecycleAvailable(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installBudget)
	defer cancel()
	in, err := o.extconn.Get(ctx, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	n, err := o.store.Nodes.Get(ctx, in.NodeID)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if err := o.checkLimits(ctx, n, cpu, memMB, "cpu", "memory"); err != nil {
		return ConnectorInstallView{}, err
	}
	old := in
	row := in
	row.MemoryMB, row.CPULimit = memMB, cpu
	if row, err = o.extconn.Update(ctx, row); err != nil {
		return ConnectorInstallView{}, err
	}
	if err := o.EnsureConnector(ctx, id); err != nil {
		uctx := context.WithoutCancel(ctx)
		_, _ = o.extconn.Update(uctx, old)
		_ = o.EnsureConnector(uctx, id)
		return ConnectorInstallView{}, stepFail(in.Label, "applying the limits", err)
	}
	o.auditInstall(ctx, by, securitylog.ConnectorLimits, row, fmt.Sprintf("image=%s digest=%s memory_mb=%d cpu=%g was memory_mb=%d cpu=%g", row.Image, row.Digest, memMB, cpu, old.MemoryMB, old.CPULimit))
	return o.installView(ctx, row), nil
}

// MoveConnector runs an install on another node: stop it there, start it
// here. Its storage box is in the database, so nothing is lost. If it does not
// get healthy on the new node it goes back.
func (o *Orchestrator) MoveConnector(ctx context.Context, by *Principal, org *string, id, nodeID string) (ConnectorInstallView, error) {
	if _, err := o.installAuth(ctx, by, org, id); err != nil {
		return ConnectorInstallView{}, err
	}
	return o.moveConnector(ctx, by, org, id, nodeID)
}

// moveConnector is MoveConnector once the caller is authorized.
func (o *Orchestrator) moveConnector(ctx context.Context, by *Principal, org *string, id, nodeID string) (ConnectorInstallView, error) {
	defer o.xinst.lock(org)()
	if err := o.connectorLifecycleAvailable(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installBudget)
	defer cancel()
	in, err := o.extconn.Get(ctx, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if nodeID == "" || nodeID == in.NodeID {
		return ConnectorInstallView{}, errs.Invalidf("node_id", "It already runs on that server.")
	}
	n, err := o.nodeFor(ctx, in.OrgID, nodeID, in.CPULimit, in.MemoryMB)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	// The manifest was read and compared for the controller's CPU type and the
	// node it runs on. The image of another CPU type may carry another one, and
	// the cluster registry cannot be read for it here: so not that.
	if arch := o.nodeArch(ctx, n.ID); arch != "" && arch != runtime.GOARCH && arch != o.nodeArch(ctx, in.NodeID) {
		return ConnectorInstallView{}, errs.Conflictf("%s was checked for another CPU type than that server's. Install it again there.", in.Label)
	}
	if b, bound, err := o.tsBoundTo(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	} else if bound {
		if b.State == tsRemoving { // read under the install lock: a removal that started meanwhile is not moved
			return ConnectorInstallView{}, errs.Conflictf("The Tailscale connection is being removed. It is not moved meanwhile.")
		}
		if def, err := o.DefaultIngress(ctx); err != nil {
			return ConnectorInstallView{}, err
		} else if n.ID != def {
			return ConnectorInstallView{}, errs.Conflictf("The Tailscale connector runs on the default ingress server, where the proxy is. It cannot move elsewhere; change the default ingress and it follows.")
		}
	}
	if _, bound, err := o.tsBoundTo(ctx, id); err == nil && bound && o.ts.start(&o.ts.mv, id) { // a move is a job: the panel pause waits for it
		defer o.ts.end(&o.ts.mv, id, "")
	}
	oldNode := in.NodeID
	row := in
	row.NodeID = n.ID
	// The Tailscale connector is one device identity: its old container is
	// stopped and confirmed gone, under the install's lock so the run loop
	// cannot start it again, before the row names the new node.
	unfence := func() {}
	if _, bound, err := o.tsBoundTo(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	} else if bound {
		if unfence, err = o.xconn.lockInstall(ctx, id); err != nil {
			return ConnectorInstallView{}, err
		}
		if err := o.fenceConnector(ctx, id, oldNode); err != nil {
			unfence()
			return ConnectorInstallView{}, err
		}
		o.ts.forget(id)
	}
	row, err = o.extconn.Update(ctx, row)
	unfence()
	if err != nil {
		return ConnectorInstallView{}, err
	}
	// the row now names the new node, so the proxy renders without the old
	// listener; the proxy then leaves the old network. A failure heals on the
	// next proxy push and never fails the move.
	tsBound := false
	if _, tsBound, err = o.tsBoundTo(ctx, id); err != nil {
		return ConnectorInstallView{}, err
	}
	if tsBound {
		if err := o.detachProxy(ctx, id, false); err != nil {
			slog.Warn("tailscale: proxy detach on move", "install", id, "err", err)
		}
	}
	attach := func() {
		if !tsBound {
			return
		}
		if err := o.attachProxyPrivate(ctx); err != nil {
			slog.Warn("tailscale: proxy attach on move", "install", id, "err", err)
		}
	}
	back := func(step string, cause error) (ConnectorInstallView, error) {
		uctx := context.WithoutCancel(ctx)
		row.NodeID = oldNode
		var gerr error
		if tsBound {
			// the node being left is fenced too: one identity never runs on both
			var unlock func()
			if unlock, gerr = o.xconn.lockInstall(uctx, id); gerr == nil {
				if gerr = o.fenceConnector(uctx, id, n.ID); gerr == nil {
					o.ts.forget(id)
					_, gerr = o.extconn.Update(uctx, row)
				}
				unlock()
			}
		} else {
			_, gerr = o.extconn.Update(uctx, row)
		}
		if gerr == nil {
			gerr = o.EnsureConnector(uctx, id)
		}
		msg := "It is back on its old server."
		if gerr != nil {
			msg = "It could not be put back on its old server: " + oneLine(gerr.Error()) + "."
		}
		if gerr == nil {
			attach()
		}
		return ConnectorInstallView{}, errs.Conflictf("The move of %s stopped while %s: %s. %s", in.Label, step, oneLine(cause.Error()), msg)
	}
	if err := o.EnsureConnector(ctx, id); err != nil {
		return back("starting it on "+n.Name, err)
	}
	if err := o.waitHealthy(ctx, id); err != nil {
		return back("waiting for it to answer on "+n.Name, err)
	}
	attach()
	o.auditInstall(ctx, by, securitylog.ConnectorMove, row, fmt.Sprintf("image=%s digest=%s from=%s to=%s", row.Image, row.Digest, oldNode, n.ID))
	cur, err := o.extconn.Get(ctx, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	return o.installView(ctx, cur), nil
}

// ConnectorInstalls lists the installs of a level (org nil = the server).
func (o *Orchestrator) ConnectorInstalls(ctx context.Context, by *Principal, org *string) ([]ConnectorInstallView, error) {
	if err := o.connAuth(by, org); err != nil {
		return nil, err
	}
	var rows []store.ConnectorInstall
	var err error
	if org == nil {
		rows, err = o.extconn.ListServer(ctx)
	} else {
		rows, err = o.extconn.ListByOrg(ctx, *org)
	}
	if err != nil {
		return nil, err
	}
	out := make([]ConnectorInstallView, 0, len(rows))
	for _, in := range rows {
		out = append(out, o.installView(ctx, in))
	}
	return out, nil
}

// ConnectorInstallOf is one install with its status.
func (o *Orchestrator) ConnectorInstallOf(ctx context.Context, by *Principal, org *string, id string) (ConnectorInstallView, error) {
	in, err := o.installAuth(ctx, by, org, id)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	return o.installView(ctx, in), nil
}

// installView is the row, its manifest in words, its grants, its container's
// state, its open warnings and how many connections use it. A part that
// cannot be read is left out, never an error: a card must still draw.
func (o *Orchestrator) installView(ctx context.Context, in store.ConnectorInstall) ConnectorInstallView {
	v := ConnectorInstallView{
		ID: in.ID, OrgID: in.OrgID, Level: levelOf(in.OrgID), Kind: connectorKindPrefix + in.ID,
		Name: in.Name, Label: in.Label, Image: in.Image, Digest: in.Digest, Source: in.Source, NodeID: in.NodeID,
		MemoryMB: in.MemoryMB, CPU: in.CPULimit, Port: in.Port, CreatedAt: in.CreatedAt,
		Jobs: []ConnectorJob{}, Permissions: []ConnectorPermission{}, Hosts: []ConnectorHost{}, Problems: []ConnectorProblem{},
	}
	b, bound, _ := o.tsBoundTo(ctx, in.ID)
	if m, err := o.parseStored(in); err == nil {
		v.ManifestOK, v.Hint, v.Version, v.LimitsNote = true, m.Hint, m.Version, m.Run.LimitsNote
		v.Contract = m.Contract
		v.Jobs, v.Hosts, v.StackrProxy = jobsOf(m), hostsOf(m), hasStackrProxy(m)
		// in Headscale mode the connector reaches the person's Headscale
		if bound {
			if h := o.tsControlHost(ctx, b); h != "" {
				v.Hosts = append(v.Hosts, ConnectorHost{Host: h, Reason: "To join and talk to your Headscale."})
			}
		}
	}
	v.Catalog = o.catalogMatch(ctx, in, v.Version, bound)
	if gs, err := o.extconn.Grants(ctx, in.ID); err == nil {
		for _, g := range gs {
			if g.Permission == connectorRemovalAccountApproval {
				v.Permissions = append(v.Permissions, connectorRemovalAccountPermission())
				continue
			}
			if name, ok := strings.CutPrefix(g.Permission, "lifecycle."); ok {
				if stage, ok := strings.CutSuffix(name, ".public_internet"); ok {
					v.Permissions = append(v.Permissions, connectorPublicPermission(stage))
					continue
				}
			}
			p, _ := extmanifest.PermissionByName(g.Permission)
			v.Permissions = append(v.Permissions, ConnectorPermission{Name: g.Permission, Words: p.Words, Reason: g.Reason, Dangerous: p.Dangerous, ServerOnly: p.ServerOnly})
		}
	}
	if n, err := o.store.Nodes.Get(ctx, in.NodeID); err == nil {
		v.NodeName = n.Name
	}
	canInspect := true
	if v.Contract == extmanifest.LifecycleContract {
		run, err := o.connectorLifecycle.Latest(ctx, in.ID)
		switch {
		case err == nil:
			if run.FinishedAt == nil {
				lifecycle := o.connectorLifecycleView(ctx, run)
				v.Lifecycle, v.Status = &lifecycle, lifecycle.StatusText
			} else {
				v.LastLifecycle = connectorLifecycleOutcome(run)
			}
		case !errors.Is(err, errs.ErrNotFound):
			canInspect = false
		}
	}
	if v.Lifecycle == nil && canInspect {
		v.Running, v.Status, v.Since, v.Restarts = o.installState(ctx, in)
	}
	if rows, err := o.store.Settings.ListPrefix(ctx, "problem.xconn."+in.ID+"."); err == nil {
		for k, val := range rows {
			var r problemRow
			if json.Unmarshal([]byte(val), &r) != nil {
				continue
			}
			v.Problems = append(v.Problems, ConnectorProblem{
				Name: strings.TrimPrefix(k, "problem.xconn."+in.ID+"."), Severity: r.Severity, Message: r.Message, Since: r.Since,
			})
		}
		slices.SortFunc(v.Problems, func(a, b ConnectorProblem) int { return strings.Compare(a.Name, b.Name) })
	}
	v.Connections, _ = o.connectionsOf(ctx, v.Kind)
	return v
}

func (o *Orchestrator) connectorLifecycleInstallView(ctx context.Context, run store.ConnectorLifecycleRun) (ConnectorInstallView, error) {
	in, err := o.extconn.Get(ctx, run.InstallID)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	return o.installView(ctx, in), nil
}

// installState is whether the container runs, in a few words, and since when.
func (o *Orchestrator) installState(ctx context.Context, in store.ConnectorInstall) (bool, string, *time.Time, int) {
	if err := o.nodeUp(ctx, in.NodeID); err != nil {
		return false, "Its node is offline.", nil, 0
	}
	cs, err := o.connectorContainers(ctx, in.ID, in.NodeID)
	if err != nil {
		return false, "Its state is not known.", nil, 0
	}
	if len(cs) == 0 {
		return false, "Not running.", nil, 0
	}
	d, err := o.docker.Inspect(WithNode(ctx, in.NodeID), cs[0].ID)
	if err != nil {
		return false, "Its state is not known.", nil, 0
	}
	if !d.Running {
		return false, "Not running.", nil, 0
	}
	if t, err := time.Parse(time.RFC3339Nano, d.Started); err == nil {
		return true, "Running.", &t, d.RestartCount
	}
	return true, "Running.", nil, d.RestartCount
}
