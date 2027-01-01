package tile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Labels this leaf stamps on what it runs. LabelSystem marks the panel and
// proxy containers (stackrd and the installer set it); the guard below reads it.
const (
	LabelTile   = "stackr.tile"
	LabelRole   = "stackr.role" // replica | pause | run | pooler
	LabelRun    = "stackr.run"  // a run container's run id
	LabelSystem = docker.LabelSystem

	// PauseImage holds the VIP: a do-nothing container whose only job is an
	// IP on the env network with the tile's slug as its alias.
	// Every node pulls it from the cluster registry's stackr.system copy
	// (localhost:5000 is the registry itself on the controller, the worker's
	// front elsewhere); the controller copies PauseUpstream in at boot.
	// ponytail: pinned tag; the flow pulls it like any image.
	PauseImage = "localhost:5000/stackr.system/pause:3.10"
	// PauseUpstream is where the controller copies PauseImage from.
	PauseUpstream = "registry.k8s.io/pause:3.10"
)

// Docker is the slice of the wrapper this leaf needs.
type Docker interface {
	Run(ctx context.Context, spec docker.ContainerSpec) (string, error)
	Create(ctx context.Context, spec docker.ContainerSpec) (string, error)
	Stop(ctx context.Context, id string) error
	Restart(ctx context.Context, id string) error
	StopRemove(ctx context.Context, id string) error
	List(ctx context.Context, labels map[string]string) ([]docker.Container, error)
	Inspect(ctx context.Context, id string) (docker.Detail, error)
	Logs(ctx context.Context, id string, tail int) (string, error)
	Exec(ctx context.Context, id string, cmd []string) (string, error)
	ExecStream(ctx context.Context, id string, cmd []string, stdin io.Reader) (io.Reader, func() error, error)
	ExecTTY(ctx context.Context, id string, cmd []string) (
		io.ReadWriteCloser, func(cols, rows uint) error, func() (int, error), error)
	ExecAction(ctx context.Context, id string, s docker.ActionSpec) (docker.ActionResult, error)
	ExecRunning(ctx context.Context, execID string) (bool, error)
	ExecExit(ctx context.Context, execID string) (int, bool, error)
	Start(ctx context.Context, id string) error
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
	StreamLogs(ctx context.Context, id string, tail int) (<-chan string, func(), error)
	Wait(ctx context.Context, id string) (int, error)
	Stats(ctx context.Context, id string) (docker.Usage, error)
	// The config file volumes (files.go).
	HostInfo(ctx context.Context) (docker.HostInfo, error)
	CreateVolume(ctx context.Context, name, driver string, opts, labels map[string]string) error
	RemoveVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context, labels map[string]string) ([]docker.VolumeInfo, error)
	TarVolume(ctx context.Context, name string, w io.Writer, live bool) error
	UntarVolume(ctx context.Context, name string, src io.Reader) error
}

// VIP is the slice of internal/vip this leaf needs.
type VIP interface {
	Set(ctx context.Context, vip string, replicas, lan []string) error
	Remove(ctx context.Context, vip string) error
}

// Gate is the health gate's timing: poll every Poll; a container with no
// HEALTHCHECK passes once running for Grace; give up after Deadline plus the
// tile's start period.
type Gate struct{ Poll, Grace, Deadline time.Duration }

var DefaultGate = Gate{Poll: time.Second, Grace: 10 * time.Second, Deadline: 60 * time.Second}

// Start runs one replica from a resolved spec and gates it. A replica that
// fails the gate is removed and the error returned, its last output first
// copied into log; whatever ran before keeps running. The VIP is not
// touched: the flow calls Route when the rollout says so.
func (l *Leaf) Start(ctx context.Context, t store.Tile, spec docker.ContainerSpec, log io.Writer) (string, error) {
	return l.StartRole(ctx, t, "replica", spec, log)
}

// StartRole is Start for a container t owns that is not a replica (an
// operated instance's pooler): it carries t's label and role, so Teardown
// removes it with the tile and State and Replicas never count it.
func (l *Leaf) StartRole(ctx context.Context, t store.Tile, role string, spec docker.ContainerSpec, log io.Writer) (string, error) {
	var err error
	if role == "pooler" { // beside the primary, wherever a failover put it; deploys of replicas never reroute
		ctx, err = l.atOf(ctx, t)
	} else {
		ctx, err = l.at(ctx, t.EnvironmentID)
	}
	if err != nil {
		return "", err
	}
	if role == "replica" {
		if err := l.rules(ctx, t); err != nil {
			return "", err
		}
	}
	spec = replica(t, spec)
	spec.Labels[LabelRole] = role
	id, err := l.docker.Run(ctx, spec)
	if err != nil {
		return "", err
	}
	if err := l.gated(ctx, t, id, log); err != nil {
		return "", err
	}
	return id, nil
}

// CreateReplica makes one replica from a resolved spec without starting it, so a
// spec the daemon refuses fails before the replicas that run are touched.
// Launch starts it.
func (l *Leaf) CreateReplica(ctx context.Context, t store.Tile, spec docker.ContainerSpec) (string, error) {
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return "", err
	}
	return l.docker.Create(ctx, replica(t, spec))
}

// Launch starts a replica CreateReplica made and gates it; one that fails to start
// or to pass is removed and the error returned, as Start does.
func (l *Leaf) Launch(ctx context.Context, t store.Tile, id string, log io.Writer) error {
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	if err := l.rules(ctx, t); err != nil {
		_ = l.docker.StopRemove(context.WithoutCancel(ctx), id)
		return err
	}
	if err := l.docker.Start(ctx, id); err != nil {
		l.earlyWarn(context.WithoutCancel(ctx), t, id, false) // before the removal: it reads the name
		_ = l.docker.StopRemove(context.WithoutCancel(ctx), id)
		return fmt.Errorf("%s: %w", t.Slug, err)
	}
	return l.gated(ctx, t, id, log)
}

