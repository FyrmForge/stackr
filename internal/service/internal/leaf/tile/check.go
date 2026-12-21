package tile

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robfig/cron/v3"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/address"
	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The kinds. service builds from git, image runs a pulled image, operated
// is an instance whose definition comes from its engine. cron and function
// are run-to-completion tiles: built from git or run from an image, they
// keep no container up; a schedule (cron) or a trigger (function) runs one.
// slice is one database or bucket cut from an operated tile (DECIDE 194): no
// container, its consumers bind to it.
const (
	Service  = "service"
	Image    = "image"
	Operated = "operated"
	Cron     = "cron"
	Function = "function"
	Slice    = "slice"
)

// Slice access words; a slice's default_access is one, "" = Write.
const (
	Read  = "read"
	Write = "write"
)

// on_remove words: what a slice tile going does to its data; nil = Keep.
const (
	Keep = "keep"
	Drop = "drop"
)

// A postgres slice's url setting: what its url, host and port outputs point
// at; nil = Direct.
const (
	Direct = "direct"
	Pooled = "pooled"
)

// RunToCompletion: the kind's deploy stops at the artifact and a run starts
// the container (runpolicy's KeepAlive false).
func RunToCompletion(kind string) bool { return kind == Cron || kind == Function }

// Builds: the tile's artifact is a git build (a service, or a run kind with
// a git_url). The rest pull an image.
func Builds(t store.Tile) bool {
	return t.Kind == Service || (RunToCompletion(t.Kind) && t.GitURL != "")
}

// Pulls: the tile's artifact is a registry image it names (an image tile,
// or a run kind with an image). Operated pulls its engine's, not this.
func Pulls(t store.Tile) bool {
	return t.Kind == Image || (RunToCompletion(t.Kind) && t.GitURL == "")
}

// Function triggers.
const (
	Manual   = "manual"
	OnDeploy = "on_deploy"
)

// DefaultTimeout is a run's timeout when the row says 0 (stackconf: 0 = 30).
const DefaultTimeout = 30

// field is one request key and whether a row carries it.
type field struct {
	key string
	set func(t *store.Tile) bool
}

func str(f func(t *store.Tile) string) func(t *store.Tile) bool {
	return func(t *store.Tile) bool { return strings.TrimSpace(f(t)) != "" }
}

func obj(f func(t *store.Tile) string) func(t *store.Tile) bool {
	return func(t *store.Tile) bool {
		s := strings.TrimSpace(f(t))
		return s != "" && s != "{}"
	}
}

