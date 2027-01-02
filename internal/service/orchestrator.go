package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FyrmForge/hamr/pkg/auth"
	"github.com/FyrmForge/hamr/pkg/db/sqlite"
	"github.com/FyrmForge/hamr/pkg/email"
	"github.com/jmoiron/sqlx"

	appdb "github.com/FyrmForge/stackr/internal/db"
	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/paneldb"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/all"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/fakehost"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/container"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/graph"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/imagewatch"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	frun "github.com/FyrmForge/stackr/internal/service/internal/flow/run"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/schedule"
	ftraffic "github.com/FyrmForge/stackr/internal/service/internal/flow/traffic"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/upgrade"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/canvas"
	lcatalog "github.com/FyrmForge/stackr/internal/service/internal/leaf/catalog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/credential"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/cutover"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/disk"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/jobpause"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operator"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/orgplan"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/outbound"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/panel"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/route"
	lrun "github.com/FyrmForge/stackr/internal/service/internal/leaf/run"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	ltraffic "github.com/FyrmForge/stackr/internal/service/internal/leaf/traffic"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/metrics"
	"github.com/FyrmForge/stackr/internal/service/internal/proxy"
	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/wgapply"
	"github.com/FyrmForge/stackr/internal/worker"
)

// ProxyAdmin is where `stackrd proxy` serves Caddy's admin API, and the
// admin listener every pushed config carries (without it Caddy falls back to
// its own localhost and stackrd loses the proxy).
const ProxyAdmin = installspec.ProxyAdminListen

// ProxyContainer is the proxy's container name on the box.
const ProxyContainer = "stackr-proxy"

// Config is everything service.New needs to build the service tree.
type Config struct {
	DataDir    string // job logs, clones, backups and other state live under it
	DBPath     string // "" = <DataDir>/db/stackr.db
	SecretsKey string // 64 hex chars; required, never generated here
	// KeyFromEnv is true when SecretsKey came from STACKR_MASTER_KEY: the
	// panel cannot rotate a key it does not own.
	KeyFromEnv bool
	// Restart ends the process so the supervisor starts it again; a
	// master key rotation takes effect on that boot. nil = nothing restarts.
	Restart func()

	// Boot values for knobs the settings catalogue also holds: 0 = the
	// catalogue default; a settings row, once written, wins (DECIDE 15).
	Workers             int
	ImageWatchInterval  time.Duration
	OrphanRetentionDays int
	// The installer's answers (env on the panel container), same rule.
	PanelDomain    string
	RootDomain     string // tiles get names under it; seeds the instance domain resource
	ACMEEmail      string
	TrustedProxies string // CIDRs Caddy trusts X-Forwarded-For from

	// From <DataDir>/dev.env, all "" in production: a private ACME CA's
	// directory URL and its root PEM as a path inside the proxy container.
	ACMECA, ACMECARoot string
	// KindOptions are per connector kind dev endpoints, by kind name then
	// option name.
	KindOptions map[string]map[string]string
	// DevConnector is developer mode, from dev.env only: a connector the
	// developer runs by hand, registered as a server level kind.
	DevConnector DevConnector
	// GitHubAvatars is the fake GitHub's avatar host (img-src).
	GitHubAvatars string
	// MailTransport, when set (EMAIL_MOCK), sends the panel's mail instead of
	// the SMTP connector's server; the connector still gates it.
	MailTransport email.Sender

	CookieSecure bool
	CookieDomain string

	Version       string // the running build: a release tag, or "dev"
	BaseURL       string // the panel's public URL (provider callbacks)
	InstallID     string // names the panel archives
	TLSOff        bool   // STACKR_TLS=off: plain HTTP only
	PanelUpstream string // the panel's dial address for its own route; "" = stackr:8080
	ProxyAdmin    string // Caddy's admin API as the panel reaches it; "" = http://stackr-proxy:2019

	// TailscaleImage overrides the image "install Tailscale" uses (dev
	// only); "" takes it from the built-in connector list.
	TailscaleImage string

	// CatalogURL is the built-in connector list's address; "" is never read,
	// and the copy built in serves.
	CatalogURL string

	// TailscaleAPI is the Tailscale API the panel's own calls go to (the
	// panel pause); "" is Tailscale's. Set from dev.env only, never from the UI.
	TailscaleAPI string

	// PanelSpec is the panel's container spec for an image, the installer's
	// one spec; nil refuses self-upgrade.
	PanelSpec func(image string) ContainerSpec
	// ProxySpec is stackr-proxy's spec for an image, the same installer
	// spec; an upgrade recreates a stale proxy from it.
	ProxySpec func(image string) ContainerSpec
	// Conntrack is the host conntrack table the traffic sample reads;
	// "" = /proc/net/nf_conntrack (the panel is host-network).
	Conntrack string
	// PanelBind is the address the host-network panel listens on (the
	// installer's HOST: docker0's gateway); the filter rules let only Caddy
	// reach it. "" = no panel rule.
	PanelBind string
	// PanelPort is the port the panel really listens on (its PORT).
	PanelPort int
	// FakeHost runs on a simulated Docker, VIP table and conntrack whose
	// state lives in this directory (STACKR_FAKE_HOST, local development
	// only). It forces TLSOff: the local proxy never asks for certificates.
	FakeHost string
	// MeshWG and MeshRunner put the controller's own node in the mesh: the
	// kernel wg applier and the command runner of a real host. Nil MeshWG
	// (a fake host, a test) leaves the controller out; it then runs no mesh.
	MeshWG     wgapply.Applier
	MeshRunner worker.Runner
	// MeshWGPort is the controller's mesh UDP port (STACKR_MESH_WG_PORT,
	// the installer's --wg-port); 0 = mesh.DefaultPort.
	MeshWGPort int
	// ControllerName names the controller's node row when it is first made
	// (STACKR_NODE_NAME); empty is "controller". A row that exists keeps its name.
	ControllerName string
	// RegistryImports sends every outside image a deploy runs through the
	// cluster registry (imports.go). Off for a fake host and for tests with no
	// registry behind them.
	RegistryImports bool
	// ProbeDests makes a backup destination pass a test write before it is
	// saved. Off for tests with no bucket behind them.
	ProbeDests bool
	// HostRoot is where the panel container sees the host's /proc and
	// /sys/fs/cgroup (STACKR_HOST_ROOT; "" = this process's own).
	HostRoot string
	// SelfMountinfo is the panel's own mount table ("" = /proc/self/mountinfo).
	SelfMountinfo string
	// Metrics is the metrics store; nil = in memory.
	Metrics metrics.Store
	// AddressEvery is how often the address watch runs; 0 = 5 minutes. A
	// non zero value also starts it on a fake host (the dev playground).
	AddressEvery time.Duration
	// AddressLookup replaces the two outside lookup URLs of the controller's
	// lookup (the dev playground); "" = the real endpoint.
	AddressLookup [2]string
}

// Option changes how New builds the tree; tests use it.
type Option func(*options)

type options struct {
	docker Docker
	vip    tile.VIP
	push   func(context.Context, json.RawMessage) error
	// caddyMetrics reads the controller's Caddy /metrics; nil with WithProxy.
	caddyMetrics func(context.Context) ([]byte, error)
	build        BuildFunc
	gitEnv       []string
	dnsOpen      func(kind string, c DNSCreds) (DNSProvider, error)
	kinds        []connectors.Kind
	ifaces       func() []worker.Iface
	registryBase string
	panelSeam    panelSeams
	addrSeam     addressSeams
	dnsHold      bool      // tests: the records syncs wait from the start (HoldDNSKicks)
	diskHost     disk.Host // nil = the helper runner (diskhost.go)
	settingsWrap func(store.SettingStore) store.SettingStore
	setup        func(*Orchestrator) // tests: runs once every field exists, before any loop or boot step
	// tests: skip the real-host boot steps (registry, publish) although a
	// local worker is set, and leave the stackr publish open.
	noHostBoot, holdPublished bool
	domainInline              bool
}

// DNSProvider is one DNS account (the DNS capability): what WithDNS fakes.
// DNSCreds is a connection's settings as the fake sees them.
type (
	DNSProvider = dnscap.Provider
	DNSZone     = dnscap.Zone
	DNSCreds    = map[string]string
)

