package promote

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"

	"github.com/FyrmForge/stackr/internal/service/internal/address"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
)

// DefaultPath is where the stack file lives in the config repo.
const DefaultPath = "stackr-compose.yml"

// File is the stack file as written. Tiles stay raw maps until include and
// env overlays are merged, then decode into TileConf: that is what makes a
// sparse overlay trivial (it overrides only the keys it mentions).
type File struct {
	Version  int                               `yaml:"version"` // must be 1
	Stack    string                            `yaml:"stack"`
	Include  []string                          `yaml:"include"`
	Ladder   []string                          `yaml:"ladder"` // bottom rung first; with head:
	Head     string                            `yaml:"head"`   // the branch the bottom rung builds from
	Params   map[string]planfile.Group         `yaml:"params"`
	Defaults Defaults                          `yaml:"defaults"`
	Domains  []Reservation                     `yaml:"domains"`
	Volumes  map[string]VolumeNode             `yaml:"volumes"`
	Base     struct{ Tiles map[string]RawMap } `yaml:"base"`
	Envs     EnvsNode                          `yaml:"environments"`
	PREnvs   *PREnvs                           `yaml:"pr_envs"`
	Shared   map[string]RawMap                 `yaml:"shared"`
	// Pin, Ingress and Exits are placement names: the stack's pin (new envs
	// start there), its ingress override and its exit ladder. The main file's
	// alone. An absent key says nothing; an empty exits: clears the ladder.
	Pin     string   `yaml:"pin"`
	Ingress string   `yaml:"ingress"`
	Exits   []string `yaml:"exits"`
}

// Defaults is one rung of the settings cascade; nil = say nothing here.
type Defaults struct {
	CPULimit        *float64 `yaml:"cpu_limit" json:"cpu_limit,omitempty"`
	MemLimitMB      *int     `yaml:"mem_limit_mb" json:"mem_limit_mb,omitempty"`
	Protect         *bool    `yaml:"protect" json:"protect,omitempty"`
	ProtectUser     *string  `yaml:"protect_user" json:"protect_user,omitempty"`
	ProtectPassword *string  `yaml:"protect_password" json:"protect_password,omitempty"`
	Internet        *string  `yaml:"internet" json:"internet,omitempty"`
}

// check refuses half a basic-auth pair: a user with no password locks every
// URL below the level behind a password nobody has.
func (d Defaults) check() error {
	if (d.ProtectUser == nil) != (d.ProtectPassword == nil) {
		return fmt.Errorf("protect_user and protect_password go together")
	}
	if err := settings.Settings(d).CheckInternet(); err != nil {
		return err
	}
	if d.ProtectPassword != nil {
		return planfile.CheckSecretRef("protect_password", *d.ProtectPassword)
	}
	return nil
}

// Reservation is one of the stack's own domain resources (a stack row of
// domain_resources): its tiles' auto names nest under it. Hosts are unique
// server-wide. The file creates and updates rows, never deletes one.
type Reservation struct {
	Host                string `yaml:"host"`
	ACMEEmail           string `yaml:"acme_email"`
	IncludeEnvOnDefault bool   `yaml:"include_env_on_default"`
	// TileIngress sets the default of the managed domain tied to the
	// resource. A stack's own resource is never one, so the plan refuses it.
	TileIngress string `yaml:"tile_ingress"`
}

// VolumeConf is one entry of volumes:. A volume is its own thing, scoped to
// its env; promote never carries one across envs.
type VolumeConf struct {
	// Backup: absent leaves the volume's schedules alone; none removes them;
	// a map is exactly one schedule.
	Backup *VolumeBackup `yaml:"backup"`
	// MaxSizeMB is the volume's size cap in MB. Absent or null leaves the cap
	// as it is; 0 removes it. Enforced only on an xfs disk, saved either way.
	MaxSizeMB *int `yaml:"max_size_mb"`
}

// VolumeBackup is a volume's backup: none, or one schedule with how many
// backups to keep (0 = keep everything).
type VolumeBackup struct {
	None     bool
	Schedule string
	Keep     int
}

func (b *VolumeBackup) UnmarshalYAML(n *yaml.Node) error {
	bad := func() error {
		return planfile.LineError(n.Line, "backup is none, or a map with schedule and keep")
	}
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "none" {
			return bad()
		}
		*b = VolumeBackup{None: true}
		return nil
	case yaml.MappingNode:
		var m struct {
			Schedule string `yaml:"schedule"`
			Keep     int    `yaml:"keep"`
		}
		if err := strictNode(n, &m); err != nil || m.Schedule == "" {
			return bad()
		}
		*b = VolumeBackup{Schedule: strings.Join(strings.Fields(m.Schedule), " "), Keep: m.Keep}
		return nil
	}
	return bad()
}

// Argv is an entrypoint: a string (split like command) or a list (used as
// is). It is kept as one string, the form the tile row stores.
type Argv string

func (a *Argv) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if _, err := deploy.SplitCommand(n.Value); err != nil {
			return planfile.LineError(n.Line, "entrypoint: %s", err)
		}
		*a = Argv(n.Value)
		return nil
	case yaml.SequenceNode:
		var l []string
		for _, c := range n.Content {
			if c.Kind != yaml.ScalarNode {
				return planfile.LineError(n.Line, "entrypoint: a list holds plain words")
			}
			l = append(l, c.Value)
		}
		*a = Argv(deploy.JoinCommand(l))
		return nil
	}
	return planfile.LineError(n.Line, "entrypoint is a string or a list")
}

// VolumeNode is a volumes: entry: a body, or false to drop a base volume.
type VolumeNode struct {
	Excluded bool
	Conf     VolumeConf
}

func (v *VolumeNode) UnmarshalYAML(n *yaml.Node) error {
	if excluded(n) {
		v.Excluded = true
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("a volume entry is a map or false")
	}
	return strictNode(n, &v.Conf)
}

// PREnvs: Enabled and Forks are read (Resolved.PREnabled, PRForks); PR envs are opt-in.
// Against and Tiles are refused by Parse until they are built.
type PREnvs struct {
	Enabled *bool               `yaml:"enabled"`
	Forks   *bool               `yaml:"forks"` // build PRs from forks too; off by default
	Against []string            `yaml:"against"`
	Tiles   map[string]TileNode `yaml:"tiles"`
}

// RawMap is a tile body kept unmerged.
type RawMap map[string]any

// EnvsNode accepts a list of names or a map of bodies; order is kept.
type EnvsNode struct {
	Order []string
	Envs  map[string]EnvConf
}

func (e *EnvsNode) UnmarshalYAML(n *yaml.Node) error {
	e.Envs = map[string]EnvConf{}
	switch n.Kind {
	case yaml.SequenceNode:
		for _, c := range n.Content {
			e.Order = append(e.Order, c.Value)
			e.Envs[c.Value] = EnvConf{}
		}
		return nil
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			name := n.Content[i].Value
			var ec EnvConf
			if n.Content[i+1].Tag != "!!null" {
				if err := strictNode(n.Content[i+1], &ec); err != nil {
					return fmt.Errorf("environment %s: %w", name, err)
				}
			}
			e.Order = append(e.Order, name)
			e.Envs[name] = ec
		}
		return nil
	}
	return fmt.Errorf("environments is a list of names or a map")
}