// rules runs the Rules step for a tile whose published ports have a source
// list; ctx names the node the container starts on.
func (l *Leaf) rules(ctx context.Context, t store.Tile) error {
	if l.Rules == nil || strings.TrimSpace(t.PublishedAllow) == "" || strings.TrimSpace(t.PublishedPorts) == "" {
		return nil
	}
	if err := l.Rules(ctx); err != nil {
		return fmt.Errorf("%s: the port source rules are not in place: %w", t.Slug, err)
	}
	return nil
}

// replica is spec with the labels that make it t's replica.
func replica(t store.Tile, spec docker.ContainerSpec) docker.ContainerSpec {
	spec.Labels = maps.Clone(spec.Labels)
	if spec.Labels == nil {
		spec.Labels = map[string]string{}
	}
	spec.Labels[LabelTile], spec.Labels[LabelRole] = t.ID, "replica"
	return spec
}

// gated waits for the replica to pass the health gate; one that does not is
// removed, its last output copied into log first.
func (l *Leaf) gated(ctx context.Context, t store.Tile, id string, log io.Writer) error {
	if err := l.early(ctx, t, id, true); err != nil {
		// Its rules are not in place: it must not run. Stop it; the entry
		// goes only if the removal worked.
		l.stopThenRelease(ctx, t, id)
		return fmt.Errorf("%s: the firewall rules for the container are not in place: %w", t.Slug, err)
	}
	if err := l.gate(ctx, id, time.Duration(t.HealthExecStartPeriodS)*time.Second); err != nil {
		if ctx.Err() == nil {
			err = l.lastWords(ctx, id, err, log)
		}
		l.stopThenRelease(ctx, t, id)
		return fmt.Errorf("%s: %w", t.Slug, err)
	}
	return nil
}

// stopThenRelease removes the container, then clears its early entry. The
// rule outlives the container: if the removal fails the entry stays (the
// sweep clears it once the container is really gone), or it would run open.
func (l *Leaf) stopThenRelease(ctx context.Context, t store.Tile, id string) {
	ctx = context.WithoutCancel(ctx)
	if err := l.docker.StopRemove(ctx, id); err != nil {
		slog.Warn("tile: container not removed, its early rule stays until the sweep", "tile", t.Slug, "container", id, "err", err)
		return
	}
	l.earlyWarn(ctx, t, id, false)
}

// lastWords copies a failed replica's last output into log before it is
// removed, and puts its last line in front of err: most often the app
// saying why, so it comes first where a narrow column cuts.
// A health check that failed while the app kept running speaks for itself:
// its own output leads, not the app's log.
func (l *Leaf) lastWords(ctx context.Context, id string, err error, log io.Writer) error {
	out, lerr := l.docker.Logs(ctx, id, 200)
	out = strings.TrimSpace(out)
	if out != "" && lerr == nil {
		_, _ = io.WriteString(log, "its last output:\n"+out+"\n")
	}
	if d, ierr := l.docker.Inspect(ctx, id); ierr == nil && d.Running && d.RestartCount == 0 && (d.Health == "unhealthy" || d.Health == "starting" || strings.TrimSpace(d.HealthOutput) != "") {
		said := strings.TrimSpace(d.HealthOutput)
		_, _ = io.WriteString(log, "its health check said:\n"+said+"\n")
		reason := "health check: " + cmp.Or(reasonLine(said), map[bool]string{true: "no result before the deadline", false: "failed with no output"}[d.Health == "starting"])
		return fmt.Errorf("%s (%w)", reason[:min(len(reason), 200)], err)
	}
	if lerr != nil || out == "" {
		return err
	}
	reason := reasonLine(out)
	return fmt.Errorf("%s (%w)", reason[:min(len(reason), 200)], err)
}

var errLevel = regexp.MustCompile(`(?i)\b(error|fatal|panic)\b`)

// reasonLine is the first line of out carrying an error level (the word, or a
// level field, which the word match covers), else the last line.
// ponytail: a line merely mentioning "error" can win; a real level parser if it bites.
func reasonLine(out string) string {
	for _, ln := range strings.Split(out, "\n") {
		if errLevel.MatchString(ln) {
			return ln
		}
	}
	return out[strings.LastIndexByte(out, '\n')+1:]
}

// RunOnce runs one run-to-completion container: no health gate, no restart,
// its log lines copied into log. It waits for the exit and removes the
// container on every path (docker run --rm). ctx ending (timeout, cancel)
// stops it and returns ctx.Err(). The Usage is the run's peak memory and last
// CPU total, read from docker stats every RunPoll while it ran.
// ponytail: a run shorter than one poll may record none (zero Usage).
func (l *Leaf) RunOnce(
	ctx context.Context,
	t store.Tile,
	spec docker.ContainerSpec,
	runID string,
	log io.Writer,
) (int, docker.Usage, error) {
	spec.Labels = maps.Clone(spec.Labels)
	if spec.Labels == nil {
		spec.Labels = map[string]string{}
	}
	spec.Labels[LabelTile], spec.Labels[LabelRole], spec.Labels[LabelRun] = t.ID, "run", runID
	spec.Restart = "no"
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return -1, docker.Usage{}, err
	}
	id, err := l.docker.Run(ctx, spec)
	if err != nil {
		return -1, docker.Usage{}, err
	}
	defer l.stopThenRelease(ctx, t, id) // the container goes first, then its early entry
	if err := l.early(ctx, t, id, true); err != nil {
		return -1, docker.Usage{}, fmt.Errorf("%s: the firewall rules for the container are not in place: %w", t.Slug, err)
	}
	lines, stop, err := l.docker.StreamLogs(context.WithoutCancel(ctx), id, -1)
	if err != nil {
		return -1, docker.Usage{}, err
	}
	defer stop()
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		for s := range lines {
			_, _ = io.WriteString(log, s+"\n")
			if l.Ship != nil {
				l.Ship(ctx, t, runID, spec.Name, s)
			}
		}
	}()
	var use docker.Usage
	sampled := make(chan struct{})
	sctx, stopSample := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		defer close(sampled)
		l.sample(sctx, id, &use)
	}()
	code, err := l.docker.Wait(ctx, id)
	stopSample()
	<-sampled
	if ctx.Err() != nil {
		return -1, use, ctx.Err()
	}
	select { // the stream ends with the container; don't hang on a stuck one
	case <-copied:
	case <-time.After(5 * time.Second):
	}
	return code, use, err
}

