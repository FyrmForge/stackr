package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

// startCleanup bounds Run's removal of a container that failed to start.
const startCleanup = 30 * time.Second

// Run creates and starts a container from a resolved spec and returns its id.
func (d *Client) Run(ctx context.Context, spec ContainerSpec) (string, error) {
	id, err := d.Create(ctx, spec)
	if err != nil {
		return "", err
	}
	// A container that cannot start is not left lying around under a name the
	// retry will collide with.
	if err := d.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		// Bounded: a hung mount must not hold the caller past its budget.
		c, stop := context.WithTimeout(context.WithoutCancel(ctx), startCleanup)
		defer stop()
		_ = d.cli.ContainerRemove(c, id, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return "", mountDenied(err, specVolumes(spec))
	}
	return id, nil
}

// Create makes a container from a resolved spec without starting it: a spec
// the daemon refuses (a limit above the host's) fails here, before anything
// that runs has been touched.
func (d *Client) Create(ctx context.Context, spec ContainerSpec) (string, error) {
	labels := map[string]string{LabelManaged: "true"}
	maps.Copy(labels, spec.Labels)

	img, err := d.runImage(ctx, spec.Image)
	if err != nil {
		return "", err
	}
	cfg := &container.Config{
		Image:  img,
		Cmd:    spec.Cmd,
		Env:    spec.Env,
		User:   spec.User,
		Labels: labels,
	}
	if len(spec.Entrypoint) > 0 {
		cfg.Entrypoint = spec.Entrypoint
	}
	if spec.DisableHealthcheck {
		cfg.Healthcheck = &container.HealthConfig{Test: []string{"NONE"}}
	} else if spec.HealthCmd != "" {
		cfg.Healthcheck = &container.HealthConfig{
			Test:        healthTest(spec.HealthCmd),
			Interval:    time.Duration(spec.HealthIntervalS) * time.Second,
			Timeout:     time.Duration(spec.HealthTimeoutS) * time.Second,
			Retries:     spec.HealthRetries,
			StartPeriod: time.Duration(spec.HealthStartPeriodS) * time.Second,
		}
	}
	devices := make([]container.DeviceMapping, 0, len(spec.Devices))
	for _, dev := range spec.Devices {
		devices = append(devices, container.DeviceMapping{
			PathOnHost:        dev.Host,
			PathInContainer:   dev.Container,
			CgroupPermissions: dev.Perms,
		})
	}
	hostCfg := &container.HostConfig{
		Binds:         spec.Volumes,
		Mounts:        mounts(spec.Mounts),
		LogConfig:     logConfig,
		RestartPolicy: restartPolicy(spec.Restart),
		Privileged:    spec.Privileged,
		CapAdd:        spec.CapAdd,
		ExtraHosts:    spec.ExtraHosts,
		DNS:           spec.DNS,
		CapDrop:       spec.CapDrop,
		ShmSize:       int64(spec.ShmSizeMB) << 20,
		Resources: container.Resources{
			NanoCPUs:  int64(spec.CPULimit * 1e9),
			Memory:    int64(spec.MemLimitMB) << 20,
			PidsLimit: pids(spec.PidsLimit),
			Devices:   devices,
		},
	}
	if spec.PidHost {
		hostCfg.PidMode = "host"
	}
	if spec.NoNewPrivileges {
		hostCfg.SecurityOpt = []string{"no-new-privileges"}
	}
	hostCfg.ReadonlyRootfs, hostCfg.Tmpfs = spec.ReadOnlyRoot, spec.Tmpfs
	var netCfg *network.NetworkingConfig
	switch {
	case spec.DisableNetwork:
		hostCfg.NetworkMode = network.NetworkNone
	case spec.HostNetwork:
		hostCfg.NetworkMode = network.NetworkHost
	default:
		cfg.ExposedPorts, hostCfg.PortBindings = portBindings(spec.Ports, spec.AnyIP)
		netCfg = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
		for _, n := range spec.Networks {
			es := &network.EndpointSettings{Aliases: n.Aliases}
			if n.IPv4 != "" {
				es.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: n.IPv4}
			}
			netCfg.EndpointsConfig[n.Name] = es
		}
		if len(spec.Networks) > 0 {
			// Without this docker also joins the default bridge.
			hostCfg.NetworkMode = container.NetworkMode(spec.Networks[0].Name)
		}
	}

	return d.createContainer(ctx, cfg, hostCfg, netCfg, spec.Name)
}

// createContainer is the one place a container is created: the source scan
// test fails on a ContainerCreate call anywhere else.
func (d *Client) createContainer(
	ctx context.Context,
	cfg *container.Config,
	hostCfg *container.HostConfig,
	netCfg *network.NetworkingConfig,
	name string,
) (string, error) {
	resp, err := d.cli.ContainerCreate(ctx, cfg, hostCfg, netCfg, nil, name)
	if err != nil {
		return "", maskErr(wrap(err))
	}
	return resp.ID, nil
}

