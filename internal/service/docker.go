package service

import (
	"context"
	"io"
	"net/netip"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/fakehost"
)

// Docker is everything the service tree asks of the daemon. The real client
// (service/internal/docker) and the test fake (service/internal/dockerfake)
// both satisfy it; WithDocker swaps one for the other. Leaves that need a
// slice of it declare their own smaller interface.
type Docker interface {
	// Containers.
	Run(ctx context.Context, spec docker.ContainerSpec) (id string, err error)
	Create(ctx context.Context, spec docker.ContainerSpec) (id string, err error)
	HostInfo(ctx context.Context) (docker.HostInfo, error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string) error
	Restart(ctx context.Context, id string) error
	// UpdateRestart sets a live container's restart policy (docker's word).
	UpdateRestart(ctx context.Context, id, policy string) error
	StopRemove(ctx context.Context, id string) error
	RemoveStopped(ctx context.Context, id string) error
	// CopyTo puts one file (root-owned, mode) into a created or running
	// container: a secret that must not be in its env.
	CopyTo(ctx context.Context, id, dir, name string, mode int64, data []byte) error
	Rename(ctx context.Context, id, name string) error
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
	List(ctx context.Context, labels map[string]string) ([]docker.Container, error)
	Inspect(ctx context.Context, id string) (docker.Detail, error)
	Wait(ctx context.Context, id string) (exitCode int, err error)
	Stats(ctx context.Context, id string) (docker.Usage, error)

	// Networks.
	// EnsureNetwork makes a bridge network on the subnet the caller reserved
	// from the node's range; a zero subnet only asks whether it exists
	// (docker.ErrNeedsSubnet when not).
	EnsureNetwork(ctx context.Context, name string, subnet netip.Prefix, labels map[string]string) error
	// UsedSubnets are the prefixes a new network must stay clear of.
	UsedSubnets(ctx context.Context) ([]netip.Prefix, error)
	RemoveNetwork(ctx context.Context, name string) error
	ListNetworks(ctx context.Context, labels map[string]string) ([]string, error)
	Gateways(ctx context.Context, labels map[string]string) ([]string, error)
	Connect(ctx context.Context, network, containerID string, aliases []string, ipv4 string) error
	Disconnect(ctx context.Context, network, containerID string) error
	NetworkMembers(ctx context.Context, network string) ([]string, error)
	MemberAddr(ctx context.Context, network, containerID string) (ip, cidr string, err error)

	// Volumes.
	CreateVolume(ctx context.Context, name, driver string, opts, labels map[string]string) error
	RemoveVolume(ctx context.Context, name string) error
	InspectVolume(ctx context.Context, name string) (docker.VolumeInfo, error)
	VolumeDevice(ctx context.Context, name string) (found bool, device string, err error)
	ListVolumes(ctx context.Context, labels map[string]string) ([]docker.VolumeInfo, error)
	EnsureTool(ctx context.Context) error
	TarVolume(ctx context.Context, name string, w io.Writer, live bool) error
	UntarVolume(ctx context.Context, name string, r io.Reader) error

	// Images and builds.
	Pull(ctx context.Context, ref, auth string, log io.Writer) error
	LocalDigest(ctx context.Context, ref string) (string, error)
	Tag(ctx context.Context, src, dst string) error
	RemoveImage(ctx context.Context, ref string) error
	ListImages(ctx context.Context, labels map[string]string) ([]docker.Image, error)
	PruneImages(ctx context.Context, labels map[string]string, keep []string) (removed []string, bytes int64, err error)
	PruneDangling(ctx context.Context, labels map[string]string) (n int, bytes int64, err error)
	BuildCachePrune(ctx context.Context, builder string, olderThan time.Duration) (n int, total string, err error)
	EnsureBuilder(ctx context.Context, name string, memMB int) error
	RemoveBuilder(ctx context.Context, name string) error
	Build(
		ctx context.Context,
		builder, dir, dockerfile, tag string,
		buildArgs, labels map[string]string,
		log io.Writer,
	) (imageID string, err error)
	// Save writes ref from the node's Docker as docker save does.
	Save(ctx context.Context, ref string, w io.Writer) error
	// Load is a direct ImageLoad of the docker save tar in r on the node's
	// Docker, then a check that ref is present locally. It never asks the
	// cluster registry: it exists for when the registry copy is gone (V8).
	Load(ctx context.Context, ref string, r io.Reader) error

	// Logs and exec.
	Logs(ctx context.Context, id string, tail int) (string, error)
	StreamLogs(ctx context.Context, id string, tail int) (lines <-chan string, stop func(), err error)
	Exec(ctx context.Context, id string, cmd []string) (string, error)
	ExecStream(
		ctx context.Context,
		id string,
		cmd []string,
		stdin io.Reader,
	) (out io.Reader, wait func() error, err error)
	// ExecTTY is an interactive exec on a TTY: a raw stream, a resize and
	// the exit code once the stream has ended.
	ExecTTY(ctx context.Context, id string, cmd []string) (
		conn io.ReadWriteCloser, resize func(cols, rows uint) error, exit func() (int, error), err error)
	// ExecAction runs one bounded command and waits for its exit; see
	// docker.ActionSpec. ExecRunning asks whether an exec still runs.
	ExecAction(ctx context.Context, id string, s docker.ActionSpec) (docker.ActionResult, error)
	ExecRunning(ctx context.Context, execID string) (bool, error)
	ExecExit(ctx context.Context, execID string) (int, bool, error)
}

var (
	_ Docker = (*docker.Client)(nil)
	_ Docker = (*fakehost.Docker)(nil)
	_ Docker = (*DockerRouter)(nil)
)

// DockerUnreachable reports whether err is the Docker daemon not answering:
// the edge answers 503, not 500.
func DockerUnreachable(err error) bool { return docker.Unreachable(err) }

// Type aliases so callers outside the service tree can build and read specs.
type (
	ContainerSpec = docker.ContainerSpec
	Container     = docker.Container
)