var fields = []field{
	{"git_url", str(func(t *store.Tile) string { return t.GitURL })},
	{"branch", str(func(t *store.Tile) string { return t.GitBranch })},
	{"dockerfile", str(func(t *store.Tile) string { return t.DockerfilePath })},
	{"build_context", str(func(t *store.Tile) string { return t.BuildContext })},
	{"build_args", obj(func(t *store.Tile) string { return t.BuildArgs })},
	{"build_internet", str(func(t *store.Tile) string { return t.BuildInternet })},
	{"watch_paths", str(func(t *store.Tile) string { return t.WatchPaths })},
	{"image", str(func(t *store.Tile) string { return t.ImageRef })},
	{"update_policy", func(t *store.Tile) bool { return t.UpdatePolicy == "auto" }},
	{"tag_policy", str(func(t *store.Tile) string { return t.TagPolicy })},
	{"entrypoint", str(func(t *store.Tile) string { return t.Entrypoint })},
	{"command", str(func(t *store.Tile) string { return t.Command })},
	{"port", func(t *store.Tile) bool { return t.ContainerPort != 0 }},
	{"published_ports", str(func(t *store.Tile) string { return t.PublishedPorts })},
	{"published_allow", str(func(t *store.Tile) string { return t.PublishedAllow })},
	{"endpoint_protocol", str(func(t *store.Tile) string { return t.EndpointProtocol })},
	{"health.http", func(t *store.Tile) bool {
		return t.HealthHTTPPath != "" || t.HealthHTTPStatus != 0 || t.HealthHTTPIntervalS != 0 ||
			t.HealthHTTPTimeoutS != 0 || t.HealthHTTPRetries != 0
	}},
	{"health.exec", func(t *store.Tile) bool {
		return t.HealthExecCmd != "" || t.HealthExecIntervalS != 0 || t.HealthExecTimeoutS != 0 ||
			t.HealthExecRetries != 0 || t.HealthExecStartPeriodS != 0
	}},
	{"user", str(func(t *store.Tile) string { return t.User })},
	{"privileged", func(t *store.Tile) bool { return t.Privileged }},
	{"devices", str(func(t *store.Tile) string { return t.Devices })},
	{"lan", str(func(t *store.Tile) string { return t.Lan })},
	{"internet", str(func(t *store.Tile) string { return t.Internet })},
	{"host_network", func(t *store.Tile) bool { return t.HostNetwork }},
	{"files", str(func(t *store.Tile) string { return t.Files })},
	{"volumes", str(func(t *store.Tile) string { return t.Volumes })},
	{"depends_on", str(func(t *store.Tile) string { return t.DependsOn })},
	{"shared_net", str(func(t *store.Tile) string { return t.SharedNet })},
	{"replicas", func(t *store.Tile) bool { return t.Replicas > 1 }},
	{"env", obj(func(t *store.Tile) string { return t.EnvJSON })},
	{"limits", func(t *store.Tile) bool { return t.CPULimit != 0 || t.MemLimitMB != 0 }},
	{"shm_size_mb", func(t *store.Tile) bool { return t.ShmSizeMB != 0 }},
	{"schedule", str(func(t *store.Tile) string { return t.Schedule })},
	{"trigger", str(func(t *store.Tile) string { return t.Trigger })},
	{"paused", func(t *store.Tile) bool { return t.Paused }},
	{"timeout_minutes", func(t *store.Tile) bool { return t.TimeoutMinutes != 0 }},
	{"provision_from", func(t *store.Tile) bool { return t.ProvisionFrom != nil }},
	{"default_access", func(t *store.Tile) bool { return t.DefaultAccess != nil }},
	{"on_remove", func(t *store.Tile) bool { return t.OnRemove != nil }},
	{"slice_access", func(t *store.Tile) bool { return len(t.SliceAccess) > 0 }},
	{"version_days", func(t *store.Tile) bool { return t.VersionDays != nil }},
	{"quota_gb", func(t *store.Tile) bool { return t.QuotaGB != nil }},
	{"cors_origins", func(t *store.Tile) bool { return len(t.CORSOrigins) > 0 }},
	{"extensions", func(t *store.Tile) bool { return len(t.Extensions) > 0 }},
	{"url", func(t *store.Tile) bool { return t.SliceURL != nil }},
}

// refusals are the kind refusals tilelifecycle words itself; any other key
// gets "<kind> tiles do not take <key>".
var refusals = map[string]string{
	"schedule":       "schedule applies to cron tiles only",
	"trigger":        "run_on_deploy applies to function tiles only",
	"paused":         "only cron tiles have a schedule to pause",
	"entrypoint":     "entrypoint does not apply to %s tiles",
	"command":        "command does not apply to %s tiles",
	"port":           "%s tiles have no endpoint; port does not apply",
	"user":           "user applies to service tiles only",
	"privileged":     "privileged applies to service tiles only",
	"devices":        "devices apply to service tiles only",
	"lan":            "lan applies to service and image tiles only",
	"host_network":   "network: host applies to service and image tiles only",
	"health.http":    "health.http runs on service and image tiles",
	"health.exec":    "health.exec runs on service and image tiles",
	"provision_from": "provision_from applies to slice tiles only",
	"default_access": "default_access applies to slice tiles only",
	"on_remove":      "on_remove applies to slice tiles only",
	"slice_access":   "slice_access does not apply to %s tiles",
	"version_days":   "version_days applies to slice tiles only",
	"quota_gb":       "quota_gb applies to slice tiles only",
	"cors_origins":   "cors_origins applies to slice tiles only",
	"extensions":     "extensions apply to slice tiles only",
	"url":            "url applies to slice tiles only",
}

func refuse(kind, key string) error {
	if kind == "operated" && key == "replicas" {
		return errs.Invalidf(key, "operated tiles do not take replicas. For postgres copies, list nodes under standbys:")
	}
	if msg, ok := refusals[key]; ok {
		if strings.Contains(msg, "%s") {
			return errs.Invalidf(key, msg, kind)
		}
		return errs.Invalidf(key, "%s", msg)
	}
	return errs.Invalidf(key, "%s tiles do not take %s", kind, key)
}

func keys(ks ...[]string) map[string]bool {
	m := map[string]bool{}
	for _, k := range ks {
		for _, s := range k {
			m[s] = true
		}
	}
	return m
}