// sample reads the container's stats every RunPoll until ctx ends, keeping
// the peak memory and the latest CPU total in use. The caller reads use
// after the sampler has returned.
func (l *Leaf) sample(ctx context.Context, id string, use *docker.Usage) {
	every := l.RunPoll
	if every <= 0 {
		every = 2 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if u, err := l.docker.Stats(ctx, id); err == nil {
			use.MemBytes, use.CPUNs = max(use.MemBytes, u.MemBytes), max(use.CPUNs, u.CPUNs)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// gate is docker.Healthy with the tile's timings; the start period is
// added to the deadline.
func (l *Leaf) gate(ctx context.Context, id string, startPeriod time.Duration) error {
	return docker.Healthy(ctx, l.docker.Inspect, id, l.Gate.Poll, l.Gate.Grace, l.Gate.Deadline+startPeriod)
}

// Replicas are the tile's replica containers, any state.
func (l *Leaf) Replicas(ctx context.Context, t store.Tile) ([]docker.Container, error) {
	return l.Role(ctx, t, "replica")
}

// OnNode is ctx for Docker calls on the node t's primary runs on: its env's
// node, or where a failover put it (the pooler's side).
func (l *Leaf) OnNode(ctx context.Context, t store.Tile) (context.Context, error) {
	return l.atOf(ctx, t)
}

// Role is the tile's containers of one role, any state.
func (l *Leaf) Role(ctx context.Context, t store.Tile, role string) ([]docker.Container, error) {
	ctx, err := l.atRole(ctx, t, role)
	if err != nil {
		return nil, err
	}
	return l.docker.List(ctx, map[string]string{LabelTile: t.ID, LabelRole: role})
}

// atRole is at for one role of t's containers: replicas and the pooler follow
// Reroute, the rest stay on the env's node.
func (l *Leaf) atRole(ctx context.Context, t store.Tile, role string) (context.Context, error) {
	if role == "replica" || role == "pooler" {
		return l.atOf(ctx, t)
	}
	return l.at(ctx, t.EnvironmentID)
}

// Inspect is docker's live read of one container (a replica from Replicas).
func (l *Leaf) Inspect(ctx context.Context, id string) (docker.Detail, error) {
	return l.docker.Inspect(ctx, id)
}

// Exposed is the EXPOSE ports of t's image, read off its first replica;
// nil = none runs or the image declares none.
func (l *Leaf) Exposed(ctx context.Context, t store.Tile) []string {
	ctx, err := l.atOf(ctx, t)
	if err != nil {
		return nil
	}
	cs, err := l.Replicas(ctx, t)
	if err != nil || len(cs) == 0 {
		return nil
	}
	d, err := l.docker.Inspect(ctx, cs[0].ID)
	if err != nil {
		return nil
	}
	return d.Exposed
}

// Mounts are the "src -> dst" mounts of every replica of t.
func (l *Leaf) Mounts(ctx context.Context, t store.Tile) ([]string, error) {
	ctx, err := l.atOf(ctx, t)
	if err != nil {
		return nil, err
	}
	cs, err := l.Replicas(ctx, t)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range cs {
		d, err := l.docker.Inspect(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, d.Mounts...)
	}
	return out, nil
}

// Addresses maps every IP of every running tile container (replicas, runs
// and the pause container that holds the VIP) to its tile id.
func (l *Leaf) Addresses(ctx context.Context) (map[string]string, error) {
	ctx, err := l.at(ctx, "")
	if err != nil {
		return nil, err
	}
	cs, err := l.docker.List(ctx, map[string]string{docker.LabelManaged: "true"})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range cs {
		if id := c.Labels[LabelTile]; id != "" && c.State == "running" {
			for _, ip := range c.IPs {
				out[ip] = id
			}
		}
	}
	return out, nil
}

// Pause ensures the tile's pause container on network and returns its IP,
// which is the tile's VIP.
func (l *Leaf) Pause(ctx context.Context, t store.Tile, network string) (string, error) {
	return l.ensurePause(ctx, t, network, false)
}

func (l *Leaf) ensurePause(ctx context.Context, t store.Tile, network string, requireRunning bool) (string, error) {
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return "", err
	}
	cs, err := l.docker.List(ctx, map[string]string{LabelTile: t.ID, LabelRole: "pause"})
	if err != nil {
		return "", err
	}
	if requireRunning && len(cs) > 1 {
		return "", errs.Conflictf("%s has more than one pause container.", t.Slug)
	}
	var id string
	if len(cs) > 0 {
		id = cs[0].ID
	} else {
		spec := docker.ContainerSpec{
			Name:     "stackr-pause-" + t.ID,
			Image:    PauseImage,
			Restart:  "always",
			Labels:   map[string]string{LabelTile: t.ID, LabelRole: "pause"},
			Networks: []docker.NetAttach{{Name: network, Aliases: []string{t.Slug}}},
		}
		if l.Pin != nil {
			spec.Networks[0].IPv4 = l.Pin(ctx, t, network)
		}
		id, err = l.docker.Run(ctx, spec)
		if err != nil && spec.Networks[0].IPv4 != "" {
			// The pinned address is taken (an old network whose dynamic range
			// overlaps it): Docker picks, the tile keeps working unpinned.
			slog.Warn("tile: pinned VIP taken, Docker picks", "tile", t.Slug, "vip", spec.Networks[0].IPv4, "err", err)
			spec.Networks[0].IPv4 = ""
			id, err = l.docker.Run(ctx, spec)
		}
		if err != nil {
			return "", err
		}
	}
	d, err := l.docker.Inspect(ctx, id)
	if err != nil {
		return "", err
	}
	if requireRunning && !d.Running {
		return "", errs.Conflictf("%s's pause container is not running.", t.Slug)
	}
	if d.Networks[network] == "" {
		return "", fmt.Errorf("%s: the pause container has no address on %s", t.Slug, network)
	}
	return d.Networks[network], nil
}

// Route points the VIP at the running replicas' addresses on network. lan is
// the tile's granted "lan:..." perms.
// ponytail: stackrd rebuilds every VIP on boot (service.rebuildVIPs) from these same
// reads; that loop is the orchestrator's, not here.
func (l *Leaf) Route(ctx context.Context, t store.Tile, network string, lan []string) error {
	return l.route(ctx, t, network, lan, nil)
}

// RouteRepair publishes a VIP only if every reviewed replica is reachable.
func (l *Leaf) RouteRepair(ctx context.Context, t store.Tile, network string, replicas []string) error {
	if len(replicas) == 0 {
		return errs.Conflictf("%s has no reviewed replicas to route.", t.Slug)
	}
	return l.route(ctx, t, network, nil, replicas)
}

func (l *Leaf) route(ctx context.Context, t store.Tile, network string, lan, required []string) error {
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	ip, err := l.ensurePause(ctx, t, network, required != nil)
	if err != nil {
		return err
	}
	cs, err := l.Replicas(ctx, t)
	if err != nil {
		return err
	}
	if required != nil && len(cs) != len(required) {
		return errs.Conflictf("%s's reviewed replica inventory changed before routing.", t.Slug)
	}
	var ips []string
	for _, c := range cs {
		if required != nil && !slices.Contains(required, c.ID) {
			return errs.Conflictf("%s's reviewed replica inventory changed before routing.", t.Slug)
		}
		d, err := l.docker.Inspect(ctx, c.ID)
		if err != nil {
			return err
		}
		if d.Running && d.Networks[network] != "" {
			ips = append(ips, d.Networks[network])
		} else if required != nil {
			return errs.Conflictf("%s has a reviewed replica without a running address on %s.", t.Slug, network)
		}
	}
	if len(ips) == 0 {
		return l.vip.Remove(ctx, ip)
	}
	return l.vip.Set(ctx, ip, ips, lan)
}

// RouteFrom is Route from rows, one container list of the tile's node (with
// Nets): no Docker call, so the minute rebuild costs one list per node.
func (l *Leaf) RouteFrom(ctx context.Context, t store.Tile, network string, lan []string, rows []docker.Container) error {
	var v string
	var ips []string
	for _, c := range rows {
		if c.Labels[LabelTile] != t.ID {
			continue
		}
		switch c.Labels[LabelRole] {
		case "pause":
			v = c.Nets[network]
		case "replica":
			if c.State == "running" && c.Nets[network] != "" {
				ips = append(ips, c.Nets[network])
			}
		}
	}
	if v == "" {
		return fmt.Errorf("%s: the pause container has no address on %s", t.Slug, network)
	}
	slices.Sort(ips)
	if len(ips) == 0 {
		return l.vip.Remove(ctx, v)
	}
	return l.vip.Set(ctx, v, ips, lan)
}

// AddrsOf is every address of a container: one per network it joined.
func AddrsOf(nets map[string]string) []string { return addrsOf(nets) }

func addrsOf(nets map[string]string) []string {
	var out []string
	for _, ip := range nets {
		if a, err := netip.ParseAddr(ip); err == nil && a.Is4() { // the script takes IPv4 only
			out = append(out, ip)
		}
	}
	slices.Sort(out)
	return out
}

// Teardown removes every container of the tile and its VIP rules.
func (l *Leaf) Teardown(ctx context.Context, t store.Tile, network string) error {
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	cs, err := l.docker.List(ctx, map[string]string{LabelTile: t.ID})
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := l.remove(ctx, c, network); err != nil {
			return err
		}
	}
	if err := l.PruneFiles(ctx, t, ""); err != nil {
		slog.Warn("prune config files", "tile", t.ID, "err", err)
	}
	return nil
}

// remove drops one container; a pause container takes its VIP rules with it.
func (l *Leaf) remove(ctx context.Context, c docker.Container, network string) error {
	if c.Labels[LabelRole] == "pause" {
		if d, err := l.docker.Inspect(ctx, c.ID); err == nil && d.Networks[network] != "" {
			if err := l.vip.Remove(ctx, d.Networks[network]); err != nil {
				return err
			}
		}
	}
	return l.docker.StopRemove(ctx, c.ID)
}

// DropPause removes the tile's pause container and its VIP: a tile that moved
// to the host network has neither.
func (l *Leaf) DropPause(ctx context.Context, t store.Tile, network string) error {
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	cs, err := l.docker.List(ctx, map[string]string{LabelTile: t.ID, LabelRole: "pause"})
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := l.remove(ctx, c, network); err != nil {
			return err
		}
	}
	return nil
}

