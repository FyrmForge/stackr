// Package docker wraps the Docker daemon. It is the only place the Docker SDK
// is imported, and no SDK type appears in a signature here. It takes resolved
// specs and returns Docker's own words: it reads no row, decides no status and
// chooses no default of its own.
package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/client"
)

// LabelManaged is the only label this package owns: every container it
// creates carries it, so a sweep can find its own droppings.
const LabelManaged = "stackr.managed"

// LabelSystem marks a container that belongs to stackr itself (its value is
// the role). With the tile label it is one of the two owners the router's gate
// asks for; a container with neither is refused.
const LabelSystem = "stackr.system"

// System is a copy of labels with the system owner role added. Use it where
// a spec from the installer is run, so the installer's own stamp is unchanged.
func System(labels map[string]string, role string) map[string]string {
	out := map[string]string{LabelSystem: role}
	for k, v := range labels {
		out[k] = v
	}
	return out
}

// ContainerSpec is a resolved container: every value is final, nothing here
// is looked up, defaulted from a row, or validated against a domain rule.
type ContainerSpec struct {
	// DNS are the upstream resolvers of Docker's embedded DNS (docker run --dns).
	DNS   []string
	Name  string
	Image string   // by digest when the caller pins one
	Cmd   []string // override image CMD (nil = image default)
	// Entrypoint overrides the image ENTRYPOINT (nil = image default).
	Entrypoint []string
	Env        []string          // KEY=VALUE
	Labels     map[string]string //
	Volumes    []string          // "name-or-hostpath:/container/path[:ro]"
	// Mounts are named-volume mounts, the only way to mount one file or
	// folder of a volume (Subpath; needs Docker 26).
	Mounts []Mount
	Ports  map[string]string // host[/udp] -> container[/udp] (published)
	// AnyIP publishes Ports on every host address, IPv6 included (the
	// proxy); unset binds IPv4 only.
	AnyIP    bool
	Networks []NetAttach // every network, joined at create
	// HostNetwork runs in the host's network namespace; Networks and Ports
	// are ignored (the proxy and stackrd itself).
	HostNetwork bool
	// DisableNetwork gives the container only its own loopback device.
	DisableNetwork bool `json:",omitempty"`
	// PidHost runs in the host's PID namespace (the host helper).
	PidHost    bool
	CapAdd     []string // e.g. NET_ADMIN
	ExtraHosts []string // "name:ip" or "name:host-gateway"
	CapDrop    []string // e.g. NET_RAW
	CPULimit   float64  // cores, 0 = unlimited
	MemLimitMB int      // MB, 0 = unlimited
	PidsLimit  int64    // processes and threads, 0 = unlimited

	User       string   // "uid[:gid]" ("" = image default)
	ShmSizeMB  int      // 0 = docker default (64MB)
	Privileged bool     // the caller gates who may set it
	Devices    []Device // already parsed
	// Restart is docker's word: no | always | on-failure | unless-stopped.
	// "" = docker's default (no).
	// extract: dropped RestartAlways bool + NormalizeRestart, belongs in leaf/tile.
	Restart string

	// Hardening, all off by default. NoNewPrivileges is the no-new-privileges
	// security option, ReadOnlyRoot a read only root file system, Tmpfs
	// writable memory file systems by path ("/tmp" -> "size=64m").
	NoNewPrivileges bool              `json:",omitempty"`
	ReadOnlyRoot    bool              `json:",omitempty"`
	Tmpfs           map[string]string `json:",omitempty"`

	// Docker-native HEALTHCHECK, run as CMD (argv) for plain words, else as
	// CMD-SHELL (see healthTest). Empty HealthCmd = none.
	// Zero values are docker's defaults.
	// extract: dropped the 5s interval default (docker's is 30s, the deploy
	// gate waits on the first check), belongs in flow/deploy spec build.
	HealthCmd          string
	DisableHealthcheck bool `json:",omitempty"`
	HealthIntervalS    int
	HealthTimeoutS     int
	HealthRetries      int
	HealthStartPeriodS int
}