var (
	buildKeys = []string{"git_url", "branch", "dockerfile", "build_context", "build_args", "build_internet", "watch_paths"}
	watchKeys = []string{"image", "update_policy", "tag_policy"}
	runKeys   = []string{
		"entrypoint",
		"command",
		"port",
		"published_ports",
		"published_allow",
		"endpoint_protocol",
		"health.http",
		"health.exec",
		"user",
		"privileged",
		"devices",
		"lan",
		"internet",
		"host_network",
		"files",
		"volumes",
		"depends_on",
		"shared_net",
		"replicas",
		"env",
		"limits",
		"shm_size_mb",
	}
	// oneShotKeys: what a run-to-completion container takes. No endpoint, no
	// health gate, one container; the source is a git build or an image.
	oneShotKeys = []string{
		"image",
		"entrypoint",
		"command",
		"timeout_minutes",
		"internet",
		"files",
		"volumes",
		"depends_on",
		"shared_net",
		"env",
		"limits",
		"shm_size_mb",
	}
)

// Carries is B26: the one whitelist of what each kind may carry. Restart
// policy is base, every kind has it. An operated instance's image, command,
// port and volumes come from its engine; the row carries only the knobs
// the engine leaves open (an image override, env, limits, published ports).
var Carries = map[string]map[string]bool{
	Service:  keys(buildKeys, runKeys, []string{"slice_access"}),
	Image:    keys(watchKeys, runKeys, []string{"slice_access"}),
	Operated: keys([]string{"image", "env", "limits", "shm_size_mb", "published_ports", "published_allow", "internet"}),
	Cron:     keys(buildKeys, oneShotKeys, []string{"schedule", "paused", "slice_access"}),
	Function: keys(buildKeys, oneShotKeys, []string{"trigger", "slice_access"}),
	Slice:    keys([]string{"provision_from", "default_access", "on_remove", "version_days", "quota_gb", "cors_origins", "url", "extensions"}),
}