// State is container truth only (DECIDE 8); the orchestrator layers the
// last job on top. Word: none | running | stopped | paused | degraded |
// unhealthy. paused: no replica runs and at least one is Docker-paused (a
// backup's Freeze holds it); this is not the cron tile's Paused schedule.
type State struct {
	Word     string
	Replicas []docker.Container
}

func (l *Leaf) State(ctx context.Context, t store.Tile) (State, error) {
	cs, err := l.Replicas(ctx, t)
	if err != nil {
		return State{}, err
	}
	return State{Word: stateWord(cs), Replicas: cs}, nil
}

func stateWord(cs []docker.Container) string {
	running, paused := 0, 0
	for _, c := range cs {
		if c.Health == "unhealthy" {
			return "unhealthy"
		}
		switch c.State {
		case "running":
			running++
		case "paused":
			paused++
		}
	}
	switch {
	case len(cs) == 0:
		return "none"
	case running == len(cs):
		return "running"
	case running == 0 && paused > 0:
		return "paused"
	case running == 0:
		return "stopped"
	}
	return "degraded"
}

// The container verbs. id is a container of this tile; tileID "" is the
// admin's containers screen, where any non-system container goes.
func (l *Leaf) Stop(ctx context.Context, tileID, id string) error {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return err
	}
	if err := l.guard(ctx, tileID, id, "stopped"); err != nil {
		return err
	}
	// Gone between the lookup and the daemon: the same miss the lookup reports.
	if err := l.docker.Stop(ctx, id); errors.Is(err, docker.ErrNotFound) {
		return errs.ErrNotFound
	} else if err != nil {
		return err
	}
	return nil
}