// CopyTo puts one file into the container's filesystem as it is now, which
// may be a created container that has not started: name in dir (the dir has to
// exist in the image), root-owned, with mode. How a secret reaches a
// container without being in its env, where `docker inspect` shows it.
func (d *Client) CopyTo(ctx context.Context, id, dir, name string, mode int64, data []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return wrap(d.cli.CopyToContainer(ctx, id, dir, &buf, container.CopyToContainerOptions{}))
}

// logConfig caps every container's json-file log at 3 files of 10 MB.
// ponytail: one cap for every container stackr creates; the buildx builder container keeps the daemon default.
var logConfig = container.LogConfig{
	Type:   "json-file",
	Config: map[string]string{"max-size": "10m", "max-file": "3"},
}

func mounts(ms []Mount) []mount.Mount {
	var out []mount.Mount
	for _, m := range ms {
		mm := mount.Mount{Type: mount.TypeVolume, Source: m.Volume, Target: m.Target, ReadOnly: m.ReadOnly}
		if m.Subpath != "" {
			mm.VolumeOptions = &mount.VolumeOptions{Subpath: m.Subpath}
		}
		out = append(out, mm)
	}
	return out
}

// HostInfo is what the daemon's host has: the ceiling for a container's
// cpu and memory limits.
func (d *Client) HostInfo(ctx context.Context) (HostInfo, error) {
	info, err := d.cli.Info(ctx)
	if err != nil {
		return HostInfo{}, err
	}
	return HostInfo{CPUs: info.NCPU, MemBytes: info.MemTotal, Arch: info.Architecture, Version: info.ServerVersion, RootDir: info.DockerRootDir}, nil
}

// Wait blocks until the container is not running and returns its exit
// code. A container that already exited answers at once.
func (d *Client) Wait(ctx context.Context, id string) (int, error) {
	okC, errC := d.cli.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case r := <-okC:
		if r.Error != nil {
			return -1, errors.New(r.Error.Message)
		}
		return int(r.StatusCode), nil
	case err := <-errC:
		return -1, wrap(err)
	}
}

// portBindings: ports is keyed by host[/udp], valued by container[/udp].
func portBindings(ports map[string]string, anyIP bool) (nat.PortSet, nat.PortMap) {
	if len(ports) == 0 {
		return nil, nil
	}
	exposed, bindings := nat.PortSet{}, nat.PortMap{}
	for host, cont := range ports {
		if !strings.Contains(cont, "/") {
			cont += "/tcp" // nat.Port needs the proto or the binding is ignored
		}
		p := nat.Port(cont)
		exposed[p] = struct{}{}
		// a udp key is "host/udp" so both protocols of a port survive
		hp, _, _ := strings.Cut(host, "/")
		ip := "0.0.0.0"
		if anyIP {
			ip = "" // docker's default: both families
		}
		if i, port, ok := strings.Cut(hp, ":"); ok { // "127.0.0.1:5000": loopback only
			ip, hp = i, port
		}
		bindings[p] = append(bindings[p], nat.PortBinding{HostIP: ip, HostPort: hp})
	}
	return exposed, bindings
}

// Stop and Restart use the container's own stop timeout (docker's 10s unless
// the image set one).
// ponytail: no per-call grace period; add a timeout arg when a tile gets one.
func (d *Client) Stop(ctx context.Context, id string) error {
	return wrap(d.cli.ContainerStop(ctx, id, container.StopOptions{}))
}

func (d *Client) Start(ctx context.Context, id string) error {
	err := wrap(d.cli.ContainerStart(ctx, id, container.StartOptions{}))
	// Start has no spec: any stackr-share volume the text names is the one.
	if err != nil {
		if i := strings.Index(err.Error(), "stackr-share-"); i >= 0 {
			name, _, _ := strings.Cut(strings.FieldsFunc(err.Error()[i:], func(r rune) bool {
				return r == ' ' || r == '/' || r == ':' || r == '"' || r == '\'' || r == ',' || r == '(' || r == ')'
			})[0], ":")
			return mountDenied(err, []string{name})
		}
	}
	return maskErr(err)
}

// Restart keeps networks and addresses, unlike a recreate.
func (d *Client) Restart(ctx context.Context, id string) error {
	return maskErr(wrap(d.cli.ContainerRestart(ctx, id, container.StopOptions{})))
}