// Validate is one gate over the finished row, create and update alike; every
// refused field at once (errors.Join), each field's first reason. It also
// normalises in place: update_policy "" → manual,
// restart folded to its canonical word, replicas 0 → 1, empty JSON → {},
// a build's branch, dockerfile and context to main, Dockerfile and ".".
// The promote plan validates the row it builds from the file the same way,
// so a stored default never reads as a change.
func Validate(t *store.Tile) error {
	// the health lead values are stored trimmed, so a padded path never
	// reaches Caddy and a blank cmd is no check
	t.HealthHTTPPath = strings.TrimSpace(t.HealthHTTPPath)
	t.HealthExecCmd = strings.TrimSpace(t.HealthExecCmd)
	allowed, ok := Carries[t.Kind]
	if !ok {
		return errs.Invalidf("kind", "kind must be service, image, operated, cron, function or slice")
	}
	var bad []error
	add := func(err error) {
		if err != nil {
			bad = append(bad, err)
		}
	}
	for _, f := range fields {
		if f.set(t) && !allowed[f.key] {
			add(refuse(t.Kind, f.key))
		}
	}
	switch t.Kind {
	case Service:
		if t.GitURL == "" {
			add(errs.Invalidf("git_url", "Give the Git URL to build from."))
		} else if !gitURL.MatchString(t.GitURL) {
			add(errs.Invalidf("git_url", badGitURL))
		}
	case Image:
		if t.ImageRef == "" {
			add(errs.Invalidf("image", "Give an image to run, or a Git URL to build instead."))
		}
	case Cron, Function:
		add(checkRun(t))
	case Slice:
		add(checkSlice(t))
	}
	if Builds(*t) {
		if t.GitBranch == "" {
			t.GitBranch = "main"
		}
		if t.DockerfilePath == "" {
			t.DockerfilePath = "Dockerfile"
		}
		if t.BuildContext == "" {
			t.BuildContext = "."
		}
	}
	for _, a := range t.SliceAccess {
		switch {
		case !slug.Valid(a.From):
			add(errs.Invalidf("slice_access", "from %q is not a slice tile slug", a.From))
		case a.Access != Read && a.Access != Write:
			add(errs.Invalidf("slice_access", "%s: access must be read or write", a.From))
		}
	}
	if t.ImageRef != "" && !registry.ValidRef(t.ImageRef) {
		add(errs.Invalidf("image", "Not an image reference: use a name and tag, like nginx:1.27."))
	}
	if !registry.ValidTagPolicy(t.TagPolicy) {
		add(errs.Invalidf("tag_policy", "Use a version rule: ^1.2, ~1.2, 1.2 or *, with an optional semver in front."))
	}
	if t.UpdatePolicy == "" {
		t.UpdatePolicy = "manual"
	}
	if t.UpdatePolicy != "manual" && t.UpdatePolicy != "auto" {
		add(errs.Invalidf("update_policy", "Pick manual or auto."))
	}
	if rp, ok := canonRestart(t.RestartPolicy); ok {
		t.RestartPolicy = rp
	} else {
		add(errs.Invalidf("restart", "Pick always, on-failure or no."))
	}
	if p := t.EndpointProtocol; p != "" && p != "http" && p != "https" && p != "tcp" {
		add(errs.Invalidf("endpoint_protocol", "Use http, https or tcp."))
	}
	if p := t.HealthHTTPPath; p != "" && !strings.HasPrefix(p, "/") {
		add(errs.Invalidf("health.http.path", "Start the path with /, like /healthz."))
	} else if _, err := url.Parse(p); err != nil {
		add(errs.Invalidf("health.http.path", "That is not a valid path, check any %% sign."))
	}
	if st := t.HealthHTTPStatus; st != 0 && (st < 1 || st > 5) && (st < 200 || st > 599) {
		add(errs.Invalidf("health.http.status", "use a status code like 200 or a class like 2xx"))
	}
	if t.HealthHTTPPath == "" && (t.HealthHTTPStatus != 0 || t.HealthHTTPIntervalS != 0 ||
		t.HealthHTTPTimeoutS != 0 || t.HealthHTTPRetries != 0) {
		add(errs.Invalidf("health.http.path", "health.http needs a path"))
	}
	if t.HealthExecCmd == "" && (t.HealthExecIntervalS != 0 || t.HealthExecTimeoutS != 0 ||
		t.HealthExecRetries != 0 || t.HealthExecStartPeriodS != 0) {
		add(errs.Invalidf("health.exec.cmd", "health.exec needs a cmd"))
	}
	for _, n := range []struct {
		key string
		bad bool
		msg string
	}{
		{"limits.cpu", t.CPULimit < 0, "Use 0 or more; 0 is no limit."},
		{"limits.memory_mb", t.MemLimitMB < 0, "Use 0 or more; 0 is no limit."},
		{"shm_size_mb", t.ShmSizeMB < 0, "Use 0 or more."},
		{"health.http.interval", t.HealthHTTPIntervalS < 0, "Use 0 or more."},
		{"health.http.interval", t.HealthHTTPIntervalS > 86400, "Use 86400 or less."},
		{"health.http.timeout", t.HealthHTTPTimeoutS < 0, "Use 0 or more."},
		{"health.http.timeout", t.HealthHTTPTimeoutS > 86400, "Use 86400 or less."},
		{"health.http.retries", t.HealthHTTPRetries < 0, "Use 0 or more."},
		{"health.http.retries", t.HealthHTTPRetries > 100, "Use 100 or less."},
		{"health.exec.interval", t.HealthExecIntervalS < 0, "Use 0 or more."},
		{"health.exec.interval", t.HealthExecIntervalS > 86400, "Use 86400 or less."},
		{"health.exec.timeout", t.HealthExecTimeoutS < 0, "Use 0 or more."},
		{"health.exec.timeout", t.HealthExecTimeoutS > 86400, "Use 86400 or less."},
		{"health.exec.retries", t.HealthExecRetries < 0, "Use 0 or more."},
		{"health.exec.retries", t.HealthExecRetries > 100, "Use 100 or less."},
		{"health.exec.start_period", t.HealthExecStartPeriodS < 0, "Use 0 or more."},
		{"health.exec.start_period", t.HealthExecStartPeriodS > 86400, "Use 86400 or less."},
		{"replicas", t.Replicas < 0, "Use a whole number, 1 or more."},
		{"timeout_minutes", t.TimeoutMinutes < 0, "Use 0 or more."},
		{"port", t.ContainerPort < 0 || t.ContainerPort > 65535, "Use a port from 1 to 65535."},
	} {
		if n.bad {
			add(errs.Invalidf(n.key, "%s", n.msg))
		}
	}
	if t.Replicas == 0 {
		t.Replicas = 1
	}
	if t.Replicas > 1 && strings.TrimSpace(t.Volumes) != "" {
		add(errs.Invalidf("replicas", "A tile with a volume runs one replica: two writers on one volume corrupt it."))
	}
	if t.Replicas > 1 && !t.HostNetwork && len(Lines(t.PublishedPorts)) > 0 {
		add(errs.Invalidf("replicas", "A tile with a server port runs one replica: two replicas cannot bind the same port."))
	}
	if t.HostNetwork {
		if t.Replicas > 1 {
			add(errs.Invalidf("replicas", "A tile on the host network runs one replica."))
		}
		if strings.TrimSpace(t.PublishedPorts) != "" {
			add(errs.Invalidf("published_ports", "On the host network the tile binds the server's ports itself: leave server ports empty."))
		}
		if strings.TrimSpace(t.PublishedAllow) != "" {
			add(errs.Invalidf("published_allow", "On the host network the tile binds the server's ports itself: leave the port sources empty."))
		}
		if strings.TrimSpace(t.Lan) != "" {
			add(errs.Invalidf("lan", "On the host network the tile already reaches the whole LAN: leave LAN access empty."))
		}
		if t.Internet != "" {
			add(errs.Invalidf("internet", "On the host network the firewall rules do not reach the tile: leave internet access empty."))
		}
	}
	if t.BuildInternet != "" && t.BuildInternet != "open" && t.BuildInternet != "none" {
		add(errs.Invalidf("build_internet", "Use open or none, or leave it empty."))
	}
	if t.Internet != "" && t.Internet != "open" && t.Internet != "none" {
		add(errs.Invalidf("internet", "Use open or none, or leave it empty to inherit."))
	}
	add(checkLists(t))
	return errors.Join(bad...)
}