// Mount mounts Volume (or one path inside it, Subpath) at Target.
type Mount struct {
	Volume   string
	Subpath  string // "" = the whole volume
	Target   string
	ReadOnly bool
}

// HostInfo is the daemon host's capacity; 0 = not reported.
type HostInfo struct {
	CPUs     int
	MemBytes int64
	// Arch is the daemon's Architecture as Docker reports it ("x86_64",
	// "aarch64"); "" = not reported.
	Arch string
	// Version is the daemon's server version; "" = not reported.
	Version string
	// RootDir is the daemon's data root; "" = not reported.
	RootDir string
}

// NetAttach is one network the container joins, with its DNS aliases there.
// IPv4 pins the address ("" = Docker picks one from the dynamic range).
type NetAttach struct {
	Name    string
	Aliases []string
	IPv4    string
}

type Device struct{ Host, Container, Perms string }

// Container is one row of a list.
type Container struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Image string `json:"image"`
	// ImageID is the id of the image it was created from, whatever Image says.
	ImageID string `json:"-"`
	// Created is when docker made it (unix seconds); 0 when not known.
	Created int64  `json:"-"`
	State   string `json:"state"`
	// Health is docker's own word (healthy | unhealthy | starting), "" when
	// the container declares no HEALTHCHECK.
	Health string            `json:"health"`
	Labels map[string]string `json:"labels"`
	IPs    []string          `json:"ips"`
	// Nets is the address per network name, running containers only.
	Nets map[string]string `json:"-"`
	// NetworkNames includes attachments without an address, such as stopped containers.
	NetworkNames []string `json:"-"`
	// HostNetwork: the container runs in the host's network namespace.
	HostNetwork bool `json:"-"`
	// Published: the running container has a host port published (the list
	// shows no bindings of a stopped one; Inspect does).
	Published bool `json:"-"`
}

// Detail is the curated inspect: everything a health gate reads comes off
// this one call.
type Detail struct {
	ID, Name, Image, State, Started string
	Running                         bool
	Health                          string
	RestartCount                    int
	RestartPolicy                   string
	ExitCode                        int  // the last exit's, once it stopped
	OOMKilled                       bool // the kernel killed it for memory
	// HealthInterval, HealthStartPeriod and HealthRetries are the container's
	// effective HEALTHCHECK timings (the image's own when the spec set none);
	// zero = docker's default.
	HealthInterval, HealthStartPeriod time.Duration
	HealthRetries                     int
	HealthOutput                      string   // the last health check's output; "" = none ran
	Exposed                           []string // the image's EXPOSE ports ("9200/tcp"), sorted
	Ports, Mounts                     []string
	// Bound are the host port bindings the container is configured with, in
	// Ports' format, whatever its state: a stopped container has no Ports.
	Bound       []string
	Env         []string          // KEY=VALUE, as created
	Networks    map[string]string // network name -> IP
	Pinned      map[string]string // network name -> the IPv4 the container was created with, whatever its state
	HostNetwork bool              // runs in the host's network namespace
}

type VolumeInfo struct {
	Name, Driver, Created, Mountpoint string
	Labels                            map[string]string
	Options                           map[string]string
	SizeBytes                         int64    // -1 = unknown
	UsedBy                            []string // running containers mounting it
	HeldBy                            []string // stopped containers mounting it
}

// Image is one local image.
type Image struct {
	ID      string
	Tags    []string // repo:tag
	Digests []string // repo@digest
	Labels  map[string]string
	Size    int64
}

// ErrNotFound: the container, network, volume or image does not exist.
var ErrNotFound = errors.New("docker: no such object")

// ErrNoClusterImage: the cluster registry lacks the image asked for (a
// restore keeps no builds).
var ErrNoClusterImage = errors.New("the cluster registry has no such image")

// ErrStillRunning: an exec's output ended while the command was still running,
// so its exit code (0) means nothing.
var ErrStillRunning = errors.New("docker: command still running when its output ended")