func (l *Leaf) StartContainer(ctx context.Context, tileID, id string) error {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return err
	}
	if err := l.guard(ctx, tileID, id, "started"); err != nil {
		return err
	}
	if tileID == "" || (l.Rules == nil && l.Early == nil) {
		return l.docker.Start(ctx, id)
	}
	// A tile that cannot be read cannot be checked: the start aborts.
	t, err := l.tiles.Get(ctx, tileID)
	if err != nil {
		return err
	}
	if err := l.rules(ctx, t); err != nil {
		return err
	}
	if err := l.docker.Start(ctx, id); err != nil {
		return err
	}
	// As Launch: the early entry (lan lines) goes in with the container's
	// addresses, which exist only once it runs. If it cannot be declared the
	// container goes down again.
	if err := l.early(ctx, t, id, true); err != nil {
		if serr := l.docker.Stop(context.WithoutCancel(ctx), id); serr != nil {
			slog.Warn("tile: container not stopped", "tile", t.Slug, "container", id, "err", serr)
		}
		return fmt.Errorf("%s: the firewall rules for the container are not in place: %w", t.Slug, err)
	}
	return nil
}

func (l *Leaf) Restart(ctx context.Context, tileID, id string) error {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return err
	}
	if err := l.guard(ctx, tileID, id, "stopped"); err != nil {
		return err
	}
	return l.docker.Restart(ctx, id)
}

// Exec runs an engine command (or a terminal line) in the container.
func (l *Leaf) Exec(ctx context.Context, tileID, id string, cmd []string) (string, error) {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return "", err
	}
	if err := l.guard(ctx, tileID, id, "opened a terminal into"); err != nil {
		return "", err
	}
	return l.docker.Exec(ctx, id, cmd)
}

// Terminal streams a command (a shell) with stdin; the guard as Exec.
func (l *Leaf) Terminal(
	ctx context.Context,
	tileID, id string,
	cmd []string,
	stdin io.Reader,
) (io.Reader, func() error, error) {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return nil, nil, err
	}
	if err := l.guard(ctx, tileID, id, "opened a terminal into"); err != nil {
		return nil, nil, err
	}
	return l.docker.ExecStream(docker.MergeStderr(ctx), id, cmd, stdin)
}

// TTY opens an interactive shell on a TTY in the container; the guard as
// Exec. The raw stream, a resize and the exit read come straight from docker.
func (l *Leaf) TTY(ctx context.Context, tileID, id string, cmd []string) (
	io.ReadWriteCloser, func(cols, rows uint) error, func() (int, error), error,
) {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := l.guard(ctx, tileID, id, "opened a terminal into"); err != nil {
		return nil, nil, nil, err
	}
	conn, resize, exit, err := l.docker.ExecTTY(ctx, id, cmd)
	if errors.Is(err, docker.ErrNotRunning) {
		return nil, nil, nil, errs.Conflictf("that container is not running")
	}
	return conn, resize, exit, err
}

// Follow streams the container's log lines until stop is called.
func (l *Leaf) Follow(ctx context.Context, tileID, id string, tail int) (<-chan string, func(), error) {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return nil, nil, err
	}
	if _, err := l.find(ctx, tileID, id); err != nil {
		return nil, nil, err
	}
	return l.docker.StreamLogs(ctx, id, tail)
}

func (l *Leaf) Logs(ctx context.Context, tileID, id string, tail int) (string, error) {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return "", err
	}
	if _, err := l.find(ctx, tileID, id); err != nil {
		return "", err
	}
	return l.docker.Logs(ctx, id, tail)
}