// WithDNS replaces every DNS kind's provider calls with a fake in tests;
// the kind's own setup checks still run.
func WithDNS(open func(kind string, c DNSCreds) (DNSProvider, error)) Option {
	return func(o *options) { o.dnsOpen = open }
}

// WithHostInterfaces replaces the read of this host's network interfaces,
// so a test's fake controller never reports the machine it runs on.
func WithHostInterfaces(f func() []worker.Iface) Option {
	return func(o *options) { o.ifaces = f }
}

// WithKinds registers connector kinds besides the built-in ones (a test's
// fake kind).
func WithKinds(ks ...connectors.Kind) Option {
	return func(o *options) { o.kinds = append(o.kinds, ks...) }
}

// BuildFunc builds one git tile at a commit and returns the image row id.
type BuildFunc func(ctx context.Context, st Stack, t Tile, commit string, log io.Writer) (string, error)

// WithBuild replaces the clone-and-build of git tiles, so a push lands a
// release without a provider or a daemon.
func WithBuild(f BuildFunc) Option {
	return func(o *options) { o.build = f }
}

// WithGit clones with env instead of a connection's clone access: no
// connector lookup. Tests point a host at local bare repos with it
// (servicetest.Git).
func WithGit(env ...string) Option {
	return func(o *options) { o.gitEnv = env }
}

// WithRegistry points the registry leaf at a registry on base over TCP, so a
// test needs no registry socket.
func WithRegistry(base string) Option {
	return func(o *options) { o.registryBase = base }
}

// WithDocker replaces the daemon client, with the fake in tests.
func WithDocker(d Docker) Option {
	return func(o *options) { o.docker = d }
}

// WithSettingsStore wraps the settings leaf's store, so a test can make a read
// fail without swapping a field on a running Orchestrator.
func WithSettingsStore(w func(store.SettingStore) store.SettingStore) Option {
	return func(o *options) { o.settingsWrap = w }
}

// WithVIP replaces the iptables VIP table (it needs root and a netns).
func WithVIP(v tile.VIP) Option {
	return func(o *options) { o.vip = v }
}

// WithInlineDomainApply makes a domain add or remove wait for its proxy push
// (tests that read the result right after the call); off, the push is detached.
func WithInlineDomainApply(on bool) Option {
	return func(o *options) { o.domainInline = on }
}

// WithProxy replaces the push to Caddy's admin API.
func WithProxy(push func(context.Context, json.RawMessage) error) Option {
	return func(o *options) { o.push = push }
}