// EnvConf is one env's overlay and its two knobs.
type EnvConf struct {
	From     string                `yaml:"from"`   // a branch, or promote
	Branch   string                `yaml:"branch"` // spelling of from: <branch>
	Auto     *bool                 `yaml:"auto"`   // branch envs default on
	Locked   *bool                 `yaml:"locked"` // nil: the file says nothing
	Color    string                `yaml:"color"`
	Defaults Defaults              `yaml:"defaults"`
	Tiles    map[string]TileNode   `yaml:"tiles"`
	Volumes  map[string]VolumeNode `yaml:"volumes"`
	// Pin is the placement the env belongs to (a different one moves it);
	// Ingress and Exits override the stack's for this env.
	Pin     string   `yaml:"pin"`
	Ingress string   `yaml:"ingress"`
	Exits   []string `yaml:"exits"`
}

// TileNode is an env entry: an exclusion (false/null) or a body.
type TileNode struct {
	Excluded bool
	Raw      RawMap
}

func (t *TileNode) UnmarshalYAML(n *yaml.Node) error {
	if excluded(n) {
		t.Excluded = true
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("a tile entry is a map or false, got %q", n.Value)
	}
	return n.Decode(&t.Raw)
}

func excluded(n *yaml.Node) bool {
	var b bool
	return n.Kind == yaml.ScalarNode && (n.Tag == "!!null" || (n.Decode(&b) == nil && !b))
}

// Standby is one standbys: entry: a node, and its sync mode (auto | always |
// never, "" = auto). In a file it is `w1` or `{node: w1, sync: always}`.
type Standby struct {
	Node string `yaml:"node"`
	Sync string `yaml:"sync"`
}

func (s *Standby) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&s.Node)
	}
	type plain Standby
	return n.Decode((*plain)(s))
}

// HealthConf is the health: block. A nil half is absent; an empty one is
// refused at decode.
type HealthConf struct {
	HTTP *HealthHTTP `yaml:"http"`
	Exec *HealthExec `yaml:"exec"`
}

func (c *HealthConf) UnmarshalYAML(n *yaml.Node) error {
	type plain HealthConf
	if n.Kind != yaml.MappingNode {
		return planfile.LineError(n.Line, "health: health is a block with http: or exec:")
	}
	return strictNode(n, (*plain)(c))
}

type HealthHTTP struct {
	Path     string       `yaml:"path"`
	Status   HealthStatus `yaml:"status"`
	Interval int          `yaml:"interval"`
	Timeout  int          `yaml:"timeout"`
	Retries  int          `yaml:"retries"`
	// StartPeriod is read only to be refused.
	StartPeriod *int `yaml:"start_period"`
}

type HealthExec struct {
	Cmd         string `yaml:"cmd"`
	Interval    int    `yaml:"interval"`
	Timeout     int    `yaml:"timeout"`
	Retries     int    `yaml:"retries"`
	StartPeriod int    `yaml:"start_period"`
}

func (h *HealthHTTP) UnmarshalYAML(n *yaml.Node) error {
	type plain HealthHTTP
	if n.Kind != yaml.MappingNode {
		return planfile.LineError(n.Line, "health.http: health.http is a block with path:")
	}
	if err := strictNode(n, (*plain)(h)); err != nil {
		return err
	}
	h.Path = strings.TrimSpace(h.Path)
	if *h == (HealthHTTP{}) {
		return planfile.LineError(n.Line, "health.http.path: health.http needs a path")
	}
	if h.StartPeriod != nil {
		return planfile.LineError(n.Line, "health.http.start_period: health.http.start_period is not supported yet; it comes with stackr's own health probe")
	}
	return nil
}

func (h *HealthExec) UnmarshalYAML(n *yaml.Node) error {
	type plain HealthExec
	if n.Kind != yaml.MappingNode {
		return planfile.LineError(n.Line, "health.exec: health.exec is a block with cmd:")
	}
	if err := strictNode(n, (*plain)(h)); err != nil {
		return err
	}
	h.Cmd = strings.TrimSpace(h.Cmd)
	if *h == (HealthExec{}) {
		return planfile.LineError(n.Line, "health.exec.cmd: health.exec needs a cmd")
	}
	return nil
}

// HealthStatus is the expected HTTP status: 200-599 as is, or 1..5 for a
// class written "1xx".."5xx". 0 is unset.
type HealthStatus int

func (s *HealthStatus) UnmarshalYAML(n *yaml.Node) error {
	bad := planfile.LineError(n.Line, "health.http.status: use a status code like 200 or a class like 2xx")
	if n.Kind != yaml.ScalarNode {
		return bad
	}
	switch n.Tag {
	case "!!int":
		v, err := strconv.Atoi(n.Value)
		if err != nil || v < 200 || v > 599 {
			return bad
		}
		*s = HealthStatus(v)
	case "!!str":
		if len(n.Value) == 3 && strings.EqualFold(n.Value[1:], "xx") && n.Value[0] >= '1' && n.Value[0] <= '5' {
			*s = HealthStatus(n.Value[0] - '0')
			break
		}
		v, err := strconv.Atoi(n.Value)
		if err != nil || v < 200 || v > 599 {
			return bad
		}
		*s = HealthStatus(v)
	default:
		return bad
	}
	return nil
}

// MarshalYAML writes a class as "2xx" and a code as the number.
func (s HealthStatus) MarshalYAML() (any, error) {
	if s >= 1 && s <= 5 {
		return fmt.Sprintf("%dxx", int(s)), nil
	}
	return int(s), nil
}

func (s HealthStatus) String() string {
	v, _ := s.MarshalYAML()
	return fmt.Sprint(v)
}