// checkRun: a cron or function builds from git or runs an image, exactly
// one; a cron's schedule parses; a function's trigger is a known word.
// Normalises trigger "" → manual and timeout 0 → the default.
func checkRun(t *store.Tile) error {
	switch {
	case t.GitURL != "" && t.ImageRef != "":
		return errs.Invalidf("image", "Set a Git URL or an image, not both.")
	case t.GitURL == "" && t.ImageRef == "":
		return errs.Invalidf("git_url", "Set a Git URL to build from or an image to run.")
	case t.GitURL != "" && !gitURL.MatchString(t.GitURL):
		return errs.Invalidf("git_url", badGitURL)
	}
	if t.TimeoutMinutes == 0 {
		t.TimeoutMinutes = DefaultTimeout
	}
	if t.Kind == Cron {
		if strings.TrimSpace(t.Schedule) == "" {
			return errs.Invalidf("schedule", "Give the cron a schedule, like 0 3 * * *.")
		}
		if _, err := cron.ParseStandard(t.Schedule); err != nil {
			return errs.Invalidf("schedule", "Not a cron schedule. Use five fields, like 0 3 * * * for 03:00 every day.")
		}
		return nil
	}
	if t.Trigger == "" {
		t.Trigger = Manual
	}
	if t.Trigger != Manual && t.Trigger != OnDeploy {
		return errs.Invalidf("trigger", "Pick manually or on every deploy.")
	}
	return nil
}

// checkSlice: a slice names its target; default_access is read or write,
// on_remove keep or drop, url direct or pooled. Normalises default_access
// nil → write, on_remove nil → keep and url nil → direct. The target's refs resolve at plan
// time (flow/promote), so only the shape is checked here.
func checkSlice(t *store.Tile) error {
	if t.ProvisionFrom == nil || strings.TrimSpace(*t.ProvisionFrom) == "" {
		return errs.Invalidf("provision_from", "a slice needs provision_from: <stack>:<env>:<tile>")
	}
	if _, err := address.ParseTarget(*t.ProvisionFrom); err != nil {
		return err
	}
	if t.DefaultAccess == nil {
		w := Write
		t.DefaultAccess = &w
	}
	if *t.DefaultAccess != Read && *t.DefaultAccess != Write {
		return errs.Invalidf("default_access", "default_access must be read or write")
	}
	if t.OnRemove == nil {
		k := Keep
		t.OnRemove = &k
	}
	if *t.OnRemove != Keep && *t.OnRemove != Drop {
		return errs.Invalidf("on_remove", "on_remove must be keep or drop")
	}
	if t.SliceURL == nil {
		d := Direct
		t.SliceURL = &d
	}
	if *t.SliceURL != Direct && *t.SliceURL != Pooled {
		return errs.Invalidf("url", "url must be direct or pooled")
	}
	return CheckBucket(t.VersionDays, t.QuotaGB, t.CORSOrigins)
}

// MaxQuotaGB keeps quota_gb in bytes well inside an int64 (1 PiB).
const MaxQuotaGB = 1 << 20