// UpdateRestart changes a container's restart policy in place (docker update
// --restart).
func (d *Client) UpdateRestart(ctx context.Context, id, policy string) error {
	_, err := d.cli.ContainerUpdate(ctx, id, container.UpdateConfig{RestartPolicy: restartPolicy(policy)})
	return wrap(err)
}

// StopRemove stops (ignoring the error) then force-removes, taking the
// anonymous volumes an image's VOLUME lines gave it (named stackr-vol-*
// volumes are not anonymous and stay).
func (d *Client) StopRemove(ctx context.Context, id string) error {
	if force, _ := ctx.Value(forceRemovalKey{}).(bool); !force {
		_ = d.cli.ContainerStop(ctx, id, container.StopOptions{})
	}
	return wrap(d.cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true}))
}

// RemoveStopped lets Docker refuse a running container and leaves its volumes.
func (d *Client) RemoveStopped(ctx context.Context, id string) error {
	return wrap(d.cli.ContainerRemove(ctx, id, container.RemoveOptions{}))
}

type forceRemovalKey struct{}

// WithForceRemoval skips the graceful stop before StopRemove removes a
// container. This lets the caller bound work independently of image stop settings.
func WithForceRemoval(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceRemovalKey{}, true)
}

// Rename gives a container another name (its id and networks stay).
func (d *Client) Rename(ctx context.Context, id, name string) error {
	return wrap(d.cli.ContainerRename(ctx, id, name))
}

// IsAlreadyPaused matches the daemon's refusal to pause a paused container.
// Docker sends it as a 409 with the stopped-container refusal, so only the
// text tells them apart.
func IsAlreadyPaused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already paused")
}

// Pause is SIGSTOP via the cgroup: files stop changing, which makes a tar of
// the volume a point-in-time copy.
func (d *Client) Pause(ctx context.Context, id string) error {
	return wrap(d.cli.ContainerPause(ctx, id))
}

// Unpause swallows "not paused": a backup that failed mid-tar still ends here.
func (d *Client) Unpause(ctx context.Context, id string) error {
	err := d.cli.ContainerUnpause(ctx, id)
	if err != nil && strings.Contains(err.Error(), "not paused") {
		return nil
	}
	return wrap(err)
}