// TileConf is one merged tile. Kinds are service (a git build), image,
// operated, cron, function and slice; with no type:, engine: makes it operated
// and a lone image: makes it an image tile. kind: is type:'s other spelling.
// A cron or function builds from git like a service unless it names an
// image. A slice is one database or bucket cut from an operated tile
// (DECIDE 194): provision_from, default_access and on_remove, nothing that
// runs.
type TileConf struct {
	Type   string `yaml:"type"`
	Kind   string `yaml:"kind"`
	Image  string `yaml:"image"`
	Engine string `yaml:"engine"`
	Build  *struct {
		Context    string `yaml:"context"`
		Dockerfile string `yaml:"dockerfile"`
	} `yaml:"build"`
	GitURL           string            `yaml:"git_url"` // "" = the config repo
	Branch           string            `yaml:"branch"`  // "" = the config branch
	BuildArgs        map[string]string `yaml:"build_args"`
	WatchPaths       []string          `yaml:"watch_paths"` // regex per line, "!" = ignore
	UpdatePolicy     string            `yaml:"update_policy"`
	TagPolicy        string            `yaml:"tag_policy"`
	Entrypoint       Argv              `yaml:"entrypoint"`
	Command          string            `yaml:"command"`
	Port             int               `yaml:"port"`
	PublishedPorts   []string          `yaml:"published_ports"`
	PublishedAllow   *[]string         `yaml:"published_allow"` // who may reach the published ports: addresses, ranges, a ${{ }} ref or anyone; nil = not set, empty is refused
	EndpointProtocol string            `yaml:"endpoint_protocol"`
	Health           *HealthConf       `yaml:"health"`
	Limits           *struct {
		CPU      float64 `yaml:"cpu"`
		MemoryMB int     `yaml:"memory_mb"`
	} `yaml:"limits"`
	User          string       `yaml:"user"`
	ShmSizeMB     int          `yaml:"shm_size_mb"`
	Privileged    bool         `yaml:"privileged"`
	Devices       []string     `yaml:"devices"`
	LAN           []string     `yaml:"lan"`            // ip|cidr[:port], any IPv4 address or range (stored masked); needs an admin's approval
	Network       string       `yaml:"network"`        // "" or host; needs an admin's approval
	Internet      string       `yaml:"internet"`       // "" inherit | open | none
	BuildInternet string       `yaml:"build_internet"` // "" or open | none: the image build has no network
	Restart       string       `yaml:"restart"`
	DependsOn     []string     `yaml:"depends_on"`
	Files         []string     `yaml:"files"`
	Volumes       []string     `yaml:"volumes"` // "volume-slug:/path[:ro]"
	Replicas      int          `yaml:"replicas"`
	Env           EnvMap       `yaml:"env"`
	Domains       []DomainConf `yaml:"domains"`
	// Slices is gone (DECIDE 194); kept only to refuse it by name.
	Slices any `yaml:"slices"`
	// operated: who may cut slices (org:stack:env:tile patterns) and the
	// consumer env name → this stack's env name map.
	Allow    []string          `yaml:"allow"`
	EnvPairs map[string]string `yaml:"env_pairs"`
	// operated postgres: days of WAL kept for point-in-time recovery, 0 = off;
	// nil = the file leaves the instance's window as it is.
	PITRDays *int `yaml:"pitr_days"`
	// operated postgres: the major, 14 to 18; 0 = the newest on create. An
	// existing instance keeps its image (a minor moves with `stkr operated
	// update`, a major with `operated upgrade`); major: equal to its own is a no-op.
	Major int `yaml:"major"`
	// managed postgres: the instance's own settings, name to value; nil = the
	// file leaves them as they are, an empty map clears them.
	Settings map[string]string `yaml:"settings"`
	// operated postgres: the startup modules after pg_stat_statements and the
	// extensions its slices may list; nil = the file leaves them as they are.
	// A slice tile's own extensions (below) uses the same key.
	Preload    []string `yaml:"preload"`
	Extensions []string `yaml:"extensions"`
	// operated postgres: the nodes (name or slug) that hold a standby, each a
	// string or {node, sync}. Together with the tile's own placement node they
	// are the cluster's node set whatever role each plays (a switchover moves
	// the primary onto a listed node). nil = the file leaves the standbys as
	// they are, an empty list removes them.
	Standbys *[]Standby `yaml:"standbys"`
	// operated postgres: wait for a standby before a commit is confirmed;
	// SyncLimitMS is the round trip an auto standby may have (default 10),
	// SyncRequired makes writes wait even when no standby answers. nil = the
	// file leaves each as it is.
	Sync         *bool `yaml:"sync"`
	SyncLimitMS  *int  `yaml:"sync_limit_ms"`
	SyncRequired *bool `yaml:"sync_required"`
	// slice: <stack>:<env>:<tile>, refs allowed; read | write, "" = write;
	// keep | drop, "" = keep (DECIDE 199; a PR env drops either way).
	ProvisionFrom string `yaml:"provision_from"`
	DefaultAccess string `yaml:"default_access"`
	OnRemove      string `yaml:"on_remove"`
	// slice on postgres: what its url, host and port outputs point at,
	// direct | pooled; "" = direct.
	URL string `yaml:"url"`
	// slice on a bucket: days old versions are kept (nil = 7, 0 = versioning
	// off), a hard size cap in GB (nil or 0 = none), origins CORS allows.
	VersionDays *int     `yaml:"version_days"`
	QuotaGB     *int     `yaml:"quota_gb"`
	CORSOrigins []string `yaml:"cors_origins"`
	// (A postgres slice's own extensions are Extensions, above: the key is
	// the same for an instance and a slice.)
	// any other tile: its access per slice tile of the env.
	SliceAccess []SliceAccessConf `yaml:"slice_access"`
	// cron: schedule (a cron expression, CRON_TZ= allowed); function:
	// trigger (manual | on_deploy); both: timeout_minutes (0 = 30).
	Schedule       string `yaml:"schedule"`
	Trigger        string `yaml:"trigger"`
	TimeoutMinutes int    `yaml:"timeout_minutes"`
}

// DomainConf is one claim; the first listed is the primary. Exactly one of
// Host, Apex or Auto is set (v0's grammar): a literal host (params. refs
// only), the bare host of a domain resource visible to the stack, or a name
// generated under the nearest one. The plan resolves apex and auto.
type DomainConf struct {
	Host       string     `yaml:"host"`
	Apex       string     `yaml:"apex"`
	Auto       bool       `yaml:"auto"`
	Path       string     `yaml:"path"`
	Port       int        `yaml:"port"` // 0 = the tile's
	HTTPS      *bool      `yaml:"https"`
	ForceHTTPS *bool      `yaml:"force_https"`
	RedirectTo string     `yaml:"redirect_to"`
	Proxy      *ProxyConf `yaml:"proxy"`
	// Records are custom DNS records on the host, Name relative to it ("" =
	// the host). They imply a managed host, as DNS "managed" says without
	// records: the plan refuses a host no managed domain covers.
	Records []RecordConf `yaml:"records"`
	DNS     string       `yaml:"dns"`
	// TileIngress is direct or a name the host's managed domain offers; ""
	// takes the domain's default.
	TileIngress string `yaml:"tile_ingress"`
}

// RecordConf is one custom DNS record: TXT, MX ("10 mx.example.net"),
// CNAME, A or AAAA.
type RecordConf struct {
	Name  string `yaml:"name,omitempty"`
	Type  string `yaml:"type"`
	Value string `yaml:"value"`
}