// Orchestrator is the single door into the service tree: the only thing
// main, the API and the web handlers see. One method per user-facing verb.
type Orchestrator struct {
	cfg                Config
	panelIngressToken  string
	panelPreflightPath string
	// ingressMu is "ingress changes one at a time": every road that can
	// change which hosts are public holds it from its guard to its commit
	// (lockIngress), so two admins cannot each pass the guard and together
	// open a private host.
	ingressMu sync.Mutex
	// afterGuard is called when a guard let a change through; only tests set it.
	afterGuard atomic.Pointer[func()]
	// afterCompare runs after a file apply compared its plan, before its first step; only tests set it.
	afterCompare atomic.Pointer[func()]
	// pgFns replaces the recipe engine's functions; only tests set it.
	pgFns *pgRecipeFns
	// recMu guards the recovery key's public half and generation, which a
	// rotation changes while backups read them (backup.go).
	recMu  sync.Mutex
	recPub string
	recGen int
	// inviteMails are the times of each org's recent invite mails (inviteMailOK).
	inviteMu    sync.Mutex
	inviteMails map[string][]time.Time
	// recoverSeen are the nonces of recent recovery calls (RecoverNode).
	recoverSeen recoverNonces
	// passwords is the limit on every password prompt (password.go).
	passwords pwTries
	// shells are the node shell tickets in memory (nodeshell_ticket.go).
	shells shellTickets
	// shellLive are the node shells this panel holds open (nodeshell.go).
	shellLive shellSet
	// restartPending are the tiles a redeploy-later param save reaches (paramview.go).
	restartPending sync.Map
	db             *sqlx.DB
	store          *store.Store
	sessions       *auth.SessionManager
	docker         Docker
	vip            tile.VIP    // the boot rebuild reads it (vipboot.go)
	dnsKick        *coalesce   // the records sync after a proxy push (dnssync.go)
	dnsOptsDue     atomic.Bool // the next records sync also reads record options back (the daily chores set it)
	dnsSync        dnsState
	dnsBanner      sync.Mutex // one refreshDNSProblem at a time

	// the open streams' re-check, on its own read only connection
	// (accesschange.go)
	reads        *Orchestrator
	readDB       *sqlx.DB
	readSessions store.SessionStore
	access       accessSignals

	users       *user.Leaf
	orgs        *org.Leaf
	orgPlans    *orgplan.Leaf
	serverPlans *orgplan.Server
	stacks      *stack.Leaf
	envs        *environment.Leaf
	tiers       *tier.Leaf
	cutovers    *cutover.Leaf
	tiles       *tile.Leaf
	images      *image.Leaf
	params      *params.Leaf
	volumes     *volume.Leaf
	diskLeaf    *disk.Leaf    // node_disks and disk_folders (disk.go)
	dh          *diskHost     // the helper runner, the default disk.Host
	diskSize    diskSizes     // the usage cache (diskfacts.go)
	ctlFacts    ctlFactsCache // the controller's built facts (nodelive.go)
	factsCache  sync.Map      // node id -> cachedFacts, a worker's last facts answer (cluster.go)
	probeCache  sync.Map      // vantage+url -> cachedProbe, who answered a port-forward probe (cluster.go)
	// diskNodeOf finds a node's worker for a registry push; tests swap it.
	diskNodeOf func(store.Node) (MeshNode, bool)
	domains    *domain.Leaf
	domainres  *domainres.Leaf
	routes     *route.Leaf
	hostgrant  *hostgrant.Leaf
	creds      *credential.Leaf
	regs       *registry.Leaf
	conns      *connector.Leaf
	extconn    *extconn.Leaf
	catalogs   *lcatalog.Leaf
	cat        catalogState
	extapi     *connAPI
	extapiOnce sync.Once

	connectorLifecycle *connectorlifecycle.Leaf
	operators          *operator.Leaf

	// The state of running the installed connectors' containers, and the
	// block allocator (one instance: it remembers what it handed out).
	xconn    xconnRun
	xinst    xinstall
	ts       tsRuntime // the Tailscale connector's reported status and its disconnect
	nodePool *node.Leaf

	dns      *dnscap.Leaf
	kinds    *connectors.Registry // registered connector kinds (connectors/all)
	dnsOpen  func(kind string, c DNSCreds) (DNSProvider, error)
	operated *operated.Leaf
	members  *opmember.Leaf
	releases *release.Leaf
	jobRows  *job.Leaf
	backups  *backup.Leaf
	settings *settings.Leaf
	runs     *lrun.Leaf
	traffic  *ltraffic.Leaf
	canvas   *canvas.Leaf

	problemMu sync.Mutex // every read-modify-write of a problem.<key> row
	retryMu   sync.Mutex // one backup retry pass at a time

	snapMu sync.Mutex // ProblemsSnapshot: held while it computes
	snapAt time.Time
	snap   []Problem

	deploy    *deploy.Flow
	engines   *mflow.Flow
	promote   *promote.Flow
	backup    *fbackup.Flow
	container *container.Flow
	watch     *imagewatch.Flow
	upgrade   *upgrade.Flow
	run       *frun.Flow
	sample    *ftraffic.Flow
	graph     *graph.Flow
	jobs      *jobs.Runner
	sched     *schedule.Runner
	sync      *domain.Syncer
	refused   refusedRows // rows Caddy would not load (proxyrefuse.go)

	hostIfaces      func() []worker.Iface // this host's interfaces (WithHostInterfaces)
	domApply        domainApply           // which domains wait on a proxy push (domainapply.go)
	gitEnv          []string              // WithGit: clone env that replaces the connector's
	trustedSeen     atomic.Value          // the trusted list the proxy config was last built with
	vipBudget       atomic.Int64          // time.Duration, tests only: vipBase's budget, a minute when zero
	proxyStarted    atomic.Value          // the proxy container's last seen start time
	upgradeChecking atomic.Bool           // an update check runs (autoUpgradeCheck)
	upgradeCheckMu  sync.Mutex            // CheckUpgrade runs one at a time
	upgradeTried    atomic.Int64          // unix nanos of the last check that stored no answer (0 none)
	upgrading       atomic.Bool           // an upgrade helper runs on the controller (UpgradeHeld)
	upgradeStep     atomic.Int32          // the running upgrade's step (UpgradePull..), 0 = none
	vipAsync        sync.WaitGroup        // rerouteVIPsAsync runs in flight; tests wait on it
	waitCounts      waitCountCache        // per user: the shell badge's count, a few seconds old
	trustAsync      asyncGroup            // detached rollover / controller cert steps (detach); Close waits
	vipLocks        sync.Map              // node ID -> *sync.Mutex: one VIP rebuild per node at a time
	earlyAdopted    sync.Map              // node ID -> true: its running containers' early rules were re-declared after this start
	moveAllLocks    sync.Map              // node ID -> *sync.Mutex: one Move all batch per node at a time
	closedApplied   sync.Map              // node ID -> []netip.Prefix: the closed ranges its last applied rules drop
	earlyMu         sync.Mutex            // guards earlyIPs
	earlyIPs        map[string]earlyEnt   // container id -> address holding early lan rules

	inUseErr  atomic.Pointer[func() error] // tests only: makes ingressesInUse fail
	buildErr  atomic.Pointer[func() error] // tests only: makes proxyConfigs fail late
	fwdw      fwdWatcher                   // the forward auth watch (fwdwatch.go)
	panelSeam atomic.Pointer[panelSeams]   // the outside world, for tests (panelname.go)
	addr      addrState                    // the address watch (address.go)
	// downSince is when each instance's primary was first seen down (the
	// primary-down problem waits for it to last); lease and leasePush: lease.go.
	downSince sync.Map
	// failCrashAfter makes a failover stop after that step, as a dying panel
	// would (tests).
	failCrashAfter atomic.Value // string
	certRecheck    atomic.Bool  // a failing-cert recheck runs
	certBooted     atomic.Bool  // the boot-time cert probe was queued
	certStates     sync.Map     // node id + "\x00" + host -> CertState; memory only, the next check refills it
	acmeMade       sync.Map     // acmeKey -> struct{}: challenge records a worker appended and has not deleted; memory only
	panelRecheck   atomic.Bool  // a panel-name recheck runs
	panelGen       atomic.Int64 // bumped when the panel record rows change; a check that saw it move judges nothing
	panelMu        dnscap.Gate  // a panel record write (reconcileDNS) and a check's verdict never overlap
	panelCheckMu   sync.Mutex   // panel checks run one at a time
	panelDueAt     atomic.Int64 // unix nanos: a sync wrote the panel record, the tick rechecks once from then on (0 none)
	wildcard       sync.Map     // panel host -> wildHit (panelname.go)
	// tickAttemptFor overrides tickAttempt (tests).
	tickAttemptFor atomic.Int64   // time.Duration
	netWatch       sync.Map       // member id -> true: a watchNetwork poll runs
	netPollEvery   atomic.Int64   // time.Duration, tests only: watchNetwork's interval
	netPollFor     atomic.Int64   // time.Duration, tests only: watchNetwork's bound
	netWatching    sync.WaitGroup // watchNetwork polls in flight; tests wait on it
	// recoverSyncFor overrides recoverSyncWait (tests).
	recoverSyncFor atomic.Int64 // time.Duration
	leasePush      func(ctx context.Context, nodeID string, l worker.Lease) error
	syncCtls       sync.Map      // instance id -> *syncCtl (pgsync.go)
	behindSince    sync.Map      // standby member id -> when its probes stopped streaming
	probeRuns      sync.Map      // standby member id -> consecutive streaming (+) or not (-) probes
	proof          proofSeams    // the check of a zone an org's connector serves (dnsproof.go)
	proofFailed    sync.Map      // "<connection id> <zone>" and "<connection id>" -> when a proof last failed
	managing       sync.Map      // "<connection id> <zone>" of a running manage; gone when it ends
	proving        sync.Map      // "<connection id>" of a running proof; gone when it ends
	repoLocks      sync.Map      // clone dir, "settings", "dns row <id>" (rowLock) -> *sync.Mutex; never freed
	sharesWanted   atomic.Bool   // reconcileShares ran before the job runner existed (boot only)
	alertMem       *alertState   // the alert tick's memory (alerts.go)
	platforms      platformCache // each node's CPU type (imports.go)
	cli            cliCodes

	cluster   *clusterPKI   // the CA, the controller cert, the worker clients (nodeclients.go)
	stopNodes chan struct{} // ends watchNodeClients
	// alerts is the alert queue (alerts.go); alertsDone waits for its
	// delivery goroutine.
	alerts     chan Alert
	alertHold  alertHold      // alerts to send again (alerthold.go)
	loops      sync.WaitGroup // mesh and node loops (track); Close waits
	alertsDone sync.WaitGroup
	// helperReady puts the mesh's helper image in the cluster registry
	// (rsyncSteps); tests swap it.
	helperReady func(context.Context) error
	mesh        *meshSvc // the node mesh and exits (mesh.go, multinode.go)
	stopMesh    context.CancelFunc
	runMesh     func() // starts the mesh loop once New has built every leaf
	meshCtx     context.Context
	// stackrPublished closes once the boot publish put the running stackr
	// image in the cluster registry (or gave up): an ingress worker's proxy
	// pull waits on it after an upgrade (systemimages.go).
	stackrPublished chan struct{}
	stackrOnce      sync.Once
	// systemPublished closes once the boot publish is over, every system
	// image tried (or given up): a deploy's pause pull waits on it.
	systemPublished chan struct{}
	systemOnce      sync.Once
	metrics         metricsState
	observe         observeState                          // stackr-observe, metrics history (observe.go)
	logship         logShip                               // container, access and run logs to the log store (logship.go)
	caddyMetrics    func(context.Context) ([]byte, error) // the controller's Caddy /metrics, nil in tests
	localWorker     *worker.Server                        // the controller's own node in the mesh, nil on a fake host
	rotation        rotation                              // mesh key rotation (rotate.go)
	stopOnce        sync.Once
}

// onBuild is a test hook: every constructor New calls reports its name here,
// so a test can assert each runs once (B0).
var onBuild = func(string) {}

func build[T any](name string, f func() T) T {
	onBuild(name)
	return f()
}