// ErrNotRunning: an exec was refused because the container is not running.
var ErrNotRunning = errors.New("docker: container is not running")

// ErrUnreachable: the daemon did not answer. The SDK has its own error for
// it; this one is for stand-ins (the fake host's blip).
var ErrUnreachable = errors.New("docker: the daemon is not reachable")

// Unreachable reports whether err is the daemon not answering, from any call.
func Unreachable(err error) bool {
	return errors.Is(err, ErrUnreachable) || client.IsErrConnectionFailed(err)
}

// InUse reports whether err is Docker refusing to remove what is still used.
func InUse(err error) bool { return cerrdefs.IsConflict(err) }

// ExitError is a command (exec or tool container) that exited non-zero.
type ExitError struct {
	Code   int
	Stderr string
}

func (e ExitError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return fmt.Sprintf("exit status %d: %s", e.Code, e.Stderr)
}

// MountDeniedError: the daemon refused a volume mount at container start
// ("permission denied", an NFS export that maps root to nobody). Volume is the
// volume name the text names; Raw is the daemon's text.
type MountDeniedError struct{ Volume, Raw string }

func (e MountDeniedError) Error() string { return e.Raw }

var (
	maskData  = regexp.MustCompile(`(?i)\bdata:\s*\S*`)
	maskOpts  = regexp.MustCompile(`(?im)(\s-o\b).*$`)
	maskCreds = regexp.MustCompile(`(?i)\b(username|user|password|pass|credentials|cred)\s*=\s*("[^"]*"|'[^']*'|\S*)`)
)

// MaskMount strips the credentials out of a mount error before anybody sees
// it. It fails closed: the driver's option text ("data: ...", "-o ...") goes
// whole, any user, pass or credentials value goes whatever its quoting, and
// each known password goes wherever it still appears, plain or escaped. Pass
// passwords only: a short user name would also eat host paths, and it is
// masked in its key=value position anyway.
func MaskMount(raw string, secrets ...string) string {
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		raw = strings.ReplaceAll(raw, sec, "***")
		if q := strings.Trim(fmt.Sprintf("%q", sec), `"`); q != sec {
			raw = strings.ReplaceAll(raw, q, "***")
		}
	}
	raw = maskCreds.ReplaceAllString(raw, "$1=***")
	raw = maskData.ReplaceAllString(raw, "data: ***")
	return maskOpts.ReplaceAllString(raw, "$1 ***")
}

// maskedErr carries the masked text and keeps the original for errors.As.
type maskedErr struct {
	msg string
	err error
}

func (e maskedErr) Error() string { return e.msg }
func (e maskedErr) Unwrap() error { return e.err }

// maskErr hides mount credentials the daemon echoed into err.
func maskErr(err error) error {
	if err == nil {
		return nil
	}
	if m := MaskMount(err.Error()); m != err.Error() {
		return maskedErr{msg: m, err: err}
	}
	return err
}

// mountDenied wraps err as a MountDeniedError when its text is a permission
// refusal that names one of vols; any other error passes. The wording match
// lives here only.
func mountDenied(err error, vols []string) error {
	if err == nil {
		return nil
	}
	m := err.Error()
	if !strings.Contains(strings.ToLower(m), "permission denied") {
		return maskErr(err)
	}
	for _, v := range vols {
		if v != "" && strings.Contains(m, v) {
			return MountDeniedError{Volume: v, Raw: MaskMount(m)}
		}
	}
	return maskErr(err)
}

// specVolumes is the named volumes a spec mounts (bind sources that are
// paths are not names).
func specVolumes(spec ContainerSpec) []string {
	var out []string
	for _, b := range spec.Volumes {
		if n, _, _ := strings.Cut(b, ":"); n != "" && !strings.HasPrefix(n, "/") {
			out = append(out, n)
		}
	}
	for _, m := range spec.Mounts {
		out = append(out, m.Volume)
	}
	return out
}