// CheckBucket is the shape of a bucket slice's protection settings: they
// reach a bucket only, but which engine the target is resolves at deploy.
func CheckBucket(versionDays, quotaGB *int, cors []string) error {
	if versionDays != nil && (*versionDays < 0 || *versionDays > 3650) {
		return errs.Invalidf("version_days", "version_days is 0 (versioning off) to 3650")
	}
	if quotaGB != nil && (*quotaGB < 0 || *quotaGB > MaxQuotaGB) {
		return errs.Invalidf("quota_gb", "quota_gb is 0 (no cap) to %d", MaxQuotaGB)
	}
	for _, o := range cors {
		if u, err := url.Parse(o); o != "*" && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "") {
			return errs.Invalidf("cors_origins", "cors_origins: %q is not an origin like https://app.example.com", o)
		}
	}
	return nil
}

// gitURL is a repository on any host, https or scp-like ssh: which
// connection clones it is the clone's to say.
var gitURL = regexp.MustCompile(`^(https://[A-Za-z0-9.-]+(:[0-9]+)?/|[A-Za-z0-9_.-]+@[A-Za-z0-9.-]+:)[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)+$`)

const badGitURL = "Use a repository URL: https://host/owner/repo or user@host:owner/repo."

// canonRestart folds the spellings of the same policy: "", always and
// unless-stopped are all "always".
func canonRestart(v string) (string, bool) {
	switch v {
	case "", "always", "unless-stopped":
		return "always", true
	case "on-failure", "no":
		return v, true
	}
	return v, false
}

// checkLists: each list's first bad line, every list at once.
func checkLists(t *store.Tile) error {
	var bad []error
	for _, blob := range []struct {
		key string
		v   *string
	}{
		{"env", &t.EnvJSON},
		{"build_args", &t.BuildArgs},
	} {
		if strings.TrimSpace(*blob.v) == "" {
			*blob.v = "{}"
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(*blob.v), &m); err != nil {
			bad = append(bad, errs.Invalidf(blob.key, "%s must be a map of names to strings", blob.key))
			continue
		}
		if blob.key == "env" {
			var names []string
			for _, k := range slices.Sorted(maps.Keys(m)) {
				if !slug.ValidEnvKey(k) {
					names = append(names, k)
				}
			}
			switch len(names) {
			case 0:
			case 1:
				bad = append(bad, errs.Invalidf("env", "%s is not a variable name. Use letters, digits and _, and start with a letter or _.", names[0]))
			default:
				bad = append(bad, errs.Invalidf("env", "%s are not variable names. Use letters, digits and _, and start with a letter or _.", strings.Join(names, ", ")))
			}
		}
	}
	bad = append(bad, checkMounts(t.Volumes)...)
	bad = append(bad, checkAllow(t)...)
	for _, list := range []struct {
		key   string
		v     string
		parse func(string) error
	}{
		{"files", t.Files, func(l string) error {
			_, _, err := ParseFileMount(l)
			return err
		}},
		{"devices", t.Devices, func(l string) error {
			_, err := ParseDevice(l)
			return err
		}},
		{"depends_on", t.DependsOn, func(l string) error {
			_, _, err := ParseDep(l)
			return err
		}},
		{"published_ports", t.PublishedPorts, parsePorts},
		{"lan", t.Lan, func(l string) error {
			_, err := ParseLAN(l)
			return err
		}},
	} {
		for _, l := range Lines(list.v) {
			if err := list.parse(l); err != nil {
				bad = append(bad, errs.Invalidf(list.key, "%s.", err.Error()))
				break
			}
		}
	}
	return errors.Join(bad...)
}

// checkAllow: published_allow is a port source list (allowlist.Parse), for
// a tile with server ports. IPv6 is refused: server ports bind IPv4 only and
// stackr writes no IPv6 rules (IPv6 parts of a param value are skipped at render).
func checkAllow(t *store.Tile) []error {
	lines := Lines(t.PublishedAllow)
	if len(lines) == 0 || t.HostNetwork {
		return nil
	}
	if len(Lines(t.PublishedPorts)) == 0 {
		return []error{errs.Invalidf("published_allow", "The tile has no server ports: add one before limiting who may reach it.")}
	}
	_, prefixes, _, err := allowlist.Parse(lines)
	if err != nil {
		return []error{errs.Invalidf("published_allow", "%s.", err.Error())}
	}
	for _, p := range prefixes {
		if !p.Addr().Is4() {
			return []error{errs.Invalidf("published_allow", "%s is IPv6: server ports take IPv4 sources only.", p)}
		}
	}
	return nil
}