// List returns every container (running or not) carrying all of labels.
func (d *Client) List(ctx context.Context, labels map[string]string) ([]Container, error) {
	if err := d.negotiate(ctx); err != nil {
		return nil, err
	}
	cs, err := d.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: labelFilter(labels)})
	if err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(cs))
	for _, c := range cs {
		row := Container{
			ID:          c.ID,
			Image:       c.Image,
			ImageID:     c.ImageID,
			Created:     c.Created,
			State:       c.State,
			Health:      healthWord(c.Status),
			Labels:      c.Labels,
			HostNetwork: c.HostConfig.NetworkMode == "host",
		}
		if len(c.Names) > 0 {
			row.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		for _, p := range c.Ports {
			row.Published = row.Published || p.PublicPort != 0
		}
		if c.NetworkSettings != nil {
			for name, n := range c.NetworkSettings.Networks {
				row.NetworkNames = append(row.NetworkNames, name)
				if n != nil && n.IPAddress != "" {
					row.IPs = append(row.IPs, n.IPAddress)
					if row.Nets == nil {
						row.Nets = map[string]string{}
					}
					row.Nets[name] = n.IPAddress
				}
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// labelFilter matches every label as key=value.
func labelFilter(labels map[string]string) filters.Args {
	f := filters.NewArgs()
	for k, v := range labels {
		f.Add("label", k+"="+v)
	}
	return f
}

// healthWord reads health off the list summary's status string ("Up 2 minutes
// (unhealthy)"): no second inspect per container just to colour a row.
func healthWord(status string) string {
	switch {
	case strings.Contains(status, "(healthy)"):
		return "healthy"
	case strings.Contains(status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(status, "(health: starting)"):
		return "starting"
	}
	return ""
}

// Inspect is the live read: state, health, restart count and one IP per
// network, all from one call.
func (d *Client) Inspect(ctx context.Context, id string) (Detail, error) {
	info, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return Detail{}, wrap(err)
	}
	det := Detail{
		ID:           info.ID,
		Name:         strings.TrimPrefix(info.Name, "/"),
		RestartCount: info.RestartCount,
		Networks:     map[string]string{},
	}
	if host := info.HostConfig; host != nil {
		det.RestartPolicy = string(host.RestartPolicy.Name)
		if det.RestartPolicy == "" {
			det.RestartPolicy = "no"
		}
	}
	if info.Config != nil {
		det.Image, det.Env = info.Config.Image, info.Config.Env
		for p := range info.Config.ExposedPorts {
			det.Exposed = append(det.Exposed, string(p))
		}
		slices.Sort(det.Exposed)
		if h := info.Config.Healthcheck; h != nil {
			det.HealthInterval, det.HealthStartPeriod, det.HealthRetries = h.Interval, h.StartPeriod, h.Retries
		}
	}
	if st := info.State; st != nil {
		det.State, det.Started, det.Running, det.ExitCode = st.Status, st.StartedAt, st.Running, st.ExitCode
		det.OOMKilled = st.OOMKilled
		if st.Health != nil {
			det.Health = st.Health.Status
			if n := len(st.Health.Log); n > 0 {
				det.HealthOutput = strings.TrimSpace(st.Health.Log[n-1].Output)
			}
		}
	}
	if ns := info.NetworkSettings; ns != nil {
		for port, binds := range ns.Ports {
			for _, b := range binds {
				det.Ports = append(det.Ports, b.HostIP+":"+b.HostPort+" -> "+string(port))
			}
		}
		for name, n := range ns.Networks {
			if n != nil {
				det.Networks[name] = n.IPAddress
				if n.IPAMConfig != nil && n.IPAMConfig.IPv4Address != "" {
					if det.Pinned == nil {
						det.Pinned = map[string]string{}
					}
					det.Pinned[name] = n.IPAMConfig.IPv4Address
				}
			}
		}
	}
	if info.HostConfig != nil {
		for port, binds := range info.HostConfig.PortBindings {
			for _, b := range binds {
				det.Bound = append(det.Bound, b.HostIP+":"+b.HostPort+" -> "+string(port))
			}
		}
		det.HostNetwork = info.HostConfig.NetworkMode == "host"
	}
	for _, m := range info.Mounts {
		src := m.Source
		if m.Name != "" {
			src = m.Name
		}
		det.Mounts = append(det.Mounts, src+" -> "+m.Destination)
	}
	return det, nil
}

// Usage is one reading of a container's resources: memory in bytes (the
// cache docker counts as used is taken out) and the CPU time it has used in
// nanoseconds since it started.
type Usage struct{ MemBytes, CPUNs uint64 }

// Stats is one-shot stats: a single reading, no stream.
func (d *Client) Stats(ctx context.Context, id string) (Usage, error) {
	r, err := d.cli.ContainerStatsOneShot(ctx, id)
	if err != nil {
		return Usage{}, wrap(err)
	}
	defer func() { _ = r.Body.Close() }()
	var s container.StatsResponse
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		return Usage{}, err
	}
	mem := s.MemoryStats.Usage
	for _, k := range []string{"inactive_file", "total_inactive_file"} { // cgroup v2, v1
		if c, ok := s.MemoryStats.Stats[k]; ok && c < mem {
			mem -= c
			break
		}
	}
	return Usage{MemBytes: mem, CPUNs: s.CPUStats.CPUUsage.TotalUsage}, nil
}

// restartPolicy reads docker's word, with a retry cap for on-failure
// ("on-failure:3").
func restartPolicy(s string) container.RestartPolicy {
	name, n, _ := strings.Cut(s, ":")
	max, _ := strconv.Atoi(n)
	return container.RestartPolicy{Name: container.RestartPolicyMode(name), MaximumRetryCount: max}
}

// pids is the PidsLimit docker takes: 0 or less is unlimited (-1 to docker).
func pids(n int64) *int64 {
	if n <= 0 {
		n = -1
	}
	return &n
}

var (
	plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)
	// shellFirst are the words a shell reads itself, so no program of that
	// name runs when exec'd.
	shellFirst = []string{":", ".", "true", "false", "echo", "test", "[", "printf", "cd", "exit", "exec", "kill",
		"wait", "set", "export", "eval", "source", "read", "trap", "ulimit", "umask", "alias", "command", "type",
		"if", "for", "while", "case", "until", "do", "then", "pwd", "unset", "hash", "times", "shift", "return", "time"}
)

// healthTest is the HEALTHCHECK test for cmd: CMD (argv, no shell in the
// image needed) only when the raw string is single-spaced plain words and the
// first is a program, anything else CMD-SHELL byte for byte. Any newline, tab
// or other character, a first word with "=" (an env assignment) or a shell
// builtin or keyword means shell. A tool that only exists as a busybox applet
// would fail exec, so exec is opt-in by shape.
func healthTest(cmd string) []string {
	words := strings.Split(cmd, " ")
	for _, w := range words {
		if !plainWord.MatchString(w) {
			return []string{"CMD-SHELL", cmd}
		}
	}
	// a script with no shebang fails exec, a shell runs it
	if strings.Contains(words[0], "=") || slices.Contains(shellFirst, words[0]) || strings.HasSuffix(words[0], ".sh") {
		return []string{"CMD-SHELL", cmd}
	}
	return append([]string{"CMD"}, words...)
}