// ProxyConf is the named, safe-by-construction extras; raw Caddy config is
// admin-only and never in the file.
type ProxyConf struct {
	BasicAuth *struct {
		User     string `yaml:"user"`
		Password string `yaml:"password"` // a ${{ }} ref, hashed when the route is written
	} `yaml:"basic_auth"`
	Websockets bool `yaml:"websockets"`
	MaxBodyMB  int  `yaml:"max_body_mb"`
	Timeouts   *struct {
		Dial  int `yaml:"dial"`
		Read  int `yaml:"read"`
		Write int `yaml:"write"`
	} `yaml:"timeouts"`
	Headers     map[string]string `yaml:"headers"`
	Methods     []string          `yaml:"methods"`
	StripPrefix bool              `yaml:"strip_prefix"`
	SecHeaders  bool              `yaml:"security_headers"`
	ForwardAuth *struct {
		URL         string   `yaml:"url"`
		CopyHeaders []string `yaml:"copy_headers"`
	} `yaml:"forward_auth"`
	Through string   `yaml:"through"` // server | direct | proxy; "" = server
	Allow   []string `yaml:"allow"`   // addresses, ranges, ${{ }} refs or "anyone"; absent = anyone
}

// SliceAccessConf is one slice_access entry: a slice tile of the env and
// this tile's access to it.
type SliceAccessConf struct {
	From   string `yaml:"from"`
	Access string `yaml:"access"` // read | write
}

// EnvMap stringifies scalars (PORT: 8080 unquoted).
type EnvMap map[string]string

func (m *EnvMap) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("env must be a map")
	}
	*m = EnvMap{}
	for i := 0; i < len(n.Content); i += 2 {
		(*m)[n.Content[i].Value] = n.Content[i+1].Value
	}
	return nil
}

// Resolved is the file after includes and overlays.
type Resolved struct {
	Stack string
	Order []string // the ladder, bottom rung first
	// Params is one block per env (the ladder's slugs, and pr for PR envs):
	// env -> "group.name" -> entry.
	Params   map[string]map[string]planfile.Entry
	Defaults Defaults
	// Placing is the stack's pin, ingress and exits as the file names them.
	Placing planfile.Placing
	Domains []Reservation
	Envs    map[string]ResolvedEnv
	// PREnabled is pr_envs.enabled; absent means off.
	PREnabled bool
	// PRForks is pr_envs.forks: build pull requests from forks too.
	PRForks bool
}

type ResolvedEnv struct {
	FromKind, FromBranch string
	Auto                 bool
	Locked               *bool // nil: the file says nothing
	Color                string
	Placing              planfile.Placing // the env's own pin, ingress and exits
	Defaults             Defaults
	Tiles                map[string]TileConf
	Volumes              map[string]VolumeConf
}

// Fetcher loads an included file by repo-relative path.
type Fetcher func(path string) ([]byte, error)

// Lister is the files under a repo-relative path: the folder's files, the
// path itself for a file, nil when it is not there.
type Lister func(path string) ([]string, error)

// strictYAML decodes refusing unknown keys, top level included.
func strictYAML(data []byte, out any) error {
	return planfile.StrictYAML(data, out, removedKeys)
}

// strictNode is strictYAML for a node under a custom unmarshaler, which does
// not inherit the decoder's KnownFields.
func strictNode(n *yaml.Node, out any) error {
	b, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	return strictYAML(b, out)
}

// removedKeys tells an old file what replaced a key.
var removedKeys = map[string]string{
	"compose":                  "use image: or build:",
	"compose_inline":           "use image: or build:",
	"compose_path":             "use image: or build:",
	"moved":                    "drop it; re-adding a slug re-adopts its orphaned volume",
	"ui_edits":                 "drop it; drift never promotes",
	"apply_policy":             "use from: and auto: on the environment",
	"traefik_override":         "raw proxy config is admin-only",
	"secrets":                  "declare them under params: with type: secret",
	"vars":                     "declare them under params:",
	"run_on_deploy":            "use trigger: on_deploy on a function tile",
	"allow_overlap":            "runs of one tile never overlap; a run that would is recorded cancelled",
	"basic_auth_user":          "use proxy: basic_auth: on the domain",
	"security_headers":         "use proxy: security_headers: on the domain",
	"default":                  "use generate: <length> on a type: secret param",
	"length":                   "use generate: <length> on a type: secret param",
	"health_path":              "use health:",
	"healthcheck":              "use health:",
	"healthcheck_interval":     "use health:",
	"healthcheck_timeout":      "use health:",
	"healthcheck_retries":      "use health:",
	"healthcheck_start_period": "use health:",
	"backup":                   "backup: belongs on a volume, under volumes.<name>",
}

// Parse decodes and checks the top level.
func Parse(data []byte) (*File, error) {
	var f File
	if err := planfile.ParseFile(data, &f, removedKeys); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("unsupported version %d (want 1)", f.Version)
	}
	if len(f.Shared) > 0 { // DECIDE 30
		return nil, fmt.Errorf("shared: is gone; put the instance in its own stack and allow it, see DECIDE 193 and 194")
	}
	seen := map[string]bool{}
	for _, d := range f.Domains {
		switch {
		case strings.TrimSpace(d.Host) == "":
			return nil, fmt.Errorf("domains: host required")
		case seen[d.Host]:
			return nil, fmt.Errorf("domains: %s declared twice", d.Host)
		}
		seen[d.Host] = true
	}
	if err := f.Defaults.check(); err != nil {
		return nil, fmt.Errorf("defaults: %w", err)
	}
	if err := planfile.CheckPlacing("stack", f.placing()); err != nil {
		return nil, err
	}
	for _, n := range f.Envs.Order {
		if err := planfile.CheckPlacing("environments."+n, f.Envs.Envs[n].placing()); err != nil {
			return nil, err
		}
	}
	if pr := f.PREnvs; pr != nil {
		if len(pr.Against) > 0 {
			return nil, fmt.Errorf("pr_envs.against is not built yet; remove it")
		}
		if len(pr.Tiles) > 0 {
			return nil, fmt.Errorf("pr_envs.tiles is not built yet; remove it")
		}
	}
	return &f, nil
}