// New builds the orchestrator and everything below it, once.
func New(cfg Config, opts ...Option) (*Orchestrator, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	// Before the data dir, the DB and any goroutine: a bad GitHub URL or CA
	// then leaves nothing to close.
	kopts := cfg.KindOptions
	if cfg.MailTransport != nil {
		kopts = maps.Clone(kopts)
		if kopts == nil {
			kopts = map[string]map[string]string{}
		}
		kopts["smtp"] = map[string]string{"offline": "true"}
	}
	builtin, err := all.Kinds(kopts)
	if err != nil {
		return nil, err
	}
	box, err := secrets.New(cfg.SecretsKey)
	if err != nil {
		return nil, err
	}
	if cfg.DataDir == "" {
		return nil, errors.New("service: DataDir is required")
	}
	// A relative path is a volume name to Docker when it lands in a bind.
	abs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	cfg.DataDir = abs
	if cfg.Metrics == nil {
		cfg.Metrics = &metrics.Memory{}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, err
	}
	cfg.DBPath = DBPathOr(cfg.DataDir, cfg.DBPath)
	if err := paneldb.Check(cfg.DataDir, cfg.DBPath); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o700); err != nil {
		return nil, err
	}
	if cfg.PanelUpstream == "" {
		// ponytail: the installer (step 5) gives the panel this network alias,
		// so the route survives the upgrade's stackr-<version> rename.
		cfg.PanelUpstream = "stackr:8080"
	}
	injected := o.docker != nil // WithDocker: a test rig, not the fake host's own simulation
	if cfg.FakeHost != "" {
		fh, err := fakehost.New(cfg.FakeHost)
		if err != nil {
			return nil, err
		}
		if o.docker == nil {
			o.docker = fh
		}
		if o.vip == nil {
			o.vip = fakehost.VIP{}
		}
		if cfg.Conntrack == "" {
			if cfg.Conntrack, err = fh.Conntrack(); err != nil {
				return nil, err
			}
		}
		cfg.TLSOff = true
		slog.Warn("fake host: Docker, VIP and conntrack are simulated; local development only", "dir", cfg.FakeHost)
	}
	if cfg.Conntrack == "" {
		cfg.Conntrack = ftraffic.DefaultPath
	}
	recPub, recGen, err := ensureRecoveryKey(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("recovery key: %w", err)
	}
	// The migrations take no context, so the boot's budget starts after them:
	// on a slow disk they could spend it all and fail the boot, migrated, on
	// its first query.
	db, err := openDB(context.Background(), cfg.DBPath)
	if err != nil {
		return nil, err
	}
	if err := paneldb.Seeded(cfg.DataDir); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Boot budget rule: a deadline is wall clock, so no fatal local step (the
	// database ones) may share one with a remote or Docker call. Those get a
	// bounded context of their own (bootRemote), and the boot context is made
	// again after them.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if o.docker == nil {
		c, err := docker.New()
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		o.docker = c
	}
	var orch *Orchestrator // set below; the boot-rules hook runs after it
	if o.vip == nil {
		t := vip.New()
		t.Flush = func(_ context.Context, cuts []worker.Cut) error { return worker.CutConntrack(cuts) }
		exitsAfterRestore(t, func(ctx context.Context) error {
			if orch == nil || orch.localWorker == nil {
				return nil
			}
			return orch.localWorker.Reassert(ctx)
		})
		if cfg.HostRoot != "" { // a real host: the boot unit restores these before Docker
			t.Save = func(full string) error {
				err := worker.SaveChains(filepath.Join(cfg.DataDir, "keys"), full)
				if orch != nil {
					return orch.saveBootRules(err)
				}
				return err
			}
		}
		o.vip = t
	}
	if o.push == nil {
		admin := cfg.ProxyAdmin
		if admin == "" {
			admin = "http://" + ProxyContainer + ":2019"
		}
		pc := proxy.New(admin)
		o.push, o.caddyMetrics = pc.Push, pc.Metrics
	}
	d := o.docker

	st := build("store", func() *store.Store { return store.New(db, box) })
	if err := st.Sweep(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sealing values to their place: %w", err)
	}
	if err := ensureCanary(ctx, st); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := prepareConnectorKV(ctx, st, cfg.DataDir); err != nil {
		_ = db.Close()
		return nil, err
	}
	nodes := build("leaf/node", func() *node.Leaf { return node.New(st.Nodes) })
	// The controller row is made once; "the head" is that row, never this process.
	ctl, created, err := nodes.Bootstrap(ctx, cfg.ControllerName)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("controller node: %w", err)
	}
	// a database migrated before the controller row existed: default stands on it
	if err := adoptDefault(ctx, st, ctl.ID); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("controller node: default placement: %w", err)
	}
	// envs from before nodes existed run on the controller
	if n, err := st.Environments.AdoptUnplaced(ctx, ctl.ID); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("controller node: adopt envs: %w", err)
	} else if n > 0 {
		slog.Info("nodes: envs placed on the controller", "count", n)
	}
	// Once, and before the first mesh plan, so the upgrade changes nobody's
	// internet.
	if err := upgradeExits(ctx, st); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("exit settings upgrade: %w", err)
	}
	if created {
		if err := st.Tx(ctx, func(tx store.Tx) error {
			return audit(tx).Append(ctx, securitylog.Event{
				Action: securitylog.NodeBootstrap, TargetKind: "node", TargetID: ctl.ID,
			})
		}); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("controller node: %w", err)
		}
	}
	cl, err := bootCluster(ctx, st, cfg.DataDir)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, routed := d.(*DockerRouter); !routed { // WithDocker may bring its own router
		d = NewRouter(map[string]Docker{ctl.ID: d})
	}
	o.vip = newNodeVIPs(map[string]tile.VIP{ctl.ID: o.vip})
	if o.ifaces == nil {
		o.ifaces = worker.Interfaces
	}
	orch = &Orchestrator{
		panelIngressToken:  rand.Text(),
		panelPreflightPath: "/.well-known/stackr-panel-preflight/" + rand.Text(),
		recPub:             recPub,
		recGen:             recGen,
		hostIfaces:         o.ifaces,
		domApply:           domainApply{inline: o.domainInline},
		dnsKick:            &coalesce{busy: o.dnsHold},
		addr:               addrState{seam: o.addrSeam, pend: map[string]addrPend{}, src: map[string]string{}, silent: map[string]time.Time{}, seen: map[string]time.Time{}},
		alertMem:           &alertState{restarts: map[string][]restartSample{}, memLowSince: map[string]time.Time{}, diskBad: map[string]int{}, diskAt: map[string]time.Time{}},
		cfg:                cfg,
		ts:                 tsRuntime{born: time.Now()},
		db:                 db,
		store:              st,
		docker:             d,
		vip:                o.vip,
		gitEnv:             o.gitEnv,

		caddyMetrics: o.caddyMetrics,

		cluster:   cl,
		stopNodes: make(chan struct{}),
		alerts:    make(chan Alert, 64),

		stackrPublished: make(chan struct{}),
	}
	orch.dnsKick.fn = orch.syncDNS
	if nv, ok := orch.vip.(*nodeVIPs); ok {
		nv.down = orch.nodeDown
	}
	// Every network comes from one cluster pool: a reservation avoids every
	// env's network and every node's reported bridges, not just its own node's.
	nodes.Taken = func(ctx context.Context) ([]netip.Prefix, error) {
		if m := orch.mesh; m != nil {
			return m.taken(ctx)
		}
		return (&meshSvc{st: st}).taken(ctx) // single node: the env rows alone
	}
	orch.helperReady = orch.rsyncSteps().ensure
	if r, ok := d.(*DockerRouter); ok {
		r.OwnRegistry = orch.RegistryHost
		if c, ok := r.clients[ctl.ID].(*docker.Client); ok {
			c.SetClusterSource(orch.clusterImage)
		}
		r.Gate = orch.gate
		r.Closed = orch.tileClosed
		r.Rules = orch.closedRulesReady
		r.Used = func(ctx context.Context) (map[netip.Addr]bool, error) {
			node, _ := docker.NodeFrom(ctx)
			return orch.usedAddrs(ctx, node)
		}
		r.ToolReady = func(ctx context.Context, nodeID string) error {
			if nodeID == ctl.ID {
				return nil // the controller pulls ToolImage from its own registry
			}
			return orch.helperReady(ctx)
		}
	}
	// Before the first worker probe: a worker still on the previous build is
	// allowed only once panel_prev_version names it (the too-old rule).
	if err := orch.recordPanelVersion(ctx); err != nil {
		slog.Warn("panel version: not recorded", "err", err)
	}
	// Not a build(): the constructor list a test checks is the leaves. It has
	// to exist before the first worker probe, which reads and watches the
	// disks, and before the volume leaf takes it.
	orch.dh = newDiskHost(orch)
	var dhost disk.Host = orch.dh
	if o.diskHost != nil {
		dhost = o.diskHost
	}
	orch.diskLeaf = disk.New(st.NodeDisks, st.DiskFolders, dhost).WithCaps(orch.folderCap)
	orch.startMesh(ctl.ID)
	rctx, rcancel := bootRemote()
	if err := orch.refreshNodeClients(rctx); err != nil {
		slog.Warn("nodes: worker clients not all built", "err", err)
	}
	rcancel()
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	orch.sessions = build("sessions", func() *auth.SessionManager {
		opts := []auth.SessionOption{auth.WithCookieSecure(cfg.CookieSecure), auth.WithCookieDomain(cfg.CookieDomain)}
		if cfg.CookieSecure && cfg.CookieDomain == "" {
			// __Host-: the browser takes the cookie only Secure, on this
			// host alone, so a sibling subdomain cannot plant a session.
			opts = append(opts, auth.WithCookieName("__Host-session_token"))
		}
		return auth.NewSessionManager(st.Sessions, opts...)
	})
	orch.users = build("leaf/user", func() *user.Leaf { return user.New(st.Users, st.Sessions, st.APIKeys) })
	orch.orgs = build("leaf/org", func() *org.Leaf { return org.New(st.Orgs, st.OrgMembers, st.Invites) })
	orch.orgPlans = build("leaf/orgplan", func() *orgplan.Leaf { return orgplan.New(st.OrgPlans) })
	orch.serverPlans = build("leaf/orgplan server", func() *orgplan.Server { return orgplan.NewServer(st.ServerPlans) })
	orch.stacks = build("leaf/stack", func() *stack.Leaf { return stack.New(st.Stacks) })
	orch.envs = build("leaf/environment", func() *environment.Leaf {
		return environment.New(st.Environments, d).WithSubnets(nodes).WithPlacement(orch.envPins).WithController(orch.controllerID)
	})
	orch.tiers = build("leaf/tier", func() *tier.Leaf { return tier.New(st.Tiers) })
	orch.cutovers = build("leaf/cutover", func() *cutover.Leaf { return cutover.New(st.IngressCutovers) })
	orch.tiles = build("leaf/tile", func() *tile.Leaf { return tile.New(st.Tiles, d, o.vip) })
	orch.images = build("leaf/image", func() *image.Leaf { return image.New(st.Images, d).WithSubnets(nodes).WithFilter(orch.filterBuildNode) })
	orch.params = build("leaf/params", func() *params.Leaf { return params.New(st.Params) })
	orch.volumes = build("leaf/volume", func() *volume.Leaf {
		v := volume.New(st.Volumes, d).WithShares(st.Shares).WithNode(orch.scopeNode).WithServers(orch.keptServer).WithMoving(orch.envMoving).WithDisk(diskAdapter{orch})
		v.Created = orch.volumeCreated
		return v
	})
	orch.domains = build("leaf/domain", func() *domain.Leaf {
		return domain.New(st.Domains, d, ProxyContainer).WithSubnets(nodes).WithController(orch.controllerID).
			WithOrgNames(func(ctx context.Context, id string) ([]string, error) {
				return orch.deploy.OrgReplicaNames(ctx, id)
			}).
			WithApproved(func(ctx context.Context, tileID, host, port string) ([]netip.Addr, error) {
				return orch.deploy.FwdApprovedFor(ctx, tileID, host, port)
			}).
			WithOrgOf(func(ctx context.Context, tileID string) (string, error) {
				t, err := orch.tiles.Get(ctx, tileID)
				if err != nil {
					return "", err
				}
				return orch.tileOrg(ctx, t)
			}).
			WithTileName(orch.tileNameOf)
	})
	// An edit that clears a host's pick is judged by what is left of it.
	orch.domains.SetPostClear(orch.checkClearedHost)
	orch.domainres = build("leaf/domainres", func() *domainres.Leaf { return domainres.New(st.DomainResources) })
	orch.routes = build("leaf/route", func() *route.Leaf { return route.New(st.Routes) })
	orch.hostgrant = build("leaf/hostgrant", func() *hostgrant.Leaf { return hostgrant.New(st.HostGrants) })
	orch.earlyIPs = map[string]earlyEnt{}
	orch.tiles.Rules = orch.filterBuildNode
	orch.tiles.Early = func(ctx context.Context, t store.Tile, id string, on bool) error {
		err := orch.earlyLan(ctx, t, id, on)
		if on {
			orch.leaseOnPrimaryUp(ctx, t, id) // a replaced primary with standbys is leased before it is trusted
		}
		return err
	}
	orch.tiles.Node = orch.envNode
	orch.tiles.Pin = orch.pinVIP
	orch.tiles.Reroute = orch.primaryReroute
	orch.tiles.Ship = orch.shipRun
	orch.tiles.Ledger = pauseLedger{st.Settings}
	orch.creds = build("leaf/credential", func() *credential.Leaf { return credential.New(st.Credentials) })
	orch.regs = build("leaf/registry", func() *registry.Leaf {
		l := registry.New(st.RegistryImages, installspec.RegistrySocket(cfg.DataDir))
		if o.registryBase != "" {
			l.WithBase(o.registryBase)
		}
		return l
	})
	builtin = append(builtin, o.kinds...)
	orch.kinds, orch.dnsOpen = connectors.NewRegistry(builtin...), o.dnsOpen
	if err := orch.registerDevConnector(cfg.DevConnector); err != nil {
		return nil, err
	}
	seams := o.panelSeam
	orch.panelSeam.Store(&seams)
	orch.conns = build("leaf/connector", func() *connector.Leaf {
		return connector.NewWith(connectorAccountWrites{st.Connectors, st.Tx}, orch.kinds)
	})
	orch.extconn = build("leaf/extconn", func() *extconn.Leaf {
		return extconn.New(st.ConnectorInstalls, st.ConnectorGrants, st.ConnectorKV)
	})
	orch.connectorLifecycle = build("leaf/connectorlifecycle",
		func() *connectorlifecycle.Leaf { return connectorlifecycle.New(st.ConnectorLifecycleRuns) })
	orch.catalogs = build("leaf/catalog", func() *lcatalog.Leaf { return lcatalog.New(st.CatalogLists) })
	orch.operators = build("leaf/operator", func() *operator.Leaf { return operator.New(st.Operators, st.OperatorRevisions, st.OperatorOrgs) })
	orch.loadOutside(context.Background())
	orch.registerInstalledKinds(context.Background())
	orch.nodePool = nodes
	orch.dns = build("leaf/dnscap", func() *dnscap.Leaf { return dnscap.New(connectorDNSWrites{st.DNSDomains, st.Tx}, st.DNSRecords) })
	orch.operated = build("leaf/operated",
		func() *operated.Leaf { return operated.New(st.OperatedInstances, st.Provisions, st.Bindings, st.KeptSlices, st.OperatedSlots) })
	orch.members = build("leaf/opmember", func() *opmember.Leaf { return opmember.New(st.OperatedMembers) })
	orch.releases = build("leaf/release", func() *release.Leaf { return release.New(st.Releases, st.ReleaseTiles) })
	orch.jobRows = build("leaf/job", func() *job.Leaf { return job.New(st.Jobs) })
	orch.backups = build("leaf/backup",
		func() *backup.Leaf { return backup.New(st.BackupDests, st.BackupSchedules, st.BackupRuns) })
	orch.settings = build("leaf/settings",
		func() *settings.Leaf {
			ss := st.Settings
			if o.settingsWrap != nil {
				ss = o.settingsWrap(ss)
			}
			return settings.New(ss, bootSettings(cfg))
		})
	orch.runs = build("leaf/run", func() *lrun.Leaf { return lrun.New(st.Runs, filepath.Join(cfg.DataDir, "runs")) })
	orch.traffic = build("leaf/traffic", ltraffic.New)
	orch.canvas = build("leaf/canvas", func() *canvas.Leaf { return canvas.New(st.Positions, st.Annotations) })

	orch.engines = build("flow/operated", func() *mflow.Flow {
		return &mflow.Flow{
			Tiles:     orch.tiles,
			Instances: orch.operated,
			Members:   orch.members,
			Adopt:     orch.adoptPrimary,
			Volumes:   orch.volumes,
			Envs:      orch.envs,
			Stacks:    orch.stacks,
			S3: func(t store.Tile, endpoint, access, secret string) mflow.S3Admin {
				return orch.s3Admin(t, endpoint, access, secret)
			},
			PublicBase:      orch.publicBase,
			NodeMemMB:       orch.nodeMemMB,
			Stale:           orch.staleRange,
			NodeDiskMB:      orch.nodeDiskMB,
			NodeDiskTotalMB: orch.nodeDiskTotalMB,
			Pull: func(ctx context.Context, ref string) error {
				_, err := orch.images.Ensure(ctx, ref, "", io.Discard)
				// A tag is pulled every time; a copy already on the node
				// (a rig build, a registry outage) is good enough to run.
				if _, lerr := orch.docker.LocalDigest(ctx, ref); err != nil && lerr == nil {
					return nil
				}
				return err
			},
		}
	})
	orch.sync = build("leaf/domain.Syncer", func() *domain.Syncer {
		return &domain.Syncer{BuildAll: orch.proxyConfigs, PushNode: orch.pushNodeProxy(orch.repairPush(proxyPush(orch.controllerID, o.push, orch.caddyFor, func(ctx context.Context, id string) error { return orch.nodeDown(ctx, id) }))), Soft: orch.isWorker, After: func() { orch.dnsKick.Kick(); orch.settleFreed(context.Background()) }}
	})
	orch.deploy = build("flow/deploy", func() *deploy.Flow {
		return &deploy.Flow{
			Deployed:    func(id string) { orch.restartPending.Delete(id) },
			Preflight:   orch.preflight,
			Remote:      func(ctx context.Context, e store.Environment) bool { return orch.envRemote(ctx, e.ID) },
			LinkHost:    orch.linkHost,
			ReadTarget:  orch.readTarget,
			Tiles:       orch.tiles,
			Envs:        orch.envs,
			Stacks:      orch.stacks,
			Orgs:        orch.orgs,
			Volumes:     orch.volumes,
			Images:      orch.images,
			SystemReady: orch.waitSystemPublished,
			Releases:    orch.releases,
			Params:      orch.params,
			Tiers:       orch.tiers,
			Operated:    orch.operated,
			Domains:     orch.domains,
			Import:      orch.importForDeploy,
			Build: func(ctx context.Context, t store.Tile, commit, ref string, log io.Writer) (string, error) {
				st, err := orch.stacks.Get(ctx, t.StackID)
				if err != nil {
					return "", err
				}
				return orch.buildInto(ctx, st, t, commit, ref, log)
			},
			Head:            orch.tileHead,
			Cred:            orch.pullCred,
			Settings:        orch.settings,
			Jobs:            orch.jobRows,
			HostGrants:      orch.hostgrant,
			Closed:          func(ctx context.Context, t store.Tile) (bool, error) { return orch.tileClosed(ctx, t.ID) },
			VIPLock:         orch.vipLock,
			DataDir:         cfg.DataDir,
			Sync:            orch.sync.Sync,
			Engines:         orch.engines,
			PGExtDue:        orch.pgExtDue,
			RebuildOperated: orch.rebuildOperated,
			Runs:            orch.runs,
			RunFirst:        orch.runFirst,
		}
	})
	orch.promote = build("flow/promote", func() *promote.Flow {
		b := orch.buildTile
		if o.build != nil {
			b = o.build
		}
		return &promote.Flow{
			D:               orch.deploy,
			UsableEngines:   orch.usableEngines,
			Tx:              orch.store.Tx,
			Members:         orch.members,
			Resources:       orch.domainres,
			Config:          orch.stackFile,
			RepoWarning:     orch.repoWarningFor,
			FileID:          orch.fileID,
			Build:           b,
			DNS01:           orch.dns01,
			RouteHeld:       orch.routes.Covers,
			Reroute:         orch.rerouteVIPsAsync,
			CheckDNS:        orch.checkFileRecordsForIngress,
			WriteParams:     orch.writeParams,
			Placements:      orch.stackPlacements,
			NodeOf:          orch.nodeAndDisk,
			Forget:          orch.forgetTileClone,
			SetVolumeCap:    orch.SetVolumeCap,
			VolumeBackup:    orch.volumeBackup,
			SetVolumeBackup: orch.setVolumeBackup,
			DumpBeforeDrop:  orch.dumpBeforeDrop,
			PITRChanged:     orch.pitrApplied,
			PGSettings:      orch.settingsFromFile,
			PGExt:           orch.pgExtFromFile,
			PGExtPlan:       orch.pgExtPlanFromFile,
			PGExtApply:      orch.pgExtApplyFromFile,
			StandbyPlan:     orch.standbyPlan,
			SetStandbys:     orch.setStandbys,
			StandbyNames:    orch.standbyExport,

			CheckTileIngress:  orch.CheckTileIngress,
			CheckHostRow:      orch.CheckHostRow,
			IngressLock:       orch.lockIngress,
			RowFlips:          orch.rowFlips,
			PrivateIngress:    orch.privateIngress,
			CheckIngressLock:  orch.CheckIngressLock,
			EffectiveIngress:  orch.EffectiveIngress,
			CheckOtherOrgHost: orch.checkOtherOrgHost,
		}
	})
	orch.backup = build("flow/backup", func() *fbackup.Flow {
		scratch := filepath.Join(cfg.DataDir, "backups", "scratch")
		// A crash leaves unencrypted db and cert tars here; nothing runs yet.
		if err := os.RemoveAll(scratch); err != nil {
			slog.Warn("backup scratch not cleared", "dir", scratch, "error", err)
		}
		return &fbackup.Flow{
			Backups: orch.backups,
			Volumes: orch.volumes,
			Tiles:   orch.tiles,
			Scratch: scratch,
			PruneHold: func(ctx context.Context) time.Time {
				v, ok, err := st.Settings.Get(ctx, keyPruneHold)
				if err != nil || !ok {
					return time.Time{}
				}
				t, _ := time.Parse(time.RFC3339, v)
				return t
			},
			HalfWritten: orch.jobRows.HalfWrittenAt,
		}
	})
	orch.container = build("flow/container", func() *container.Flow { return &container.Flow{Tiles: orch.tiles} })
	orch.watch = build("flow/imagewatch", func() *imagewatch.Flow {
		return &imagewatch.Flow{
			Orgs:     orch.orgs,
			Stacks:   orch.stacks,
			Envs:     orch.envs,
			Tiles:    orch.tiles,
			Images:   orch.images,
			Releases: orch.releases,
			Cred:     orch.pullCred,
			Settings: orch.settings,
			Promoting: func(ctx context.Context, envID string) (bool, error) {
				js, err := st.Jobs.ListTouching(ctx, []string{"env:" + envID}, string(kindPromote), 10)
				return slices.ContainsFunc(js, func(j Job) bool { return j.State == job.Queued || j.State == job.Running }), err
			},
			OwnDigest: orch.regs.Resolve,
			OwnTags: func(ctx context.Context, repo string) ([]string, error) {
				vs, err := orch.regs.Versions(ctx, repo)
				tags := make([]string, 0, len(vs))
				for _, v := range vs {
					tags = append(tags, v.Tag)
				}
				return tags, err
			},
		}
	})
	orch.upgrade = build("flow/upgrade", func() *upgrade.Flow {
		return &upgrade.Flow{
			Panel:   panel.New(d),
			Version: cfg.Version,
			Archive: orch.upgradeArchive,
			Step:    orch.setUpgradeStep,
			Spec:    orch.panelSpec,

			Docker:    d,
			ProxySpec: cfg.ProxySpec,
			DataDir:   registryHostDir(cfg),
		}
	})
	orch.run = build("flow/run", func() *frun.Flow {
		return &frun.Flow{
			Tiles:  orch.tiles,
			Envs:   orch.envs,
			Runs:   orch.runs,
			Jobs:   orch.jobRows,
			Deploy: orch.deploy,
			Points: orch.writeRunPoints,
		}
	})
	orch.sample = build("flow/traffic", func() *ftraffic.Flow {
		return &ftraffic.Flow{
			Tiles:    orch.tiles,
			Envs:     orch.envs,
			Stacks:   orch.stacks,
			Domains:  orch.domains,
			Operated: orch.operated,
			Traffic:  orch.traffic,
			Out:      outbound.New(orch.store.TileOutbound),
			Path:     cfg.Conntrack,
			Remote:   orch.workerTraffic,
		}
	})
	orch.graph = build("flow/graph", func() *graph.Flow {
		return &graph.Flow{
			Orgs:           orch.orgs,
			Stacks:         orch.stacks,
			Envs:           orch.envs,
			Tiles:          orch.tiles,
			Params:         orch.params,
			Tiers:          orch.tiers,
			Volumes:        orch.volumes,
			Domains:        orch.domains,
			Operated:       orch.operated,
			Conns:          orch.conns,
			Releases:       orch.releases,
			Jobs:           orch.jobRows,
			Runs:           orch.runs,
			NoBackup:       orch.noBackup,
			LastBackup:     orch.lastBackup,
			Canvas:         orch.canvas,
			Images:         orch.images,
			Target:         orch.deploy.Target,
			Slice:          orch.engines.SliceWord,
			ExtUpdates:     orch.pgExtUpdateCount,
			Noun:           orch.cardNoun,
			Label:          engineLabel,
			Word:           orch.engines.Word,
			Held:           orch.HeldCount,
			RestartPending: orch.RestartPending,
			Phase:          orch.jobPhase,
			PausedFor:      orch.PausedFor,
			PushFail: func(ctx context.Context, stackID string) (string, string, bool) {
				f, ok := orch.PushFailure(ctx, stackID)
				return f.JobID, f.Error, ok
			},
			Stop:     orch.RolloutStop,
			Server:   orch.canvasServer,
			Entries:  orch.canvasEntries,
			Installs: orch.canvasInstalls,
			Building: func(ctx context.Context, stackID string) (string, string, time.Time, bool, bool) {
				b, ok := orch.Building(ctx, stackID)
				return b.JobID, b.Sha, b.Started, b.Queued, ok
			},
			Parked: func(ctx context.Context, stackID, envID string) (string, string, bool) {
				if ps := orch.ParkedOn(ctx, stackID, envID); len(ps) > 0 {
					return ps[0].Param, ps[0].Href, true
				}
				return "", "", false
			},
		}
	})
	orch.jobs = build("flow/jobs", func() *jobs.Runner {
		// ponytail: a parked job is requeued every poll and its handler
		// re-checks (DECIDE 17 (b)); a host access park resumes once its
		// stack's grant covers the ask, however the grant got there, and a
		// param park once its own value resolves (no git, plan or log line
		// in between).
		return jobs.New(orch.jobRows, orch.handlers(), cfg.DataDir, jobs.Options{
			Pauses:          build("leaf/jobpause", func() *jobpause.Leaf { return jobpause.New(st.JobPauses) }),
			Tx:              st.Tx,
			Claims:          orch.jobClaims,
			Review:          orch.jobDispatchRevision,
			ReviewCancelled: orch.cancelReviewedJobRun,
			AfterRun: func(j store.Job) {
				orch.connectorLifecycleEnded(j)
				orch.backupMoveEnded(j)
				orch.restoreEnded(j)
			},
			ParamSet: func(ctx context.Context, j store.Job) (bool, error) {
				ask, approval := hostgrant.Parse(*j.WaitingParam)
				if !approval {
					return orch.paramResolves(ctx, j, *j.WaitingParam)
				}
				var p struct {
					HostAccess *hostAccess `json:"host_access"`
				}
				if json.Unmarshal([]byte(j.Payload), &p) != nil || p.HostAccess == nil {
					return false, nil
				}
				have, err := orch.hostgrant.Of(ctx, p.HostAccess.Stack)
				return err == nil && len(ask.Missing(have)) == 0, err
			},
			Workers: func(ctx context.Context) (int, error) { return orch.settings.Int(ctx, "workers") },
			// A run holds its own clock: the tile's timeout_minutes.
			Uncapped: map[jobs.Kind]bool{kindRun: true, kindMoveEnv: true, kindBucketRestore: true},
			// Rollouts of different stacks run in parallel; lock sets order the rest.
			// ponytail: no ceiling, a burst across many envs starts every rollout at once; cap at ~32 if pulls or health checks time out under load.
			Unpooled: map[jobs.Kind]bool{kindPromote: true, kindDeploy: true},
			// A backup that runs is never cancelled by the next firing, and
			// backups of different origins queue instead of replacing each other.
			Exact: map[jobs.Kind]bool{kindBackup: true, kindPanelBackup: true},
			// Kinds that copy a volume or database outrun the 30 minute default.
			Caps: dataCaps,
			Hold: orch.upgrading.Load,
			// The upgrade that swapped this panel in: its row was still
			// running when the helper stopped the old panel.
			Survived: func(j store.Job) bool { return orch.upgradeLanded(j) || orch.movePanelLanded(j) },
			Ended:    seedEnded,
		})
	})
	orch.sched = build("flow/schedule", func() *schedule.Runner {
		return schedule.New(schedule.Drivers{
			Schedules: orch.backups.AllSchedules,
			Backup:    orch.scheduleBackup,
			MoveArchiveExpiry: orch.queueMoveArchiveExpiry,
			Orphans: func(ctx context.Context) error {
				_, err := orch.enqueue(ctx, kindOrphans, nil, "orphans")
				return err
			},
			PanelBackup: func(ctx context.Context) error {
				_, err := orch.enqueue(ctx, kindPanelBackup, panelBackupJob{Scheduled: true}, orch.panelLock(true)...)
				return err
			},
			Cleanup: func(ctx context.Context) error {
				_, err := orch.enqueue(ctx, kindCleanup, nil, "cleanup")
				return err
			},
			RegistryClean: func(ctx context.Context) error {
				_, err := orch.enqueue(ctx, kindRegistryClean, registryCleanJob{}, "registry-clean")
				return err
			},
			Settings: orch.scheduleSettings,
			Watch:    orch.watchTick,
			Crons:    orch.deployedCrons,
			Cron:     orch.scheduleCron,
			Traffic:  orch.trafficTick,
			Metrics:  orch.metricsTick,
			Logs:     orch.logshipTick,
		})
	})

	if o.setup != nil {
		o.setup(orch)
	}
	orch.track(orch.watchNodeClients)
	if cfg.AddressEvery > 0 || (orch.localWorker != nil && !o.noHostBoot) {
		orch.detach(context.Background(), orch.runAddressCheck) // a moved address is seen at boot
	}
	orch.track(func() { orch.rotateSchedule(orch.meshCtx) })
	if _, err := orch.localDest(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("local backup destination: %w", err)
	}
	if err := orch.runs.Interrupted(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("close interrupted runs: %w", err)
	}
	if err := orch.conns.Reshape(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connector settings: %w", err)
	}
	root, err := orch.settings.Get(ctx, "root_domain")
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("root domain: %w", err)
	}
	if err := orch.domainres.SeedInstance(ctx, root); err != nil {
		// A root that will not parse, or one a resource already holds, is
		// reported, never fatal: the panel still serves.
		slog.Warn("domains: instance resource not seeded", "root", root, "err", err)
	}
	// Before the workers start, so no deploy can declare a chain first.
	// A node that does not answer must not eat the boot's budget: wait a while
	// for the reachable ones, then carry on and let the rebuild finish alone.
	vipDone := make(chan struct{})
	vipCtx := context.WithoutCancel(ctx)
	orch.track(func() {
		defer close(vipDone)
		if err := orch.rebuildVIPs(vipCtx); err != nil {
			slog.Warn("vip: boot rebuild failed", "err", err)
		}
	})
	select {
	case <-vipDone:
	case <-time.After(8 * time.Second):
		slog.Warn("vip: boot rebuild still running, continuing")
	}
	// Remote and Docker steps, on their own budget.
	rctx, rcancel = bootRemote()
	orch.vipLegacy(rctx) // runs up to a minute whatever rctx says
	rcancel()
	rctx, rcancel = bootRemote() // its own: vipLegacy may have spent the first
	orch.bootDirectRetired(rctx) // one-off, before the queue starts
	orch.bootUpgradeHold(rctx)   // before the queue starts (jobs.Start below): it holds while a helper runs
	rcancel()
	// The wait and those steps may have spent the budget; the local steps get a
	// fresh one. The first cancels are already deferred and still run.
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	orch.detach(context.Background(), orch.startMembers) // after a panel or host restart
	orch.unpauseLeftovers(ctx)                           // before the queue starts: no backup holds a pause yet
	orch.settleRestored(ctx)
	orch.sweepMoveTemps()
	cut, err := orch.backups.Interrupted(ctx)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("close interrupted backups: %w", err)
	}
	orch.reportInterrupted(ctx, cut)
	// Before the workers start, so no job holds a dump or a clone yet.
	if err := orch.sweepSeeds(ctx); err != nil {
		slog.Warn("seeds: boot sweep skipped", "err", err)
	}
	if err := orch.sweepRepos(ctx); err != nil {
		slog.Warn("repos: boot sweep skipped", "err", err)
	}
	realHost := orch.localWorker != nil && !o.noHostBoot
	if realHost { // only a real host runs the boot publish (below)
		orch.systemPublished = make(chan struct{})
	}
	orch.pinConnectors(ctx) // before the queue starts, so no clone runs unpinned
	if err := orch.fenceBackupMovesAtBoot(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("fence interrupted environment moves: %w", err)
	}
	if err := orch.openReads(cfg.DBPath, box); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open the access reader: %w", err)
	}
	if err := orch.jobs.Start(ctx); err != nil {
		_ = orch.readDB.Close()
		_ = db.Close()
		return nil, fmt.Errorf("start job runner: %w", err)
	}
	orch.bootRestores(ctx) // AfterRun sees no row the boot failed
	orch.reconcileConnectorLifecycle(ctx)
	if orch.sharesWanted.Load() { // a worker came back during the first node probe
		orch.reconcileShares(ctx)
	}
	if err := orch.resumeMoves(ctx); err != nil {
		slog.Warn("moves: resume failed", "err", err)
	}
	orch.resumePGUpgrades(ctx)
	orch.resumePGExt(ctx)
	orch.redeployRestored(ctx)
	if err := orch.reconcileShells(ctx); err != nil { // before the panel serves
		slog.Warn("node shells: boot reconcile skipped", "err", err.Error())
	}
	if !injected { // a test writes its Docker fake after New, beside this sweep
		orch.detach(context.Background(), func(c context.Context) { // node shell helpers a dead panel left behind
			if ctl, err := orch.controllerID(c); err == nil {
				orch.sweepShells(c, ctl)
			}
		})
	}
	orch.detach(context.Background(), orch.sweepBoot) // disk helpers a dead panel left behind
	// Tracked like the rollover steps: Close waits for it, stopNodes cancels it.
	orch.startAlerts()
	orch.startOperators()
	orch.detach(context.Background(), orch.startOwedRestores)
	orch.startSyncWatch()
	orch.track(orch.pitrLoop)
	orch.startDNSSocket()
	orch.startConnectorAPI()
	orch.detach(context.Background(), orch.dailyChores)
	orch.detach(context.Background(), orch.refreshDailyCatalogs(0)) // every list once at boot
	if err := orch.sched.Boot(ctx); err != nil {
		// A bad schedule row is reported, never fatal: the rest still run.
		slog.Warn("scheduler: entries skipped", "err", err)
	}
	if w := ftraffic.Check(cfg.Conntrack); w != "" {
		slog.Warn(w, "path", cfg.Conntrack)
	}
	// Detached: Close waits for it, so it never queries a closed database
	// or holds a connection that outlives Close.
	orch.detach(context.Background(), func(ctx context.Context) {
		if err := orch.domains.ReopenIngress(ctx); err != nil {
			slog.Warn("proxy: ingress rejoin failed", "err", err)
		}
		if err := orch.sync.Sync(ctx); err != nil {
			slog.Warn("proxy: boot push failed", "err", err)
		}
	})
	if orch.runMesh != nil {
		orch.runMesh()
	}
	// A real host only (MeshWG set): a fake host or a test has no registry
	// to fill, and in a test this ran beside the test's own setup.
	if realHost {
		orch.detach(context.Background(), func(context.Context) {
			// An upgrade ran the old panel's EnsureRegistry: bring the
			// registry to this build's spec before anything uses it.
			cctx, err := orch.withController(orch.meshCtx)
			if err == nil {
				err = orch.upgrade.EnsureRegistry(cctx)
			}
			if err != nil {
				slog.Warn("registry: not ensured", "err", err)
			}
			// First: a failed upgrade's rollback must fix the proxy before the
			// publish reads its image, and a trial must end before a publish.
			orch.undoFailedUpgrade(orch.meshCtx)
			// Before the publish, which starts the worker rollout: a Docker
			// restart for the cap must not land mid-rollout.
			orch.controllerLogCap(orch.meshCtx)
			orch.publishSystemImages(orch.meshCtx)
			orch.clearUpgrader(orch.meshCtx) // the Update that started this panel left it
		})
		orch.startSyncObserve() // brings it to this build's version
		// Last: it reads the operated, tiles and settings leaves, wired above.
		orch.detach(context.Background(), orch.bootPGExtCheck)   // a restart never skips the daily extension check
		orch.detach(context.Background(), orch.autoUpgradeCheck) // a new release is seen at boot when the last check is old
	} else {
		if !o.holdPublished {
			orch.markStackrPublished() // no registry to fill
		}
		if k, err := orch.observeKnobs(ctx); err == nil {
			orch.observe.on.Store(k.on)
		}
	}
	return orch, nil
}