// Lines is the tile-column list convention: one item per line, blanks dropped.
func Lines(s string) []string {
	out := []string{}
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Mount kinds: where a volume line's source lives.
const (
	MountVolume = "volume" // a named volume of the env
	MountHost   = "host"   // a path on the server, needs an admin's grant
	MountShare  = "share"  // a sub path of an org's network share
)

// Mount is one parsed volumes line.
type Mount struct {
	Kind   string
	Volume string // MountVolume: the volume slug
	Host   string // MountHost: the absolute host path
	Share  string // MountShare: the share slug
	Sub    string // MountShare: the path inside the share, "" = its root
	Path   string // the absolute container path
	RO     bool
}

// ParseMount: "volume:/abs[:ro]", "host:/host/path:/abs[:ro]" or
// "share:slug/sub:/abs[:ro]". A line whose first word is "host" with a
// second absolute path, or "share" with a relative source, is the long form;
// "host:/abs" stays a volume named host. The container path is never "/".
// A refusal is one plain sentence per mistake, no closing period: the
// Storage row's half-filled rows ("data:", ":/data") read as such.
func ParseMount(l string) (Mount, error) {
	parts := strings.Split(l, ":")
	m := Mount{Kind: MountVolume}
	rest, what := parts[1:], parts[0] // what: the source, as a refusal names it
	notMount := errs.Invalidf("", "%q is not a mount. Write volume:/path, host:/host/path:/path or share:name/sub:/path, each with :ro for read-only", l)
	switch {
	case len(parts) >= 3 && parts[0] == "host" && path.IsAbs(parts[2]):
		m.Kind = MountHost
		// A "," would split the line apart in the host access ask text.
		if strings.Contains(l, ",") || !cleanAbs(parts[1]) {
			return m, errs.Invalidf("", "%q: the host path is absolute, with no .. or // and no commas", l)
		}
		m.Host, rest, what = parts[1], parts[2:], parts[1]
	case len(parts) >= 3 && parts[0] == "share" && !path.IsAbs(parts[1]):
		m.Kind = MountShare
		name, sub, _ := strings.Cut(parts[1], "/")
		if !slug.Valid(name) || strings.HasPrefix(sub, "/") || hasDotDot(sub) {
			return m, errs.Invalidf("", "%q is not a share mount. Write share:name/sub/path:/container/path, with :ro for read-only", l)
		}
		m.Share, m.Sub, rest, what = name, path.Clean("/" + sub)[1:], parts[2:], "share "+name
	case len(parts) >= 2 && parts[0] == "" && parts[1] != "":
		return m, errs.Invalidf("", "Pick a volume for %s", parts[1])
	default:
		if len(parts) < 2 || !slug.Valid(parts[0]) {
			return m, notMount
		}
		m.Volume = parts[0]
	}
	switch {
	case len(rest) < 1 || len(rest) > 2 || (len(rest) == 2 && rest[1] != "ro"):
		return m, notMount
	case rest[0] == "":
		return m, errs.Invalidf("", "Add a path for %s", what)
	case !path.IsAbs(rest[0]):
		return m, errs.Invalidf("", "Start the path for %s with /", what)
	case path.Clean(rest[0]) == "/":
		return m, errs.Invalidf("", "Mount %s at a path under /, not at / itself", what)
	}
	m.Path, m.RO = rest[0], len(rest) == 2
	return m, nil
}

// checkMounts is every refused volumes line, each with its line (1-based,
// as Lines counts them): a line that does not parse, and a container path a
// line before it already took (Docker refuses two mounts on one path).
func checkMounts(v string) []error {
	var bad []error
	taken := map[string]bool{}
	for i, l := range Lines(v) {
		m, err := ParseMount(l)
		switch p := path.Clean(m.Path); {
		case err != nil:
			bad = append(bad, errs.Invalid{Field: "volumes", Line: i + 1, Msg: err.Error() + "."})
		case taken[p]:
			bad = append(bad, errs.Invalid{Field: "volumes", Line: i + 1, Msg: "Two mounts use " + p + ". Give each its own path."})
		default:
			taken[p] = true
		}
	}
	return bad
}

// cleanAbs: an absolute path already in its cleaned form.
func cleanAbs(p string) bool { return path.IsAbs(p) && path.Clean(p) == p }

func hasDotDot(p string) bool {
	for _, e := range strings.Split(p, "/") {
		if e == ".." {
			return true
		}
	}
	return false
}

// ParsePort: "host:container[/udp]", both 1-65535; proto is "tcp" or "udp".
func ParsePort(l string) (host, cont int, proto string, err error) {
	h, c, ok := strings.Cut(l, ":")
	c, proto, _ = strings.Cut(c, "/")
	if proto == "" {
		proto = "tcp"
	}
	if !ok || !port(h) || !port(c) || (proto != "tcp" && proto != "udp") {
		return 0, 0, "", fmt.Errorf("%q: want hostport:containerport[/udp]", l)
	}
	host, _ = strconv.Atoi(h)
	cont, _ = strconv.Atoi(c)
	return host, cont, proto, nil
}

// LANRule is one parsed lan line: an IPv4 address or range (Net is masked,
// 0.0.0.0/0 included), optionally narrowed to one port (0 = every port).
type LANRule struct {
	Net  netip.Prefix
	Port int
}

// String is the normalized line: the masked range (a single address bare),
// then ":port".
func (r LANRule) String() string {
	s := r.Net.String()
	if r.Net.IsSingleIP() {
		s = r.Net.Addr().String()
	}
	if r.Port != 0 {
		s += ":" + strconv.Itoa(r.Port)
	}
	return s
}

// ParseLAN: "<ip|cidr>[:port]" (port 1-65535); the range is stored masked.
func ParseLAN(l string) (LANRule, error) {
	bad := fmt.Errorf("%q: want an IP or CIDR with an optional :port", l)
	net, p, hasPort := l, "", false
	if _, ok := lanNet(l); !ok {
		if i := strings.LastIndex(l, ":"); i >= 0 {
			net, p, hasPort = l[:i], l[i+1:], true
		}
	}
	var r LANRule
	var ok bool
	if r.Net, ok = lanNet(net); !ok {
		return r, bad
	}
	if !r.Net.Addr().Is4() {
		return r, fmt.Errorf("%q: lan takes IPv4 addresses only", l)
	}
	r.Net = r.Net.Masked()
	if hasPort {
		if !port(p) {
			return r, bad
		}
		r.Port, _ = strconv.Atoi(p)
	}
	return r, nil
}

// lanNet reads an IP (as its single-address prefix) or a CIDR.
func lanNet(s string) (netip.Prefix, bool) {
	if pf, err := netip.ParsePrefix(s); err == nil {
		return pf, true
	}
	a, err := netip.ParseAddr(s)
	return netip.PrefixFrom(a, a.BitLen()), err == nil
}

func parsePorts(l string) error {
	_, _, _, err := ParsePort(l)
	return err
}

func port(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n < 65536
}

// ParseDevice: "host[:container[:perms]]"; container defaults to host,
// perms to rwm; both paths absolute.
func ParseDevice(l string) (docker.Device, error) {
	parts := strings.Split(l, ":")
	d := docker.Device{Host: parts[0], Container: parts[0], Perms: "rwm"}
	if len(parts) > 1 && parts[1] != "" {
		d.Container = parts[1]
	}
	if len(parts) > 2 {
		d.Perms = parts[2]
	}
	if len(parts) > 3 || strings.Contains(l, ",") || !path.IsAbs(d.Host) || !path.IsAbs(d.Container) ||
		d.Perms == "" || strings.Trim(d.Perms, "rwm") != "" {
		return d, fmt.Errorf("%q: want /dev/host[:/dev/container[:rwm]], no commas", l)
	}
	return d, nil
}

// ParseFileMount: "repo/path:/container/path[:template]". The source is
// repo-relative: no "..", not absolute, not ".".
func ParseFileMount(l string) (src, dst string, err error) {
	parts := strings.Split(l, ":")
	if len(parts) < 2 || len(parts) > 3 || (len(parts) == 3 && parts[2] != "template") {
		return "", "", fmt.Errorf("%q is not a file line: write repo/path:/container/path, with :template to fill in variables", l)
	}
	src, dst = path.Clean(parts[0]), parts[1]
	if src == "." || path.IsAbs(src) || src == ".." || strings.HasPrefix(src, "../") || !path.IsAbs(dst) {
		return "", "", fmt.Errorf("%q: the source is a path inside the repo, the target an absolute path", l)
	}
	return src, dst, nil
}

// ParseDep: "slug" or "slug:condition"; bare means started.
func ParseDep(l string) (slugName, cond string, err error) {
	slugName, cond, _ = strings.Cut(l, ":")
	if cond == "" {
		cond = "started"
	}
	if !slug.Valid(slugName) || (cond != "started" && cond != "healthy" && cond != "completed") {
		return "", "", fmt.Errorf("%q: want tile[:started|healthy|completed]", l)
	}
	return slugName, cond, nil
}