// Remove bends the guard for an exited system container: a previous
// generation left by an upgrade must be clearable.
func (l *Leaf) Remove(ctx context.Context, tileID, id string) error {
	ctx, err := l.atTile(ctx, tileID, id)
	if err != nil {
		return err
	}
	c, err := l.find(ctx, tileID, id)
	if errors.Is(err, errSystem) {
		if d, ierr := l.docker.Inspect(ctx, id); ierr != nil || d.Running {
			return errs.Conflictf("%s cannot be removed while they are running", systemNames)
		}
		return l.docker.StopRemove(ctx, id)
	}
	if err != nil {
		return err
	}
	// A gated replica not yet routed still holds early lan rules.
	// The tile is read for its env: Early finds the node and rules by it.
	if tileID == "" {
		tileID = c.Labels[LabelTile]
	}
	et := store.Tile{ID: tileID}
	if t, err := l.tiles.Get(ctx, tileID); err == nil {
		et = t
	}
	// The rule outlives the container; one that is still there keeps it.
	// Gone since the lookup counts as removed: the rules still go.
	if err := l.docker.StopRemove(ctx, c.ID); err != nil && !errors.Is(err, docker.ErrNotFound) {
		return err
	}
	l.earlyWarn(context.WithoutCancel(ctx), et, c.ID, false)
	return nil
}

// systemNames is the guard's wording. v1 has no node agent, so it names two.
const systemNames = "the panel and proxy containers"

var errSystem = errors.New("system container")

// guard is the one system-container rule over start, stop and the terminal.
// A fact about the container, not the caller: an admin is refused too.
func (l *Leaf) guard(ctx context.Context, tileID, id, verb string) error {
	_, err := l.guarded(ctx, tileID, id, verb)
	return err
}

// guarded is guard that also returns the container it let through.
func (l *Leaf) guarded(ctx context.Context, tileID, id, verb string) (docker.Container, error) {
	c, err := l.find(ctx, tileID, id)
	if errors.Is(err, errSystem) {
		return c, errs.Conflictf("%s cannot be %s from here", systemNames, verb)
	}
	return c, err
}

// find resolves id among stackr's containers. Fails closed: a list error
// reads as system. A system container is errSystem; one that is not this
// tile's is ErrNotFound.
func (l *Leaf) find(ctx context.Context, tileID, id string) (docker.Container, error) {
	cs, err := l.docker.List(ctx, nil)
	if err != nil {
		return docker.Container{}, errSystem
	}
	for _, c := range cs {
		if c.ID != id && c.Name != id {
			continue
		}
		switch {
		case c.Labels[LabelSystem] != "":
			return c, errSystem
		case tileID != "" && c.Labels[LabelTile] != tileID:
			return c, errs.ErrNotFound
		}
		return c, nil
	}
	return docker.Container{}, errs.ErrNotFound
}

// atFirst is at for the env of ts[0]: the tiles of one volume's consumers sit
// in one env, which never spans nodes.
func (l *Leaf) atFirst(ctx context.Context, ts []store.Tile) (context.Context, error) {
	if len(ts) == 0 {
		return ctx, nil
	}
	return l.at(ctx, ts[0].EnvironmentID)
}

// running is every running replica of ts.
func (l *Leaf) running(ctx context.Context, ts []store.Tile) ([]string, error) {
	var ids []string
	for _, t := range ts {
		cs, err := l.Replicas(ctx, t)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if c.State == "running" {
				ids = append(ids, c.ID)
			}
		}
	}
	return ids, nil
}

// active is every replica of ts that still holds its volumes: running,
// paused or restarting.
func (l *Leaf) active(ctx context.Context, ts []store.Tile) ([]docker.Container, error) {
	var out []docker.Container
	for _, t := range ts {
		cs, err := l.Replicas(ctx, t)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			switch c.State {
			case "running", "paused", "restarting":
				out = append(out, c)
			}
		}
	}
	return out, nil
}

// AnyRunning says whether any replica of ts is running, paused or restarting:
// all of them hold the volume.
func (l *Leaf) AnyRunning(ctx context.Context, ts []store.Tile) (bool, error) {
	if len(ts) == 0 {
		return false, nil
	}
	ctx, err := l.atFirst(ctx, ts)
	if err != nil {
		return false, err
	}
	cs, err := l.active(ctx, ts)
	return len(cs) > 0, err
}

// hold is one container's Freeze count. Its own lock is held across that
// container's Pause/Unpause (and boot's recovery of it), so a second Freeze of
// it waits for the first to finish pausing, while a dead node never blocks
// another tile's. Who owns a pause is not kept here: only the Ledger says.
type hold struct {
	sync.Mutex
	n    int
	refs int // holders and waiters; guarded by frozen, not by the hold
}

// frozen holds one hold per container id. Package level because tile.New runs
// at several sites: two volumes of one tile back up concurrently and must
// share it.
// An entry goes when nobody holds it and its count is zero (see putHold).
var frozen = struct {
	sync.Mutex
	m map[string]*hold
}{m: map[string]*hold{}}

func holdOf(id string) *hold {
	frozen.Lock()
	defer frozen.Unlock()
	h := frozen.m[id]
	if h == nil {
		h = &hold{}
		frozen.m[id] = h
	}
	h.refs++
	return h
}

// putHold ends a holdOf; h must still be locked by the caller. The entry is
// deleted once no one else holds it and no Freeze counts on it.
func putHold(id string, h *hold) {
	frozen.Lock()
	defer frozen.Unlock()
	if h.refs--; h.refs == 0 && h.n == 0 {
		delete(frozen.m, id)
	}
}

// Ledger is the one truth of who paused a container: a record exists exactly
// while a pause stackr made may still be on it. It outlives the panel, so a
// pause a dead panel left is still known as ours and a person's `docker pause`
// never is. Keys are the node and the container id.
type Ledger interface {
	// Mark records a pause about to be made and says whether the record was
	// already there (a pause an earlier run left).
	Mark(ctx context.Context, node, id string) (existed bool, err error)
	Unmark(ctx context.Context, node, id string) error
	Marked(ctx context.Context, node string) ([]string, error)
}

// memLedger is the ledger of a leaf with none set: in memory, shared like
// frozen, so it still outlives a Leaf but not the process.
type memLedger struct {
	mu sync.Mutex
	m  map[string]bool
}

var mem = &memLedger{m: map[string]bool{}}