// bootRemote is the context of a boot step that calls a worker or Docker:
// its own cap, so a slow one never spends the boot context of the database
// steps. 30s: the worker probes run in parallel (10s at worst), the VIP
// reads that follow are 5s per answering worker.
func bootRemote() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

// seedDB is a migrated empty database the tests set (main_test.go), so a new
// orchestrator skips running every migration. nil in a real panel.
var seedDB []byte

// openDB connects and brings the schema up to date.
func openDB(ctx context.Context, path string) (*sqlx.DB, error) {
	if _, err := os.Stat(path); seedDB != nil && errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(path, seedDB, 0o600)
	}
	// ~20 MB page cache; hamr keeps SQLite's 2 MB default.
	db, err := sqlite.ConnectContext(ctx, path, sqlite.WithPragma("cache_size", "-20000"))
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := appdb.Migrate(ctx, db); err != nil {
		// A crash inside a migration leaves the version marked dirty and
		// every boot after it refuses; say what to do instead of the bare
		// driver error.
		if v, dirty, verr := sqlite.MigrateVersion(db, appdb.MigrateConfig()); verr == nil && dirty {
			err = fmt.Errorf("%w (migration %d was interrupted and left the database marked dirty; restore the last pre-upgrade archive: stackr-install restore <archive>)", err, v)
		}
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return db, nil
}

