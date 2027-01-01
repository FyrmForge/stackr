// Package dockerfake is the test double for service.Docker. It records every
// call and answers from fields a test sets; anything unset answers the zero
// value and a nil error.
package dockerfake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
)

// Call is one recorded call: the method and its string-ish arguments.
type Call struct {
	Method string
	Args   []string
	Stdin  string // what an ExecStream read from its stdin
}

func (c Call) String() string { return c.Method + "(" + strings.Join(c.Args, ", ") + ")" }

// VolumeCreate is one CreateVolume call in full.
type VolumeCreate struct {
	Name, Driver string
	Opts, Labels map[string]string
}

// Locked runs fn under the fake's lock, for a test that edits Containers
// while the code under test may read them from another goroutine.
func (f *Fake) Locked(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

type Fake struct {
	mu      sync.Mutex
	calls   []Call
	volOpts map[string]map[string]string // name -> opts of its first create

	// Err makes a method fail: Err["Pull"] = errors.New("registry down"). A
	// key can also name one call, as Call.String does: Err["Start(new)"].
	Err map[string]error
	// BlockList makes List wait for its context to end.
	BlockList bool
	// Scripted answers.
	RunID      string
	RunIDs     []string               // when set, each Run takes the next one instead of RunID
	Specs      []docker.ContainerSpec // every spec Run was given
	Containers []docker.Container
	Details    map[string]docker.Detail
	Volumes    []docker.VolumeInfo
	Created    []VolumeCreate    // every CreateVolume, with its driver, opts and labels
	Digests    map[string]string // ref -> digest
	Members    map[string][]string
	Networks   []string
	GatewayIPs []string                // what Gateways answers
	Used       []netip.Prefix          // what UsedSubnets answers
	Subnets    map[string]netip.Prefix // network -> the subnet EnsureNetwork was last given
	// Gateway and NetLabels are what a daemon keeps of a network it made: the
	// bridge's gateway (the first usable address when the create asked for it, else the first address of
	// the IPRange, which is the upper half of the subnet) and its labels. A
	// network that exists keeps both when EnsureNetwork is asked again.
	Gateway   map[string]netip.Addr
	NetLabels map[string]map[string]string
	// StrictNets makes networks real as far as a test needs: a zero subnet
	// for a network not made is docker.ErrNeedsSubnet, a subnet that overlaps
	// one in Used or made is docker.ErrSubnetTaken, UsedSubnets lists the
	// networks made, and RemoveNetwork forgets one.
	StrictNets bool
	// Unlabeled names networks (made under StrictNets) that carry no label,
	// as a network someone else made would.
	Unlabeled       map[string]bool
	Images          []docker.Image
	Dangling        int // what PruneDangling removes
	DanglingBytes   int64
	CacheRemoved    int      // what BuildCachePrune removes
	CacheTotal      string   // and the size it reports
	InUse           []string // image ids a prune cannot remove (a container uses them)
	Gone            []string // refs LocalDigest and ListImages report missing
	BuildID         string
	ExecOut         string
	ExecFn          func(cmd []string) string                                                  // when set, answers Exec and ExecStream instead of ExecOut
	Copied          map[string][]byte                                                          // CopyTo's files by container id + path
	TarOut          []byte                                                                     // what TarVolume writes
	Untarred        []byte                                                                     // what UntarVolume last read
	OnList          func()                                                                     // when set, runs at the start of every List, outside the lock
	OnTar           func(name string)                                                          // when set, runs inside TarVolume (a test changes the world mid-backup)
	OnUntar         func(name string)                                                          // when set, runs after UntarVolume read its source (a test writes the extracted files)
	ExecHang        bool                                                                       // ExecStream's output stays open until its ctx ends
	ExecIn          []byte                                                                     // what ExecStream's stdin last carried
	TTYServer       net.Conn                                                                   // the far end of the last ExecTTY pipe: the "container" side
	TTYExit         int                                                                        // what ExecTTY's exit answers
	TTYHang         bool                                                                       // ExecTTY answers only once its ctx ends: a setup that never finishes
	Resizes         [][2]uint                                                                  // every resize ExecTTY got, cols then rows
	OnAction        func(containerID string, s docker.ActionSpec) (docker.ActionResult, error) // when set, answers ExecAction after Started; default exit 0
	OnActionExit    func(execID string) (int, bool)                                            // when set, answers ExecExit; default unknown
	OnActionRunning func(execID string) (bool, error)                                          // when set, answers ExecRunning; default not running
	ActionSpecs     []docker.ActionSpec                                                        // every ExecAction's spec, env and stdin included
	LogsOut         string
	StreamOut       []string // the lines StreamLogs sends
	ExitCode        int      // what Wait answers
	WaitBlock       bool     // Wait blocks until its ctx ends
	StreamHold      bool     // StreamLogs keeps its channel open until stop is called
	StreamTail      int      // the tail the last StreamLogs asked for
	// StreamFn, if set, answers StreamLogs in place of StreamOut.
	StreamFn func(ctx context.Context, id string) (<-chan string, func(), error)
	WaitFor  time.Duration        // Wait takes this long first (ctx ends it early)
	PullFor  time.Duration        // Pull takes this long first (ctx ends it early)
	Usages   []docker.Usage       // what Stats answers, one per call; the last repeats
	Host     docker.HostInfo      // what HostInfo answers; zero = unknown, no ceiling
	Addrs    map[string][2]string // network -> what MemberAddr answers (ip, cidr)
	// Helper scripts one-shot containers: it is asked of every spec Create
	// gets and, for ok, that container is the helper's: Wait answers its exit
	// code and Logs its output, whatever ExitCode and LogsOut say.
	Helper func(s docker.ContainerSpec) (out string, exit int, ok bool)
	// StopExits names the containers Stop and StopRemove leave "exited" in
	// List, as a daemon does; the others stay as scripted.
	StopExits map[string]bool
	helpers   map[string]docker.ContainerSpec
	// ListRuns makes Run and Create list what they made, as a daemon does; off, a test
	// scripts Containers itself.
	ListRuns bool
	// RunDetail, when set, is what Run and Create make each container come up
	// as: a reused RunID is a fresh container, not the one a test stopped.
	RunDetail *docker.Detail
	// NetAddrs makes Run bring a container up running, at the second address
	// of the subnet of each network it joins (with StrictNets, which keeps the
	// subnets), as a daemon would.
	NetAddrs bool
	made     map[string]bool   // ids Run and Create handed out: Inspect knows them
	removed  map[string]bool   // ids StopRemove took away: Inspect no longer does
	names    map[string]string // name -> id of what Run, Create and helpers made, kept after removal
}

func New() *Fake { return &Fake{} }

// Calls returns a copy of every call so far.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

func (f *Fake) rec(method string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := Call{Method: method, Args: args}
	f.calls = append(f.calls, c)
	if err := f.Err[c.String()]; err != nil {
		return err
	}
	return f.Err[method]
}

func (f *Fake) CopyTo(_ context.Context, id, dir, name string, _ int64, data []byte) error {
	f.mu.Lock()
	if f.Copied == nil {
		f.Copied = map[string][]byte{}
	}
	f.Copied[id+" "+dir+"/"+name] = data
	f.mu.Unlock()
	return f.rec("CopyTo", id, dir+"/"+name)
}

func (f *Fake) Run(_ context.Context, s docker.ContainerSpec) (string, error) {
	f.mu.Lock()
	f.Specs = append(f.Specs, s)
	f.mu.Unlock()
	// A failed Run leaves nothing behind and hands out no id, as the client does.
	if err := f.rec("Run", s.Name, s.Image); err != nil {
		return "", err
	}
	f.mu.Lock()
	id := f.RunID
	if len(f.RunIDs) > 0 {
		id, f.RunIDs = f.RunIDs[0], f.RunIDs[1:]
	}
	id = f.born(id, docker.Container{Name: s.Name, Image: s.Image, State: "running", Labels: s.Labels})
	if f.NetAddrs {
		if f.Details == nil {
			f.Details = map[string]docker.Detail{}
		}
		d := f.Details[id]
		d.Running, d.State, d.Started, d.Networks = true, "running", time.Now().Add(-time.Hour).Format(time.RFC3339Nano), map[string]string{}
		for _, n := range s.Networks {
			if p, ok := f.Subnets[n.Name]; ok && p.IsValid() {
				a := p.Masked().Addr().As4()
				a[3] = 2
				d.Networks[n.Name] = netip.AddrFrom4(a).String()
			}
		}
		f.Details[id] = d
	}
	f.mu.Unlock()
	return id, nil
}

// Create is Run without the start: it takes the next scripted id and records
// the spec like Run does.
func (f *Fake) Create(_ context.Context, s docker.ContainerSpec) (string, error) {
	f.mu.Lock()
	f.Specs = append(f.Specs, s)
	var helper bool
	if f.Helper != nil {
		_, _, helper = f.Helper(s) // asked first: it may script Err for this very call
	}
	f.mu.Unlock()
	if err := f.rec("Create", s.Name, s.Image); err != nil { // nothing made, no id used
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if helper {
		if f.helpers == nil {
			f.helpers = map[string]docker.ContainerSpec{}
		}
		id := "helper-" + strconv.Itoa(len(f.helpers)+1)
		f.helpers[id] = s
		f.named(s.Name, id)
		return id, nil
	}
	id := f.RunID
	if len(f.RunIDs) > 0 {
		id, f.RunIDs = f.RunIDs[0], f.RunIDs[1:]
	}
	return f.born(id, docker.Container{Name: s.Name, Image: s.Image, State: "created", Labels: s.Labels}), nil
}

// born registers a container Run or Create made and returns its id. With
// RunDetail set it comes up as RunDetail unless the test scripted Details for
// the id, and a RunID scripted for several containers (pause, replica,
// candidate) gets a suffix from the second use on, as the daemon's ids never
// repeat. With ListRuns it is also listed, once per id. Callers hold f.mu.
func (f *Fake) born(id string, c docker.Container) string {
	gone := f.removed[id]
	if f.RunDetail != nil && f.made[id] && !gone {
		id += "-" + strconv.Itoa(len(f.made))
	}
	c.ID = id
	f.made = mark(f.made, id)
	f.named(c.Name, id)
	delete(f.removed, id)
	if _, scripted := f.Details[id]; f.RunDetail != nil && (!scripted || gone) {
		if f.Details == nil {
			f.Details = map[string]docker.Detail{}
		}
		f.Details[id] = *f.RunDetail
	}
	if !f.ListRuns {
		return id
	}
	if at := slices.IndexFunc(f.Containers, func(x docker.Container) bool { return x.ID == id }); at < 0 {
		f.Containers = append(f.Containers, c)
	} else if gone {
		f.Containers[at] = c
	}
	return id
}

// named remembers which id a made container's name belongs to. Callers hold f.mu.
func (f *Fake) named(name, id string) {
	if name == "" {
		return
	}
	if f.names == nil {
		f.names = map[string]string{}
	}
	f.names[name] = id
}

func mark(m map[string]bool, id string) map[string]bool {
	if m == nil {
		m = map[string]bool{}
	}
	m[id] = true
	return m
}

func (f *Fake) HostInfo(context.Context) (docker.HostInfo, error) {
	return f.Host, f.rec("HostInfo")
}

func (f *Fake) Start(_ context.Context, id string) error {
	f.mu.Lock()
	for i := range f.Containers {
		if f.Containers[i].ID == id && (f.Containers[i].State == "exited" || f.Containers[i].State == "created") {
			f.Containers[i].State = "running"
		}
	}
	f.mu.Unlock()
	return f.rec("Start", id)
}

func (f *Fake) Stop(_ context.Context, id string) error {
	f.stopped(id)
	return f.rec("Stop", id)
}

// stopped mimics the daemon: a stopped container is not running and has no
// network address.
func (f *Fake) stopped(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.StopExits[id] {
		for i := range f.Containers {
			if f.Containers[i].ID == id {
				f.Containers[i].State = "exited"
			}
		}
	}
	if d, ok := f.Details[id]; ok {
		d.Running, d.Networks = false, nil
		f.Details[id] = d
	}
}

func (f *Fake) Restart(_ context.Context, id string) error {
	return f.rec("Restart", id)
}

func (f *Fake) UpdateRestart(_ context.Context, id, policy string) error {
	return f.rec("UpdateRestart", id, policy)
}

func (f *Fake) StopRemove(_ context.Context, id string) error {
	f.stopped(id)
	err := f.rec("StopRemove", id)
	if err == nil || errors.Is(err, docker.ErrNotFound) { // gone either way; any other failure leaves it
		f.mu.Lock()
		f.removed = mark(f.removed, f.resolve(id))
		f.mu.Unlock()
	}
	return err
}

func (f *Fake) RemoveStopped(_ context.Context, id string) error {
	if err := f.rec("RemoveStopped", id); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id = f.resolve(id)
	for _, c := range f.Containers {
		if c.ID == id && !f.removed[id] && c.State != "created" && c.State != "exited" && c.State != "dead" {
			return errors.New("container is not stopped")
		}
	}
	f.removed = mark(f.removed, id)
	return nil
}

// resolve maps a name to the id of the live container that has it, as the
// daemon does, else to the id of what Run, Create or a helper made under it
// (removed ones included); anything else comes back as given. Callers hold f.mu.
func (f *Fake) resolve(id string) string {
	for _, c := range f.Containers {
		if c.Name != "" && c.Name == id && !f.removed[c.ID] {
			return c.ID
		}
	}
	if made, ok := f.names[id]; ok {
		return made
	}
	return id
}

func (f *Fake) Rename(_ context.Context, id, name string) error {
	f.mu.Lock()
	for i, c := range f.Containers {
		if c.ID == id || c.Name == id {
			f.Containers[i].Name = name
			break
		}
	}
	f.mu.Unlock()
	return f.rec("Rename", id, name)
}

func (f *Fake) Pause(_ context.Context, id string) error {
	return f.rec("Pause", id)
}

func (f *Fake) Unpause(_ context.Context, id string) error {
	return f.rec("Unpause", id)
}

// Edit changes the fixtures (Containers, Err) under the lock, for a test
// that changes them while a background goroutine is already calling the Fake.
func (f *Fake) Edit(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *Fake) List(ctx context.Context, labels map[string]string) ([]docker.Container, error) {
	var out []docker.Container
	f.mu.Lock()
	hook := f.OnList
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	for _, c := range f.Containers {
		if f.removed[c.ID] { // StopRemove took it away: the daemon no longer lists it
			continue
		}
		if matches(c.Labels, labels) {
			// The daemon's list carries each running container's address
			// per network; a fixture that only set Details gets it from there.
			if d, ok := f.Details[c.ID]; c.Nets == nil && ok && d.Running && len(d.Networks) > 0 {
				c.Nets = maps.Clone(d.Networks)
			}
			if d, ok := f.Details[c.ID]; ok && d.Running && len(d.Ports) > 0 {
				c.Published = true
			}
			out = append(out, c)
		}
	}
	block := f.BlockList
	f.mu.Unlock()
	if block { // a dead connection: no answer until the caller gives up
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return out, f.rec("List")
}

// matches mirrors labelFilter: every wanted label is an exact key=value.
func matches(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func (f *Fake) Wait(ctx context.Context, id string) (int, error) {
	if err := f.rec("Wait", id); err != nil {
		return -1, err
	}
	f.mu.Lock()
	h, scripted := f.helpers[id]
	f.mu.Unlock()
	if scripted {
		_, code, _ := f.Helper(h)
		return code, nil
	}
	if f.WaitBlock {
		<-ctx.Done()
		return -1, ctx.Err()
	}
	if f.WaitFor > 0 {
		select {
		case <-time.After(f.WaitFor):
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	return f.ExitCode, nil
}

func (f *Fake) Stats(_ context.Context, id string) (docker.Usage, error) {
	err := f.rec("Stats", id)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.Usages) == 0 {
		return docker.Usage{}, err
	}
	u := f.Usages[0]
	if len(f.Usages) > 1 {
		f.Usages = f.Usages[1:]
	}
	return u, err
}

// Inspect answers docker.ErrNotFound for an id the fake does not know (not in
// Details, Containers or handed out by Run and Create, helpers included) or that StopRemove took
// away, as the daemon does.
func (f *Fake) Inspect(_ context.Context, id string) (docker.Detail, error) {
	f.mu.Lock()
	name := id
	id = f.resolve(id)
	d, ok := f.Details[id]
	if dn, byName := f.Details[name]; !ok && byName {
		d, ok = dn, true
	}
	_, helper := f.helpers[id]
	known := ok || f.made[id] || helper
	for _, c := range f.Containers {
		known = known || (!f.removed[c.ID] && (c.ID == id || (c.Name != "" && c.Name == id)))
	}
	if f.removed[id] {
		known = false
	}
	f.mu.Unlock()
	err := f.rec("Inspect", name)
	if err == nil && !known {
		return docker.Detail{}, docker.ErrNotFound
	}
	return d, err
}

// EnsureNetwork records the call and, like a daemon with the network already
// there, never asks for a subnet (unless StrictNets); Subnets keeps the ones callers offered.
func (f *Fake) EnsureNetwork(ctx context.Context, name string, subnet netip.Prefix, labels map[string]string) error {
	f.mu.Lock()
	if _, scoped := docker.IPv4Bridge(ctx); scoped && f.Gateway[name].IsValid() && !subset(labels, f.NetLabels[name]) {
		f.mu.Unlock()
		_ = f.rec("EnsureNetwork", name)
		return docker.ErrNetworkIsolation
	}
	if f.StrictNets {
		err := f.strictNet(name, subnet)
		if err == nil {
			f.madeNet(ctx, name, subnet, labels)
		}
		f.mu.Unlock()
		if err != nil {
			_ = f.rec("EnsureNetwork", name)
			return err
		}
		return f.rec("EnsureNetwork", name)
	}
	if subnet.IsValid() {
		if f.Subnets == nil {
			f.Subnets = map[string]netip.Prefix{}
		}
		f.Subnets[name] = subnet
		f.madeNet(ctx, name, subnet, labels)
	}
	f.mu.Unlock()
	return f.rec("EnsureNetwork", name)
}

// madeNet records the gateway and labels of a network the way a daemon
// gives them, unless it was made before. Callers hold f.mu.
func (f *Fake) madeNet(ctx context.Context, name string, subnet netip.Prefix, labels map[string]string) {
	if _, made := f.Gateway[name]; made || !subnet.IsValid() {
		return
	}
	gw := docker.OpenRange(subnet).Addr()
	if docker.FirstGateway(ctx) {
		gw = subnet.Masked().Addr().Next()
	}
	if f.Gateway == nil {
		f.Gateway = map[string]netip.Addr{}
		f.NetLabels = map[string]map[string]string{}
	}
	f.Gateway[name] = gw
	f.NetLabels[name] = maps.Clone(labels)
	if f.NetLabels[name] == nil {
		f.NetLabels[name] = map[string]string{}
	}
	f.NetLabels[name][docker.LabelLayout] = "2"
}

// strictNet is EnsureNetwork under StrictNets. Callers hold f.mu.
func (f *Fake) strictNet(name string, subnet netip.Prefix) error {
	if _, made := f.Subnets[name]; made {
		return nil
	}
	if !subnet.IsValid() {
		return docker.ErrNeedsSubnet
	}
	for _, p := range append(slices.Clone(f.Used), slices.Collect(maps.Values(f.Subnets))...) {
		if p.Overlaps(subnet) {
			return docker.ErrSubnetTaken
		}
	}
	if f.Subnets == nil {
		f.Subnets = map[string]netip.Prefix{}
	}
	f.Subnets[name] = subnet
	return nil
}

func (f *Fake) UsedSubnets(context.Context) ([]netip.Prefix, error) {
	f.mu.Lock()
	out := f.Used
	if f.StrictNets {
		out = append(slices.Clone(f.Used), slices.Collect(maps.Values(f.Subnets))...)
	}
	f.mu.Unlock()
	return out, f.rec("UsedSubnets")
}

func (f *Fake) ListNetworks(_ context.Context, labels map[string]string) ([]string, error) {
	out := f.Networks
	if f.StrictNets { // the networks EnsureNetwork made carry the labels it was given, but for Unlabeled ones
		out = slices.Clone(f.Networks)
		for n := range f.Subnets {
			if !slices.Contains(out, n) && (len(labels) == 0 || !f.Unlabeled[n]) {
				out = append(out, n)
			}
		}
	}
	return out, f.rec("ListNetworks")
}

func (f *Fake) Gateways(_ context.Context, labels map[string]string) ([]string, error) {
	f.mu.Lock()
	out := slices.Clone(f.GatewayIPs)
	if len(labels) > 0 {
		for _, name := range slices.Sorted(maps.Keys(f.Gateway)) {
			l := map[string]string{docker.LabelManaged: "true"}
			maps.Copy(l, f.NetLabels[name])
			if !subset(labels, l) {
				continue
			}
			out = append(out, f.Gateway[name].String())
		}
	}
	f.mu.Unlock()
	return out, f.rec("Gateways")
}

func (f *Fake) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	if f.StrictNets {
		delete(f.Subnets, name)
	}
	delete(f.Gateway, name)
	delete(f.NetLabels, name)
	f.mu.Unlock()
	return f.rec("RemoveNetwork", name)
}

func (f *Fake) Connect(_ context.Context, network, id string, aliases []string, ipv4 string) error {
	args := []string{network, id, strings.Join(aliases, ",")}
	if ipv4 != "" { // plain connects keep their recorded shape
		args = append(args, ipv4)
	}
	return f.rec("Connect", args...)
}

func (f *Fake) Disconnect(_ context.Context, network, id string) error {
	return f.rec("Disconnect", network, id)
}

func (f *Fake) NetworkMembers(_ context.Context, network string) ([]string, error) {
	f.mu.Lock()
	ids := f.Members[network]
	f.mu.Unlock()
	return ids, f.rec("NetworkMembers", network)
}

func (f *Fake) MemberAddr(_ context.Context, network, id string) (string, string, error) {
	a := f.Addrs[network]
	return a[0], a[1], f.rec("MemberAddr", network, id)
}

func (f *Fake) CreateVolume(_ context.Context, name, driver string, opts, labels map[string]string) error {
	f.mu.Lock()
	f.Created = append(f.Created, VolumeCreate{name, driver, opts, labels})
	if _, ok := f.volOpts[name]; !ok { // the first create wins, as the daemon's does
		if f.volOpts == nil {
			f.volOpts = map[string]map[string]string{}
		}
		f.volOpts[name] = opts
	}
	f.mu.Unlock()
	return f.rec("CreateVolume", name)
}

func (f *Fake) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	delete(f.volOpts, name)
	f.mu.Unlock()
	return f.rec("RemoveVolume", name)
}

func (f *Fake) InspectVolume(_ context.Context, name string) (docker.VolumeInfo, error) {
	for _, v := range f.Volumes {
		if v.Name == name {
			return v, f.rec("InspectVolume", name)
		}
	}
	return docker.VolumeInfo{}, f.rec("InspectVolume", name)
}

// VolumeDevice answers from the options the volume was first created with; a
// volume only listed in Volumes is plain.
func (f *Fake) VolumeDevice(_ context.Context, name string) (bool, string, error) {
	f.mu.Lock()
	opts, ok := f.volOpts[name]
	f.mu.Unlock()
	if !ok {
		for _, v := range f.Volumes {
			ok = ok || v.Name == name
		}
	}
	return ok, docker.DeviceOf(opts), f.rec("VolumeDevice", name)
}

func (f *Fake) ListVolumes(_ context.Context, labels map[string]string) ([]docker.VolumeInfo, error) {
	var out []docker.VolumeInfo
	for _, v := range f.Volumes {
		if matches(v.Labels, labels) {
			out = append(out, v)
		}
	}
	return out, f.rec("ListVolumes")
}

func (f *Fake) EnsureTool(context.Context) error {
	return f.rec("EnsureTool")
}

func (f *Fake) TarVolume(_ context.Context, name string, w io.Writer, _ bool) error {
	if _, err := w.Write(f.TarOut); err != nil {
		return err
	}
	if f.OnTar != nil {
		f.OnTar(name)
	}
	return f.rec("TarVolume", name)
}

func (f *Fake) UntarVolume(_ context.Context, name string, src io.Reader) error {
	b, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.Untarred = b
	hook := f.OnUntar
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return f.rec("UntarVolume", name)
}

// Pull fetches ref: one listed in Gone is there afterwards.
func (f *Fake) Pull(ctx context.Context, ref, _ string, _ io.Writer) error {
	if f.PullFor > 0 { // a slow registry; the caller's context ends it early
		select {
		case <-time.After(f.PullFor):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err := f.rec("Pull", ref)
	if err == nil {
		f.Gone = slices.DeleteFunc(f.Gone, func(g string) bool { return g == ref })
	}
	return err
}

func (f *Fake) LocalDigest(_ context.Context, ref string) (string, error) {
	if slices.Contains(f.Gone, ref) {
		return "", errors.Join(docker.ErrNotFound, f.rec("LocalDigest", ref))
	}
	return f.Digests[ref], f.rec("LocalDigest", ref)
}

func (f *Fake) Tag(_ context.Context, src, dst string) error {
	return f.rec("Tag", src, dst)
}

func (f *Fake) RemoveImage(_ context.Context, ref string) error {
	return f.rec("RemoveImage", ref)
}

func (f *Fake) EnsureBuilder(_ context.Context, name string, _ int) error {
	return f.rec("EnsureBuilder", name)
}

func (f *Fake) RemoveBuilder(_ context.Context, name string) error {
	return f.rec("RemoveBuilder", name)
}

// savedPrefix starts the tar Save writes (the image's ref), which Load reads.
const savedPrefix = "dockerfake-image:"

func (f *Fake) Save(_ context.Context, ref string, w io.Writer) error {
	if err := f.rec("Save", ref); err != nil {
		return err
	}
	_, err := io.WriteString(w, savedPrefix+ref)
	return err
}

// Load records the load of ref and reads the tar. A Save tar of ref makes it
// present again (out of Gone); any other tar is an image without ref.
func (f *Fake) Load(_ context.Context, ref string, r io.Reader) error {
	if err := f.rec("Load", ref); err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if string(b) != savedPrefix+ref {
		return fmt.Errorf("%w: the loaded tar does not hold %s", docker.ErrNotFound, ref)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Gone = slices.DeleteFunc(f.Gone, func(g string) bool { return g == ref })
	return nil
}

func (f *Fake) ListImages(_ context.Context, labels map[string]string) ([]docker.Image, error) {
	var out []docker.Image
	for _, im := range f.Images {
		if matches(im.Labels, labels) && !slices.ContainsFunc(im.Tags, func(t string) bool { return slices.Contains(f.Gone, t) }) {
			out = append(out, im)
		}
	}
	return out, f.rec("ListImages")
}

// PruneImages drops every labelled image not in keep from Images, except
// the InUse ones. Returns the ids removed.
func (f *Fake) PruneImages(_ context.Context, labels map[string]string, keep []string) ([]string, int64, error) {
	var removed []string
	var freed int64
	var left []docker.Image
	for _, im := range f.Images {
		if !matches(im.Labels, labels) || slices.Contains(keep, im.ID) || slices.Contains(f.InUse, im.ID) ||
			slices.ContainsFunc(im.Tags, func(t string) bool { return slices.Contains(keep, t) }) {
			left = append(left, im)
			continue
		}
		removed = append(removed, im.ID)
		freed += im.Size
	}
	f.Images = left
	return removed, freed, f.rec("PruneImages", keep...)
}

// PruneDangling answers the scripted Dangling count and bytes.
func (f *Fake) PruneDangling(_ context.Context, _ map[string]string) (int, int64, error) {
	return f.Dangling, f.DanglingBytes, f.rec("PruneDangling")
}

// BuildCachePrune answers the scripted CacheRemoved count and CacheTotal.
func (f *Fake) BuildCachePrune(_ context.Context, builder string, olderThan time.Duration) (int, string, error) {
	return f.CacheRemoved, f.CacheTotal, f.rec("BuildCachePrune", builder, olderThan.String())
}

func (f *Fake) Build(
	_ context.Context,
	builder, dir, dockerfile, tag string,
	_, _ map[string]string,
	_ io.Writer,
) (string, error) {
	return f.BuildID, f.rec("Build", builder, dir, dockerfile, tag)
}

func (f *Fake) Logs(_ context.Context, id string, _ int) (string, error) {
	f.mu.Lock()
	h, scripted := f.helpers[id]
	f.mu.Unlock()
	if scripted {
		out, _, _ := f.Helper(h)
		return out, f.rec("Logs", id)
	}
	return f.LogsOut, f.rec("Logs", id)
}

func (f *Fake) StreamLogs(ctx context.Context, id string, tail int) (<-chan string, func(), error) {
	f.mu.Lock()
	f.StreamTail = tail
	f.mu.Unlock()
	if f.StreamFn != nil {
		if err := f.rec("StreamLogs", id); err != nil {
			return nil, nil, err
		}
		return f.StreamFn(ctx, id)
	}
	ch := make(chan string, len(f.StreamOut))
	for _, l := range f.StreamOut {
		ch <- l
	}
	if f.StreamHold {
		var once sync.Once
		return ch, func() { once.Do(func() { close(ch) }) }, f.rec("StreamLogs", id)
	}
	close(ch)
	return ch, func() {}, f.rec("StreamLogs", id)
}

func (f *Fake) Exec(_ context.Context, id string, cmd []string) (string, error) {
	return f.execOut(cmd), f.rec("Exec", append([]string{id}, cmd...)...)
}

func (f *Fake) execOut(cmd []string) string {
	if f.ExecFn != nil {
		return f.ExecFn(cmd)
	}
	// the proof an operated postgres's pooler runs on its auth lookup:
	// the probe role found, the admin and the pooler role not
	if slices.ContainsFunc(cmd, func(a string) bool { return strings.Contains(a, ".get_auth(") }) {
		return "1,0,0"
	}
	return f.ExecOut
}

func (f *Fake) ExecStream(
	ctx context.Context,
	id string,
	cmd []string,
	stdin io.Reader,
) (io.Reader, func() error, error) {
	if f.ExecHang {
		pr, pw := io.Pipe()
		context.AfterFunc(ctx, func() { _ = pw.CloseWithError(ctx.Err()) })
		return pr, func() error { return nil }, f.rec("ExecStream", append([]string{id}, cmd...)...)
	}
	if stdin != nil {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, nil, err
		}
		f.mu.Lock()
		f.ExecIn = b
		f.mu.Unlock()
		rerr := f.rec("ExecStream", append([]string{id}, cmd...)...)
		f.mu.Lock()
		f.calls[len(f.calls)-1].Stdin = string(b)
		f.mu.Unlock()
		return strings.NewReader(f.execOut(cmd)), func() error { return nil }, rerr
	}
	err := f.rec("ExecStream", append([]string{id}, cmd...)...)
	return strings.NewReader(f.execOut(cmd)), func() error { return nil }, err
}

// ExecTTY is a net.Pipe: the caller gets one end, the test the other in
// TTYServer. Resizes are recorded.
func (f *Fake) ExecTTY(ctx context.Context, id string, cmd []string) (
	io.ReadWriteCloser, func(cols, rows uint) error, func() (int, error), error,
) {
	if err := f.rec("ExecTTY", append([]string{id}, cmd...)...); err != nil {
		return nil, nil, nil, err
	}
	if f.TTYHang {
		<-ctx.Done()
		return nil, nil, nil, ctx.Err()
	}
	a, b := net.Pipe()
	f.mu.Lock()
	f.TTYServer = b
	f.mu.Unlock()
	resize := func(cols, rows uint) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.Resizes = append(f.Resizes, [2]uint{cols, rows})
		return nil
	}
	return a, resize, func() (int, error) { return f.TTYExit, nil }, nil
}

// ExecAction calls Started with a new exec id, then OnAction (or exits 0 with
// no output). It is recorded as ExecAction with the container and command.
func (f *Fake) ExecAction(_ context.Context, id string, s docker.ActionSpec) (docker.ActionResult, error) {
	f.mu.Lock()
	f.ActionSpecs = append(f.ActionSpecs, s)
	execID := fmt.Sprintf("fake-exec-%d", len(f.ActionSpecs))
	f.mu.Unlock()
	if err := f.rec("ExecAction", append([]string{id}, s.Cmd...)...); err != nil {
		return docker.ActionResult{}, err
	}
	if s.Started != nil {
		if err := s.Started(execID); err != nil {
			return docker.ActionResult{ExecID: execID}, err
		}
	}
	if f.OnAction != nil {
		r, err := f.OnAction(id, s)
		if r.ExecID == "" {
			r.ExecID = execID
		}
		return r, err
	}
	return docker.ActionResult{ExecID: execID}, nil
}

// ExecExit answers OnActionExit, or unknown.
func (f *Fake) ExecExit(_ context.Context, execID string) (int, bool, error) {
	if f.OnActionExit != nil {
		code, ended := f.OnActionExit(execID)
		return code, ended, nil
	}
	return 0, false, nil
}

// ExecRunning answers OnActionRunning, or false.
func (f *Fake) ExecRunning(_ context.Context, execID string) (bool, error) {
	if f.OnActionRunning != nil {
		return f.OnActionRunning(execID)
	}
	return false, f.rec("ExecRunning", execID)
}

// ResizeLog is a copy of the resizes ExecTTY got.
func (f *Fake) ResizeLog() [][2]uint {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]uint(nil), f.Resizes...)
}

// subset: every label asked for is on the network.
func subset(want, have map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}