// Load parses data, merges includes in order (later wins) and resolves the
// env overlays. An include contributes base tiles, volumes, params and
// environments only. orgSlug is the stack's org: an allow: entry must name it.
func Load(data []byte, fetch Fetcher, orgSlug string) (*Resolved, error) {
	f, err := Parse(data)
	if err != nil {
		return nil, err
	}
	for _, inc := range f.Include {
		if fetch == nil {
			return nil, fmt.Errorf("include %s: no way to fetch includes here", inc)
		}
		b, err := fetch(inc)
		if err != nil {
			return nil, fmt.Errorf("include %s: %w", inc, err)
		}
		var x File
		if err := strictYAML(b, &x); err != nil {
			return nil, fmt.Errorf("include %s: %w", inc, err)
		}
		if !x.placing().IsZero() { // the stack's pin, ingress and exits are the main file's too
			return nil, fmt.Errorf("include %s: pin, ingress and exits belong in the main stack file", inc)
		}
		if x.PREnvs != nil { // pr_envs (enabled, forks, against, tiles) is the main file's alone
			return nil, fmt.Errorf("include %s: pr_envs belongs in the main stack file", inc)
		}
		if f.Base.Tiles == nil {
			f.Base.Tiles = map[string]RawMap{}
		}
		for n, raw := range x.Base.Tiles {
			f.Base.Tiles[n] = mergeMaps(f.Base.Tiles[n], raw)
		}
		if f.Volumes == nil {
			f.Volumes = map[string]VolumeNode{}
		}
		for n, v := range x.Volumes {
			f.Volumes[n] = v
		}
		if f.Params == nil {
			f.Params = map[string]planfile.Group{}
		}
		for c, g := range x.Params {
			if f.Params[c] == nil {
				f.Params[c] = planfile.Group{}
			}
			for key, ps := range g {
				if f.Params[c][key] == nil {
					f.Params[c][key] = map[string]planfile.Entry{}
				}
				for n, e := range ps {
					f.Params[c][key][n] = e
				}
			}
		}
		if f.Envs.Envs == nil {
			f.Envs.Envs = map[string]EnvConf{}
		}
		for _, n := range x.Envs.Order {
			base, ok := f.Envs.Envs[n]
			if !ok {
				f.Envs.Order = append(f.Envs.Order, n)
			}
			f.Envs.Envs[n] = mergeEnv(base, x.Envs.Envs[n])
		}
	}
	return resolve(f, orgSlug)
}

// EnvFor is the file's section for env slug; a PR env the file does not
// name is shaped like its base env's (base "" = none).
func (r *Resolved) EnvFor(slug, base string) (ResolvedEnv, bool) {
	re, ok := r.Envs[slug]
	if !ok && base != "" {
		re, ok = r.Envs[base]
	}
	return re, ok
}

func resolve(f *File, orgSlug string) (*Resolved, error) {
	if f.Stack == "" {
		return nil, fmt.Errorf("stack name required")
	}
	r := &Resolved{
		Stack:     f.Stack,
		Defaults:  f.Defaults,
		Placing:   f.placing(),
		Domains:   f.Domains,
		Envs:      map[string]ResolvedEnv{},
		PREnabled: f.PREnvs != nil && f.PREnvs.Enabled != nil && *f.PREnvs.Enabled,
		PRForks:   f.PREnvs != nil && f.PREnvs.Forks != nil && *f.PREnvs.Forks,
	}
	if err := planfile.CheckParams(f.Params, true); err != nil {
		return nil, err
	}
	var err error
	if r.Params, err = planfile.Expand(f.Params); err != nil {
		return nil, err
	}
	order, envs := f.Envs.Order, f.Envs.Envs
	if len(f.Ladder) > 0 {
		if len(order) > 0 && !sameSet(order, f.Ladder) {
			return nil, fmt.Errorf("ladder: and environments: name different environments")
		}
		order = f.Ladder
	}
	if len(order) == 0 {
		order = []string{"production"}
	}
	r.Order = order
	if err := planfile.CheckEnvKeys(r.Params, order, "an environment of this stack"); err != nil {
		return nil, err
	}
	for i, name := range order {
		if name == "pr" {
			return nil, fmt.Errorf("environment %q is reserved: it is the PR params block", name)
		}
		if !slug.Valid(name) {
			return nil, fmt.Errorf("environment %q: a name is lower-case letters, digits and single hyphens", name)
		}
		ec := envs[name]
		if err := ec.Defaults.check(); err != nil {
			return nil, fmt.Errorf("environment %s defaults: %w", name, err)
		}
		re := ResolvedEnv{
			Locked:   ec.Locked,
			Color:    ec.Color,
			Placing:  ec.placing(),
			Defaults: ec.Defaults,
			Tiles:    map[string]TileConf{},
			Volumes:  map[string]VolumeConf{},
		}
		if err := knobs(&re, ec, f, i); err != nil {
			return nil, fmt.Errorf("environment %s: %w", name, err)
		}
		for n, raw := range overlayTiles(f.Base.Tiles, ec.Tiles) {
			tc, err := decodeTile(raw)
			if err != nil {
				return nil, fmt.Errorf("environment %s tile %s: %w", name, n, err)
			}
			if err := checkTile(n, tc, orgSlug); err != nil {
				return nil, fmt.Errorf("environment %s: %w", name, err)
			}
			re.Tiles[n] = tc
		}
		for n, v := range overlayVolumes(f.Volumes, ec.Volumes) {
			if err := checkVolume(n, v); err != nil {
				return nil, fmt.Errorf("environment %s: %w", name, err)
			}
			re.Volumes[n] = v
		}
		if err := checkRefs(name, re); err != nil {
			return nil, err
		}
		r.Envs[name] = re
	}
	return r, nil
}

// knobs compiles from/auto. ladder:+head: gives the bottom rung the head
// branch and the rest promote; an env's own from:/branch: wins.
func knobs(re *ResolvedEnv, ec EnvConf, f *File, rung int) error {
	from := ec.From
	switch {
	case ec.Branch != "" && from != "":
		return fmt.Errorf("from: and branch: say the same thing; keep one")
	case ec.Branch != "":
		from = ec.Branch
	case from == "" && len(f.Ladder) > 0 && rung == 0:
		from = f.Head
	case from == "" && len(f.Ladder) > 0:
		from = environment.FromPromote
	}
	switch {
	case from == environment.FromPromote && rung == 0:
		return fmt.Errorf("the bottom rung has nothing below it to promote from; give it a branch")
	case from == environment.FromPromote:
		re.FromKind = environment.FromPromote
	case from != "":
		re.FromKind, re.FromBranch, re.Auto = environment.FromBranch, from, true // branch envs default to auto
	}
	if ec.Auto != nil {
		re.Auto = *ec.Auto
	}
	return nil
}