// wrap turns the SDK's not-found into ErrNotFound; everything else passes.
func wrap(err error) error {
	if err != nil && cerrdefs.IsNotFound(err) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

// Client is the daemon wrapper.
type Client struct {
	cli  *client.Client
	tool string    // the tool containers' image, "" = ToolImage
	px   *cliProxy // a worker's: how the docker CLI reaches it; nil = local
	// remote: another host's Docker, so this process's own interfaces say
	// nothing about it.
	remote bool
	// src reads the cluster registry's images for this node (the controller,
	// over the registry's socket); nil = a cluster ref cannot be pulled.
	src ClusterSource
}

// ClusterImage is one platform's image of the cluster registry.
type ClusterImage struct {
	// Digest is what the registry has for the ref asked: an index's for a
	// multi-platform image.
	Digest string
	// IDs are the image ids a load of it gives: the platform manifest's
	// digest (containerd image store) and the config's (classic store).
	IDs []string
	// Write writes the docker load tarball, the image named tag.
	Write func(w io.Writer, tag string) error
}

// ClusterSource answers repo at at (a tag or "sha256:..." digest) for a node
// of CPU type arch ("amd64"); an error refuses the image (another org's).
type ClusterSource func(ctx context.Context, repo, at, arch string) (ClusterImage, error)

// SetClusterSource makes every pull of a cluster registry image (localhost:5000/...)
// a load of what f reads: no node's Docker ever dials localhost:5000, where
// anything (a host-network tile) could answer.
func (d *Client) SetClusterSource(f ClusterSource) { d.src = f }

// ClusterPrefix starts every cluster registry image name on a node. Only a
// name: nothing listens there.
const ClusterPrefix = "localhost:5000/"

// clusterRef splits a localhost:5000/<repo>[:tag|@digest] ref; at is the tag
// ("latest" when none) or the digest.
func clusterRef(ref string) (repo, at string, ok bool) {
	rest, ok := strings.CutPrefix(ref, ClusterPrefix)
	if !ok {
		return "", "", false
	}
	repo, at = rest, "latest"
	if i := strings.Index(rest, "@"); i >= 0 {
		repo, at = rest[:i], rest[i+1:]
	} else if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		repo, at = rest[:i], rest[i+1:]
	}
	return repo, at, repo != ""
}

// localName is the name a cluster image has on a node once loaded: a load
// gives no repo digest, so a digest ref is the tag "sha256-<hex>" there.
// Any other ref is itself.
func localName(ref string) string {
	repo, at, ok := clusterRef(ref)
	if !ok || !strings.HasPrefix(at, "sha256:") {
		return ref
	}
	return ClusterPrefix + repo + ":sha256-" + strings.TrimPrefix(at, "sha256:")
}

// SetTool makes the tool containers run ref instead of ToolImage: a worker
// takes stackr's own helper from the cluster registry, not Docker Hub.
func (d *Client) SetTool(ref string) { d.tool = ref }

func (d *Client) toolImage() string {
	if d.tool != "" {
		return d.tool
	}
	return ToolImage
}

func New() (*Client, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Client{cli: cli}, nil
}

// negotiate settles the API version before a filtered list: the SDK reads it
// for the filters ahead of its own locked negotiation.
func (d *Client) negotiate(ctx context.Context) error {
	return d.cli.NewVersionError(ctx, "1.24", "filtered list")
}

// NewRemote dials a worker node's proxied Docker API: host is "tcp://addr"
// and hc carries the mTLS transport (workerclient.DockerOptions).
func NewRemote(host string, hc *http.Client) (*Client, error) {
	// Read the TLS config first: the SDK wraps hc.Transport (tracing) in place.
	var px *cliProxy
	if tr, ok := hc.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		px = newCLIProxy(strings.TrimPrefix(host, "tcp://"), tr.TLSClientConfig)
	}
	cli, err := client.NewClientWithOpts(client.WithHost(host), client.WithHTTPClient(hc), client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client for %s: %w", host, err)
	}
	return &Client{cli: cli, px: px, remote: true}, nil
}