func (g *memLedger) Mark(_ context.Context, node, id string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	was := g.m[node+"/"+id]
	g.m[node+"/"+id] = true
	return was, nil
}

func (g *memLedger) Unmark(_ context.Context, node, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, node+"/"+id)
	return nil
}

func (g *memLedger) Marked(_ context.Context, node string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for k := range g.m {
		if id, ok := strings.CutPrefix(k, node+"/"); ok {
			out = append(out, id)
		}
	}
	return out, nil
}

func (l *Leaf) ledger() Ledger {
	if l.Ledger != nil {
		return l.Ledger
	}
	return mem
}

const (
	// freezeCallTimeout bounds each Docker call Freeze and thaw make.
	freezeCallTimeout = 30 * time.Second
	// ledgerTimeout bounds each record read, write and delete: a slow Docker
	// call never eats the deadline of the record that follows it.
	ledgerTimeout = 10 * time.Second
)

// rec runs one ledger call on a context of its own (it keeps ctx's node).
func rec[T any](ctx context.Context, f func(context.Context, string) (T, error)) (T, error) {
	n, _ := docker.NodeFrom(ctx)
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerTimeout)
	defer cancel()
	return f(c, n)
}

// forget drops id's record.
func (l *Leaf) forget(ctx context.Context, id string) error {
	_, err := rec(ctx, func(c context.Context, n string) (struct{}, error) {
		return struct{}{}, l.ledger().Unmark(c, n, id)
	})
	if err != nil {
		return fmt.Errorf("dropping the pause record of %s: %w", id, err)
	}
	return nil
}

// release unpauses a container whose pause is on record, then drops the
// record. A failed unpause keeps it, so the next Freeze or boot retries.
func (l *Leaf) release(ctx, call context.Context, id string) error {
	if err := l.docker.Unpause(call, id); err != nil {
		return fmt.Errorf("unpausing %s: %w", id, err)
	}
	return l.forget(ctx, id)
}

// Freeze pauses every running replica of ts (a backup's pause mode); thaw
// releases them and runs even after the caller's context is gone; its error
// names a replica that stayed paused (the next Freeze or boot retries it).
// Overlapping Freezes share a pause: the container unpauses when the last
// thaw runs.
//
// Per container, under its hold, while the count is 0: record the pause (no
// record, no pause), then Pause. Paused now, or "already paused" with the
// record there before: ours. "Already paused" with a new record: a person's,
// the record is dropped and thaw leaves it alone.
func (l *Leaf) Freeze(ctx context.Context, ts []store.Tile) (thaw func() error, err error) {
	if ctx, err = l.atFirst(ctx, ts); err != nil {
		return nil, err
	}
	bound := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), freezeCallTimeout)
	}
	var cs []docker.Container
	for _, t := range ts {
		rctx, cancel := bound()
		rs, err := l.Replicas(rctx, t)
		cancel()
		if err != nil {
			return nil, err
		}
		cs = append(cs, rs...)
	}
	var done []string
	thaw = func() error {
		var failed []error
		var ours []string
		read := false
		for _, id := range done {
			h := holdOf(id)
			h.Lock()
			if h.n--; h.n <= 0 {
				h.n = 0
				// the records are read once, only when a count reaches zero
				// (under that container's lock); a failed read is retried
				if !read {
					var err error
					if ours, err = rec(ctx, func(c context.Context, n string) ([]string, error) { return l.ledger().Marked(c, n) }); err != nil {
						failed = append(failed, fmt.Errorf("reading the pause records: %w", err))
					} else {
						read = true
					}
				}
				if slices.Contains(ours, id) {
					uctx, cancel := bound()
					if err := l.release(ctx, uctx, id); err != nil {
						slog.Error("unpausing after a backup", "container", id, "err", err)
						failed = append(failed, err)
					}
					cancel()
				}
			}
			putHold(id, h)
			h.Unlock()
		}
		done = nil
		return errors.Join(failed...)
	}
	for _, c := range cs {
		if c.State != "running" && c.State != "paused" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(err, thaw())
		}
		// decided under the container's lock by the hold count, never by the
		// state read before it: a thaw mid-Unpause has finished by now
		h := holdOf(c.ID)
		h.Lock()
		if h.n == 0 {
			if err := l.pause(ctx, c.ID, bound); err != nil {
				putHold(c.ID, h)
				h.Unlock()
				return nil, errors.Join(err, thaw())
			}
		}
		h.n++
		putHold(c.ID, h)
		h.Unlock()
		done = append(done, c.ID)
	}
	return thaw, nil
}

// pause records and makes one container's pause (see Freeze).
func (l *Leaf) pause(ctx context.Context, id string, bound func() (context.Context, context.CancelFunc)) error {
	existed, err := rec(ctx, func(c context.Context, n string) (bool, error) { return l.ledger().Mark(c, n, id) })
	if err != nil {
		return fmt.Errorf("recording the pause of %s: %w", id, err)
	}
	pctx, cancel := bound()
	err = l.docker.Pause(pctx, id)
	cancel()
	already := docker.IsAlreadyPaused(err)
	switch {
	case err == nil, already && existed:
		return nil // ours; the record stays until thaw releases it
	case already:
		return l.forget(ctx, id) // a person's pause: never ours to lift
	}
	// the daemon may have paused it anyway: undo, or leave the record for the
	// next Freeze or boot and say it may still be paused
	uctx, ucancel := bound()
	defer ucancel()
	if uerr := l.docker.Unpause(uctx, id); uerr != nil {
		return errors.Join(fmt.Errorf("pausing %s: %w", id, err), fmt.Errorf("%s may still be paused: %w", id, uerr))
	}
	return errors.Join(fmt.Errorf("pausing %s: %w", id, err), l.forget(ctx, id))
}