// bootSettings turns the Config knobs that are set into settings values.
func bootSettings(cfg Config) map[string]string {
	boot := map[string]string{}
	if cfg.Workers > 0 {
		boot["workers"] = strconv.Itoa(cfg.Workers)
	}
	if cfg.ImageWatchInterval > 0 {
		boot["image_check_interval"] = strconv.Itoa(int(cfg.ImageWatchInterval / time.Minute))
	}
	if cfg.OrphanRetentionDays > 0 {
		boot["orphan_retention_days"] = strconv.Itoa(cfg.OrphanRetentionDays)
	}
	for k, v := range map[string]string{
		"panel_domain":    cfg.PanelDomain,
		"root_domain":     cfg.RootDomain,
		"acme_email":      cfg.ACMEEmail,
		"trusted_proxies": cfg.TrustedProxies,
	} {
		if v != "" {
			boot[k] = v
		}
	}
	return boot
}

// Close stops the scheduler and the job runner, then releases the database.
func (o *Orchestrator) Close() error {
	o.stopOnce.Do(func() {
		close(o.stopNodes)
		if o.stopMesh != nil {
			o.stopMesh()
		}
	})
	// a records sync in flight must not outlive the database, and none starts
	// after; it ends first because its cutover pass starts a detached task, and
	// that must not begin while the wait below runs
	o.dnsKick.Close()
	o.trustAsync.Wait()
	o.loops.Wait()
	if o.sync != nil {
		o.sync.Close()
	}
	o.alertsDone.Wait()
	o.sched.Stop()
	o.jobs.Close()
	return errors.Join(o.readDB.Close(), o.db.Close())
}

// Ping reports whether the service can answer: the database is reachable.
func (o *Orchestrator) Ping(ctx context.Context) error {
	if err := o.store.Ping(ctx); err != nil {
		return fmt.Errorf("%w: database: %v", errs.ErrBusy, err)
	}
	return nil
}

// Sessions is hamr's session manager, for the web layer's cookie handling.
func (o *Orchestrator) Sessions() *auth.SessionManager { return o.sessions }

// dataCaps lets the kinds that move a volume or database run for hours; a
// cut restore leaves the volume half written.
var dataCaps = func() map[jobs.Kind]time.Duration {
	m := map[jobs.Kind]time.Duration{}
	for _, k := range []jobs.Kind{kindBackup, kindRestore, kindRestoreInstance, kindPromoteRestore,
		kindPGUpgrade, kindPGRollback, kindPGExt, kindFailover, kindSeed, kindPanelBackup, kindNodeBackup, kindBucketSync, kindRemoveNode,
		kindDiskAdopt, kindDiskForget, kindVolumeToDisk, kindObserveMove, kindDiskAddDevice, kindDiskGrow} {
		m[k] = 12 * time.Hour
	}
	return m
}()