func decodeTile(raw RawMap) (TileConf, error) {
	var tc TileConf
	b, err := yaml.Marshal(map[string]any(raw))
	if err != nil {
		return tc, err
	}
	if err := strictYAML(b, &tc); err != nil {
		return tc, err
	}
	if tc.Kind != "" {
		if tc.Type != "" && tc.Type != tc.Kind {
			return tc, fmt.Errorf("kind: %s and type: %s disagree; kind: and type: are one key, give one", tc.Kind, tc.Type)
		}
		tc.Type, tc.Kind = tc.Kind, ""
	}
	if tc.Type == "" {
		switch {
		case tc.Engine != "":
			tc.Type = "operated"
		case tc.Image != "" && tc.Build == nil && tc.GitURL == "":
			tc.Type = "image"
		default:
			tc.Type = "service"
		}
	}
	return tc, nil
}

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkTile is the file-level check; leaf/tile.Validate runs over the row
// the plan builds from it, so the two cannot disagree on a column.
func checkTile(name string, tc TileConf, orgSlug string) error {
	if !slug.Valid(name) || slug.Reserved(name) {
		return fmt.Errorf("tile %q: a tile name is lower-case letters, digits and single hyphens, not params", name)
	}
	if err := checkSliceKeys(name, tc); err != nil {
		return err
	}
	if strings.Contains(string(tc.Entrypoint), "${{") {
		return fmt.Errorf("tile %s: entrypoint takes no ${{ }} refs", name)
	}
	switch tc.Type {
	case "service", "image":
		if tc.Engine != "" {
			return fmt.Errorf("tile %s: engine: is an operated key", name)
		}
	case "cron", "function":
		if tc.Engine != "" {
			return fmt.Errorf("tile %s: engine: is an operated key", name)
		}
		if len(tc.Domains) > 0 {
			return fmt.Errorf("tile %s: a %s has no endpoint; domains do not apply", name, tc.Type)
		}
	case "operated":
		if tc.Engine == "" {
			return fmt.Errorf("tile %s: an operated tile names its engine", name)
		}
		if len(tc.Domains) > 0 {
			return fmt.Errorf("tile %s: an operated instance takes no domains", name)
		}
		if _, err := address.ParseAllow(orgSlug, tc.Allow); err != nil {
			return fmt.Errorf("tile %s: %w", name, err)
		}
		for _, k := range slices.Sorted(maps.Keys(tc.EnvPairs)) {
			if !slug.Valid(k) || !slug.Valid(tc.EnvPairs[k]) {
				return fmt.Errorf("tile %s: env_pairs %s: %s: both are environment names", name, k, tc.EnvPairs[k])
			}
		}
		if tc.PITRDays != nil {
			if !deploy.HasPITR(tc.Engine) {
				return fmt.Errorf("tile %s: pitr_days: %s has no point-in-time recovery", name, tc.Engine)
			}
			if *tc.PITRDays < 0 || *tc.PITRDays > 365 {
				return fmt.Errorf("tile %s: pitr_days: the window is 0 (off) to 365 days", name)
			}
		}
		if tc.Major != 0 && tc.Engine != "postgres" {
			return fmt.Errorf("tile %s: major: only postgres takes it", name)
		}
		if err := deploy.CheckSettings(tc.Engine, tc.Settings); err != nil {
			return fmt.Errorf("tile %s: settings: %w", name, err)
		}
		if (tc.Sync != nil || tc.SyncLimitMS != nil || tc.SyncRequired != nil) && tc.Engine != "postgres" {
			return fmt.Errorf("tile %s: sync: only postgres has synchronous replication", name)
		}
		if tc.SyncLimitMS != nil && (*tc.SyncLimitMS < 1 || *tc.SyncLimitMS > 10000) {
			return fmt.Errorf("tile %s: sync_limit_ms: the limit is 1 to 10000 ms", name)
		}
		if tc.Standbys != nil {
			if tc.Engine != "postgres" {
				return fmt.Errorf("tile %s: standbys: only postgres has standbys", name)
			}
			if len(*tc.Standbys) > opmember.MaxReplicas {
				return fmt.Errorf("tile %s: standbys: at most %d", name, opmember.MaxReplicas)
			}
			seen := map[string]bool{}
			for _, sb := range *tc.Standbys {
				n := sb.Node
				if strings.TrimSpace(n) == "" || seen[n] {
					return fmt.Errorf("tile %s: standbys: %q is empty or listed twice", name, n)
				}
				seen[n] = true
				if !slices.Contains([]string{"", "auto", "always", "never"}, strings.ToLower(sb.Sync)) {
					return fmt.Errorf("tile %s: standbys: %s: sync is auto, always or never", name, n)
				}
			}
		}
	case "slice":
		if err := checkSlice(name, tc); err != nil {
			return err
		}
	default:
		return fmt.Errorf("tile %s: unknown type %q (service, image, operated, cron, function or slice)", name, tc.Type)
	}
	for k := range tc.Env {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("tile %s: env %q is not an env var name", name, k)
		}
	}
	if tc.Replicas > 1 && len(tc.Volumes) > 0 {
		return fmt.Errorf(
			"tile %s: replicas: %d, but it mounts a volume; one writer per volume. Drop the volume or set replicas: 1",
			name,
			tc.Replicas,
		)
	}
	switch {
	case tc.Network != "" && tc.Network != "host":
		return fmt.Errorf("tile %s: network %q must be host (or left out)", name, tc.Network)
	case tc.Network != "host":
	case tc.Replicas > 1:
		return fmt.Errorf("tile %s: network: host runs one replica", name)
	case len(tc.PublishedPorts) > 0:
		return fmt.Errorf("tile %s: network: host binds the server's ports itself; drop published_ports", name)
	case tc.PublishedAllow != nil:
		return fmt.Errorf("tile %s: network: host binds the server's ports itself; drop published_allow", name)
	case len(tc.LAN) > 0:
		return fmt.Errorf("tile %s: network: host already reaches the whole LAN; drop lan", name)
	case tc.Internet != "":
		return fmt.Errorf("tile %s: network: host is outside the firewall rules; drop internet", name)
	}
	if settings.NoneRefused(tc.Internet) {
		return fmt.Errorf("tile %s: %s", name, settings.NoneOff)
	}
	if tc.Internet != "" && tc.Internet != settings.InternetOpen && tc.Internet != settings.InternetNone {
		return fmt.Errorf("tile %s: internet %q must be open or none (or left out)", name, tc.Internet)
	}
	if tc.BuildInternet != "" && tc.BuildInternet != settings.InternetOpen && tc.BuildInternet != settings.InternetNone {
		return fmt.Errorf("tile %s: build_internet %q must be open or none (or left out)", name, tc.BuildInternet)
	}
	if tc.PublishedAllow != nil && len(tile.Lines(lines(*tc.PublishedAllow))) == 0 {
		return fmt.Errorf("tile %s: published_allow is empty; list who may reach the ports, or write anyone (or drop the key)", name)
	}
	for _, a := range tc.SliceAccess {
		switch {
		case !slug.Valid(a.From):
			return fmt.Errorf("tile %s: slice_access from %q is not a tile name", name, a.From)
		case a.Access != tile.Read && a.Access != tile.Write:
			return fmt.Errorf("tile %s: slice_access %s: access %q must be read or write", name, a.From, a.Access)
		}
	}
	for _, d := range tc.Domains {
		n := 0
		for _, set := range []bool{d.Host != "", d.Apex != "", d.Auto} {
			if set {
				n++
			}
		}
		if n != 1 {
			return fmt.Errorf("tile %s: a domain entry sets exactly one of host, apex or auto", name)
		}
		if (d.Apex != "" || d.Auto) && (d.Path != "" || d.RedirectTo != "") {
			return fmt.Errorf("tile %s: apex/auto domains take no path or redirect", name)
		}
		if d.DNS != "" && d.DNS != "managed" {
			return fmt.Errorf("tile %s: dns: is managed, or left out", name)
		}
		if b := d.Proxy; b != nil && b.BasicAuth != nil {
			if err := planfile.CheckSecretRef("tile "+name+": proxy.basic_auth.password", b.BasicAuth.Password); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkSliceKeys: the DECIDE 194 keys each belong to one kind, and the
// per-consumer slices: list is gone.
func checkSliceKeys(name string, tc TileConf) error {
	switch {
	case tc.Slices != nil:
		return fmt.Errorf("tile %s: slices: is gone; declare a slice tile, see DECIDE 194", name)
	case len(tc.Allow) > 0 && tc.Type != "operated":
		return fmt.Errorf("tile %s: allow: only an operated tile takes it", name)
	case len(tc.EnvPairs) > 0 && tc.Type != "operated":
		return fmt.Errorf("tile %s: env_pairs: only an operated tile takes it", name)
	case tc.PITRDays != nil && tc.Type != "operated":
		return fmt.Errorf("tile %s: pitr_days: only an operated tile takes it", name)
	case tc.Major != 0 && tc.Type != "operated":
		return fmt.Errorf("tile %s: major: only an operated tile takes it", name)
	case tc.Settings != nil && tc.Type != "operated":
		return fmt.Errorf("tile %s: settings: only an operated tile takes it", name)
	case (tc.Sync != nil || tc.SyncLimitMS != nil || tc.SyncRequired != nil) && tc.Type != "operated":
		return fmt.Errorf("tile %s: sync: only an operated tile takes it", name)
	case tc.Preload != nil && tc.Type != "operated":
		return fmt.Errorf("tile %s: preload: only an operated tile takes it", name)
	case tc.Extensions != nil && tc.Type != "operated" && tc.Type != "slice":
		return fmt.Errorf("tile %s: extensions: only an operated or slice tile takes it", name)
	case tc.Standbys != nil && tc.Type != "operated":
		return fmt.Errorf("tile %s: standbys: only an operated tile takes it", name)
	case tc.ProvisionFrom != "" && tc.Type != "slice":
		return fmt.Errorf("tile %s: provision_from: only a slice tile takes it", name)
	case tc.DefaultAccess != "" && tc.Type != "slice":
		return fmt.Errorf("tile %s: default_access: only a slice tile takes it", name)
	case tc.OnRemove != "" && tc.Type != "slice":
		return fmt.Errorf("tile %s: on_remove: only a slice tile takes it", name)
	case tc.URL != "" && tc.Type != "slice":
		return fmt.Errorf("tile %s: url: only a slice tile takes it", name)
	case (tc.VersionDays != nil || tc.QuotaGB != nil || len(tc.CORSOrigins) > 0) && tc.Type != "slice":
		return fmt.Errorf("tile %s: version_days, quota_gb and cors_origins: only a slice tile takes them", name)
	case len(tc.SliceAccess) > 0 && (tc.Type == "operated" || tc.Type == "slice"):
		return fmt.Errorf("tile %s: slice_access: %s tiles bind to no slice", name, tc.Type)
	}
	return nil
}

// checkSlice: a slice tile is its target and default access, nothing that
// runs. Its refs resolve at plan time, where the target is looked up.
func checkSlice(name string, tc TileConf) error {
	for _, k := range []struct {
		key string
		set bool
	}{
		{"engine", tc.Engine != ""},
		{"image", tc.Image != ""},
		{"build", tc.Build != nil || tc.GitURL != ""},
		{"port", tc.Port != 0},
		{"env", len(tc.Env) > 0},
		{"domains", len(tc.Domains) > 0},
		{"volumes", len(tc.Volumes) > 0},
		{"entrypoint", tc.Entrypoint != ""},
		{"command", tc.Command != ""},
		{"schedule", tc.Schedule != ""},
		{"trigger", tc.Trigger != ""},
	} {
		if k.set {
			return fmt.Errorf("tile %s: a slice tile takes no %s; it is a database or bucket, not a container", name, k.key)
		}
	}
	if tc.ProvisionFrom == "" {
		return fmt.Errorf("tile %s: a slice tile needs provision_from: <stack>:<env>:<tile>", name)
	}
	if _, err := address.ParseTarget(tc.ProvisionFrom); err != nil {
		return fmt.Errorf("tile %s: %w", name, err)
	}
	if tc.DefaultAccess != "" && tc.DefaultAccess != tile.Read && tc.DefaultAccess != tile.Write {
		return fmt.Errorf("tile %s: default_access %q must be read or write", name, tc.DefaultAccess)
	}
	if tc.OnRemove != "" && tc.OnRemove != tile.Keep && tc.OnRemove != tile.Drop {
		return fmt.Errorf("tile %s: on_remove %q must be keep or drop", name, tc.OnRemove)
	}
	if tc.URL != "" && tc.URL != tile.Direct && tc.URL != tile.Pooled {
		return fmt.Errorf("tile %s: url %q must be direct or pooled", name, tc.URL)
	}
	if err := tile.CheckBucket(tc.VersionDays, tc.QuotaGB, tc.CORSOrigins); err != nil {
		return fmt.Errorf("tile %s: %w", name, err)
	}
	return nil
}

func checkVolume(name string, v VolumeConf) error {
	if !slug.Valid(name) {
		return fmt.Errorf("volume %q: a volume name is lower-case letters, digits and single hyphens", name)
	}
	if len(name) > volume.MaxName {
		return fmt.Errorf("volume %s: keep the name to %d characters or fewer", name, volume.MaxName)
	}
	if b := v.Backup; b != nil && !b.None {
		if _, ok := backup.NormCron(b.Schedule); !ok {
			return fmt.Errorf("volume %s: backup schedule %q is not a cron line", name, b.Schedule)
		}
		if _, err := cron.ParseStandard(b.Schedule); err != nil {
			return fmt.Errorf("volume %s: backup schedule %q is not a cron expression: %w", name, b.Schedule, err)
		}
		if b.Keep < 0 {
			return fmt.Errorf("volume %s: backup keep is 0 (everything) or more", name)
		}
	}
	if v.MaxSizeMB != nil && (*v.MaxSizeMB < 0 || *v.MaxSizeMB > 1<<30) {
		return fmt.Errorf("volume %s: max_size_mb is 1 MB to 1 PB, or 0 for no cap", name)
	}
	return nil
}

// refBodies: the ${{ ... }} bodies in a tile's env and command.
func refBodies(tc TileConf) []string {
	var out []string
	for _, v := range slices.Sorted(maps.Values(tc.Env)) {
		out = append(out, params.Refs(v)...)
	}
	return append(out, params.Refs(tc.Command)...)
}

// serverRefBodies: the ${{ ... }} bodies anywhere in a tile (build args,
// files, image, domains, proxy headers, ...), so a server param is refused
// at load and not at deploy.
func serverRefBodies(tc TileConf) []string {
	b, _ := yaml.Marshal(tc)
	return params.Refs(string(b))
}

// checkRefs: every volume line names a declared volume, a tile ref and
// depends_on name a tile of the env, slice_access a slice tile of the env,
// no cycles.
func checkRefs(env string, re ResolvedEnv) error {
	for _, n := range slices.Sorted(maps.Keys(re.Tiles)) {
		tc := re.Tiles[n]
		for _, l := range tc.Volumes {
			// host: and share: lines name no env volume; a line that does not
			// parse is tile.Validate's to report.
			m, err := tile.ParseMount(l)
			if err != nil || m.Kind != tile.MountVolume {
				continue
			}
			if _, ok := re.Volumes[m.Volume]; !ok {
				return fmt.Errorf("environment %s tile %s: volume %q is not declared under volumes", env, n, m.Volume)
			}
		}
		for _, body := range append(serverRefBodies(tc), refBodies(tc)...) {
			if r, err := params.Parse(body); err == nil && r.Kind == params.KindServerParam {
				return fmt.Errorf("environment %s tile %s: refs ${{ %s }}: server params are readable only in stackr-server.yml, never in a stack file", env, n, body)
			}
		}
		for _, body := range refBodies(tc) {
			if !strings.HasPrefix(body, "tile.") {
				continue
			}
			target, field, _ := strings.Cut(strings.TrimPrefix(body, "tile."), ".")
			tt, ok := re.Tiles[target]
			if !ok {
				return fmt.Errorf("environment %s tile %s: refs ${{ %s }}: no tile of that name in this environment", env, n, body)
			}
			if tt.Type == "slice" {
				if err := checkSliceField(env, n, body, field); err != nil {
					return err
				}
			}
		}
		for _, d := range tc.DependsOn {
			dep, _, _ := strings.Cut(d, ":")
			switch _, ok := re.Tiles[dep]; {
			case dep == n:
				return fmt.Errorf("environment %s tile %s: depends on itself", env, n)
			case !ok:
				return fmt.Errorf("environment %s tile %s: depends_on %q: no such tile in this environment", env, n, dep)
			}
		}
		seen := map[string]bool{}
		for _, a := range tc.SliceAccess {
			switch {
			case re.Tiles[a.From].Type != "slice":
				return fmt.Errorf(
					"environment %s tile %s: slice_access from %q: no slice tile of that name in this environment",
					env,
					n,
					a.From,
				)
			case seen[a.From]:
				return fmt.Errorf("environment %s tile %s: slice_access names %s twice", env, n, a.From)
			}
			seen[a.From] = true
		}
	}
	if order := topo(slices.Sorted(maps.Keys(re.Tiles)), re.Tiles); len(order) == 0 && len(re.Tiles) > 0 {
		return fmt.Errorf("environment %s: depends_on has a cycle", env)
	}
	return nil
}

// checkSliceField: a slice's outputs are the engines' names, so a name no
// engine publishes (an old uppercase one, a typo) is a plan error. The slice's
// engine is its target's, resolved later; here it is any engine's.
func checkSliceField(env, name, body, field string) error {
	var valid []string
	for _, e := range deploy.EngineNames() {
		names := deploy.OutputNames(e)
		if slices.Contains(names, field) {
			return nil
		}
		valid = append(valid, e+": "+strings.Join(names, ", "))
	}
	return fmt.Errorf("environment %s tile %s: refs ${{ %s }}: a slice has no output %q; valid: %s", env, name, body, field, strings.Join(valid, "; "))
}

// topo orders slugs so a tile follows its depends_on targets (Kahn with an
// alphabetical frontier, so it is reproducible). nil on a cycle.
func topo(slugs []string, tiles map[string]TileConf) []string {
	in := map[string]bool{}
	for _, s := range slugs {
		in[s] = true
	}
	indeg, next := map[string]int{}, map[string][]string{}
	for _, s := range slugs {
		for _, d := range tiles[s].DependsOn {
			dep, _, _ := strings.Cut(d, ":")
			if in[dep] && dep != s {
				indeg[s]++
				next[dep] = append(next[dep], s)
			}
		}
	}
	var frontier []string
	out := []string{} // ponytail: non-nil so an env with no tiles is an empty order, not a cycle
	for _, s := range slugs {
		if indeg[s] == 0 {
			frontier = append(frontier, s)
		}
	}
	for len(frontier) > 0 {
		sort.Strings(frontier)
		s := frontier[0]
		frontier = frontier[1:]
		out = append(out, s)
		for _, d := range next[s] {
			if indeg[d]--; indeg[d] == 0 {
				frontier = append(frontier, d)
			}
		}
	}
	if len(out) != len(slugs) {
		return nil
	}
	return out
}

// mergeMaps deep-merges overlay onto base: maps merge, anything else
// (lists included) replaces wholesale.
func mergeMaps(base, overlay RawMap) RawMap {
	if base == nil {
		return overlay
	}
	out := RawMap{}
	for k, v := range base {
		out[k] = v
	}
	for k, ov := range overlay {
		if bm, ok := asMap(out[k]); ok {
			if om, ok := asMap(ov); ok {
				out[k] = mergeMaps(bm, om)
				continue
			}
		}
		out[k] = ov
	}
	return out
}

func asMap(v any) (RawMap, bool) {
	switch m := v.(type) {
	case RawMap:
		return m, true
	case map[string]any:
		return RawMap(m), true
	}
	return nil, false
}

func overlayTiles(base map[string]RawMap, overlay map[string]TileNode) map[string]RawMap {
	out := map[string]RawMap{}
	for n, raw := range base {
		out[n] = raw
	}
	for n, node := range overlay {
		if node.Excluded {
			delete(out, n)
			continue
		}
		out[n] = mergeMaps(out[n], node.Raw)
	}
	return out
}

func overlayVolumes(base, overlay map[string]VolumeNode) map[string]VolumeConf {
	out := map[string]VolumeConf{}
	for n, v := range base {
		if !v.Excluded {
			out[n] = v.Conf
		}
	}
	for n, v := range overlay {
		if v.Excluded {
			delete(out, n)
			continue
		}
		out[n] = v.Conf
	}
	return out
}

// mergeEnv merges an included file's env under the main file's: the main
// file's knobs win, tiles and volumes add.
func mergeEnv(base, x EnvConf) EnvConf {
	if base.From == "" && base.Branch == "" {
		base.From, base.Branch = x.From, x.Branch
	}
	if base.Auto == nil {
		base.Auto = x.Auto
	}
	if base.Locked == nil {
		base.Locked = x.Locked
	}
	if base.Color == "" {
		base.Color = x.Color
	}
	if base.placing().IsZero() {
		base.Pin, base.Ingress, base.Exits = x.Pin, x.Ingress, x.Exits
	}
	if base.Tiles == nil {
		base.Tiles = map[string]TileNode{}
	}
	for k, v := range x.Tiles {
		if _, ok := base.Tiles[k]; !ok {
			base.Tiles[k] = v
		}
	}
	if base.Volumes == nil {
		base.Volumes = map[string]VolumeNode{}
	}
	for k, v := range x.Volumes {
		if _, ok := base.Volumes[k]; !ok {
			base.Volumes[k] = v
		}
	}
	return base
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, s := range a {
		m[s] = true
	}
	for _, s := range b {
		if !m[s] {
			return false
		}
	}
	return true
}