// Unpause is boot's recovery on the node in ctx: it releases every paused
// replica the ledger holds a record of (what a backup left when the panel
// died), the same release a thaw does. A record of a container that is gone
// or not paused is just dropped; a pause with no record stays. Each container
// is handled under its Freeze hold, and ctx is checked inside it, so nothing
// is released once the boot moved on, and a Freeze of it waits for a call in
// flight.
func (l *Leaf) Unpause(ctx context.Context) error {
	node, _ := docker.NodeFrom(ctx)
	mctx, cancel := context.WithTimeout(ctx, ledgerTimeout) // cut short with the boot, never the whole budget
	ids, err := l.ledger().Marked(mctx, node)
	cancel()
	if err != nil || len(ids) == 0 {
		return err
	}
	cs, err := l.docker.List(ctx, map[string]string{LabelRole: "replica"})
	if err != nil {
		return err // the records stay for the next boot
	}
	paused := map[string]bool{}
	for _, c := range cs {
		paused[c.ID] = c.State == "paused"
	}
	var failed []error
	for _, id := range ids {
		if err := l.recover(ctx, id, paused[id]); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func (l *Leaf) recover(ctx context.Context, id string, paused bool) error {
	h := holdOf(id)
	h.Lock()
	defer h.Unlock()
	defer putHold(id, h)
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.n > 0 { // a Freeze here holds it
		return nil
	}
	if !paused {
		return l.forget(ctx, id)
	}
	return l.release(ctx, ctx, id)
}

// NotStartedError is a resume that could not start every tile again.
type NotStartedError struct {
	Tiles []string // slugs
	Err   error
}

func (e *NotStartedError) Error() string {
	return strings.Join(e.Tiles, ", ") + " did not start again: " + e.Err.Error()
}

func (e *NotStartedError) Unwrap() error { return e.Err }

// NotStarted is the tiles that stayed stopped.
func (e *NotStartedError) NotStarted() []string { return e.Tiles }

// QuiesceChecked stops every running or restarting replica of ts and waits for
// each to exit (a stop that returns early gives a torn tar). Resume starts them
// again and reports the tiles that did not start (NotStartedError). A paused
// replica is a backup's, so it refuses.
func (l *Leaf) QuiesceChecked(ctx context.Context, ts []store.Tile) (resume func() error, err error) {
	if ctx, err = l.atFirst(ctx, ts); err != nil {
		return nil, err
	}
	cs, err := l.active(ctx, ts)
	if err != nil {
		return nil, err
	}
	slug := func(c docker.Container) string {
		for _, t := range ts {
			if t.ID == c.Labels[LabelTile] {
				return t.Slug
			}
		}
		return c.Name
	}
	for _, c := range cs {
		// A backup holds its replica paused while it reads the volume:
		// stopping it now would tear the backup.
		if c.State == "paused" {
			return nil, errs.Conflictf("%s is paused by a backup. Try again when it is done.", slug(c))
		}
	}
	var done []docker.Container
	resume = func() error {
		var failed []error
		var names []string
		for _, c := range done {
			// a server that never answers must not keep the job's locks
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			err := l.docker.Start(sctx, c.ID)
			cancel()
			if err != nil {
				failed = append(failed, fmt.Errorf("starting %s: %w", c.ID, err))
				if n := slug(c); !slices.Contains(names, n) {
					names = append(names, n)
				}
			}
		}
		if len(failed) == 0 {
			return nil
		}
		return &NotStartedError{Tiles: names, Err: errors.Join(failed...)}
	}
	for _, c := range cs {
		if err := l.docker.Stop(ctx, c.ID); err != nil {
			rerr := resume()
			return nil, errors.Join(fmt.Errorf("stopping %s: %w", c.ID, err), rerr)
		}
		done = append(done, c)
	}
	return resume, nil
}

// Action runs one bounded command (an operator action) in the tile's first
// running replica and returns that container's id with the result.
func (l *Leaf) Action(ctx context.Context, t store.Tile, s docker.ActionSpec) (
	containerID string, r docker.ActionResult, err error,
) {
	ctx, err = l.atOf(ctx, t)
	if err != nil {
		return "", docker.ActionResult{}, err
	}
	ids, err := l.running(ctx, []store.Tile{t})
	if err != nil {
		return "", docker.ActionResult{}, err
	}
	if len(ids) == 0 {
		return "", docker.ActionResult{}, errs.Conflictf("%s is not running", t.Slug)
	}
	r, err = l.docker.ExecAction(ctx, ids[0], s)
	return ids[0], r, err
}

// ActionRunning reports whether an action's exec still runs on the tile's node.
func (l *Leaf) ActionRunning(ctx context.Context, t store.Tile, execID string) (bool, error) {
	ctx, err := l.atOf(ctx, t)
	if err != nil {
		return false, err
	}
	return l.docker.ExecRunning(ctx, execID)
}

// ActionExit is the exit code of an action's exec; false when there is none to
// trust.
func (l *Leaf) ActionExit(ctx context.Context, t store.Tile, execID string) (int, bool, error) {
	ctx, err := l.atOf(ctx, t)
	if err != nil {
		return 0, false, err
	}
	return l.docker.ExecExit(ctx, execID)
}

// Stream execs cmd in the tile's first running replica with stdin, handing
// back stdout and a wait the caller must call on every path.
func (l *Leaf) Stream(
	ctx context.Context,
	t store.Tile,
	cmd []string,
	stdin io.Reader,
) (io.Reader, func() error, error) {
	ctx, err := l.atOf(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	ids, err := l.running(ctx, []store.Tile{t})
	if err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, errs.Conflictf("%s is not running", t.Slug)
	}
	return l.docker.ExecStream(ctx, ids[0], cmd, stdin)
}
