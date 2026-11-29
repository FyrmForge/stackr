package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/clusterca"
	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/worker"
)

const (
	joinWorkerPort = "7443" // service.WorkerPort: where the head dials the worker
	joinBinary     = "/usr/local/bin/stackrd"
	joinInstaller  = "/usr/local/bin/stackr-install"
	nodeNameFile   = "node.name" // the name the panel gave this node, in the state dir
	joinUnitPath   = "/etc/systemd/system/stackr-worker.service"
)

// joinStatus is the part of the panel's join answer the installer reads.
type joinStatus struct {
	Status    string `json:"status"`
	NodeID    string `json:"node_id"`
	NodeName  string `json:"node_name"`
	WGAddress string `json:"wg_address"`
	CertPEM   string `json:"cert_pem"`
	CAPEM     string `json:"ca_pem"`
	// Mesh is the node's first mesh spec; the worker brings its tunnel up
	// from it, so the controller never dials the node outside the mesh.
	Mesh json.RawMessage `json:"mesh"`
}

// joinCall is one trip to the panel: the request, the polling, and the
// check that the CA the panel hands back is the one the command named.
type joinCall struct {
	panel  string // https://host, no path
	token  string
	caSHA  string // hex, lower case
	client *http.Client
	poll   time.Duration
	say    func(...any)
}

// joinPin is pinFor, except an installer with no digest of its own takes the
// one the panel named for ver (the panel serves its own build's installer).
func joinPin(ver, own, embedded, given string) (string, error) {
	if embedded == "" && given != "" {
		if !installspec.ValidDigest(given) {
			return "", fmt.Errorf("--digest %q is malformed", given)
		}
		return given, nil
	}
	return pinFor(ver, own, embedded)
}

// fingerprint is the SHA-256 of a CA cert, hex, as the panel prints it.
func fingerprint(pemBytes []byte) (string, error) {
	c, err := clusterca.ParseCertPEM(pemBytes)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(c.Raw)
	return hex.EncodeToString(h[:]), nil
}

// normalizeFP accepts the fingerprint as printed, with or without colons.
func normalizeFP(s string) (string, error) {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), ":", ""))
	if b, err := hex.DecodeString(s); err != nil || len(b) != sha256.Size {
		return "", errors.New("--ca-sha256 must be the 64 hex characters of the SHA-256 the panel printed")
	}
	return s, nil
}

// errBusy is the panel turning a call away for its rate limit; errUnknown
// is its 404 for a token it has nothing for (never spent, or past use).
var (
	errBusy    = errors.New("panel busy")
	errUnknown = errors.New("the panel does not know this join command")
)

func (j joinCall) post(ctx context.Context, path string, in any) (joinStatus, error) {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.panel+"/api/v1"+path, bytes.NewReader(body))
	if err != nil {
		return joinStatus{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := j.client.Do(req)
	if err != nil {
		return joinStatus{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return joinStatus{}, errBusy
	case http.StatusNotFound:
		return joinStatus{}, errUnknown
	}
	if resp.StatusCode/100 != 2 {
		return joinStatus{}, fmt.Errorf("panel answered %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var st joinStatus
	return st, json.Unmarshal(b, &st)
}

// run posts the request and waits for an admin. resume is a re-run of a
// command whose request may already be in: it asks where that stands first
// and posts only when the panel has none. A confirmed answer is accepted
// only when its CA matches the fingerprint and signed the cert.
func (j joinCall) run(ctx context.Context, csrPEM []byte, wgPub string, facts any, resume bool) (joinStatus, error) {
	var st joinStatus
	err := errUnknown
	if resume {
		st, err = j.post(ctx, "/join/status", map[string]string{"token": j.token})
		if err == nil {
			j.say("  picking up the join this command started before")
		}
	}
	if errors.Is(err, errUnknown) {
		st, err = j.post(ctx, "/join", map[string]any{
			"token": j.token, "csr": string(csrPEM), "wg_public_key": wgPub, "facts": facts,
		})
	}
	if errors.Is(err, errUnknown) {
		return st, errors.New("the panel does not know this join command: it expired or was used up. Get a new one in the panel (Nodes, Add node, or Rejoin on the node)")
	}
	if err != nil {
		return st, fmt.Errorf("join request: %w", err)
	}
	j.say("Go back to the panel and press Add: " + j.panel + "/-/admin/nodes")
	j.say("Waiting for an admin to confirm this node...")
	for st.Status != "confirmed" || len(st.Mesh) == 0 || string(st.Mesh) == "null" {
		if st.Status == "rejected" {
			return st, errors.New("the admin rejected this node")
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(j.poll):
		}
		next, err := j.post(ctx, "/join/status", map[string]string{"token": j.token})
		if errors.Is(err, errBusy) {
			continue // the panel's rate limit: keep waiting
		}
		if err != nil {
			return st, fmt.Errorf("join status: %w", err)
		}
		st = next
	}
	got, err := fingerprint([]byte(st.CAPEM))
	if err != nil {
		return st, fmt.Errorf("the panel's CA cert: %w", err)
	}
	if got != j.caSHA {
		return st, fmt.Errorf("the panel's cluster CA is %s, not the %s the command named: refusing to trust it", got, j.caSHA)
	}
	ca, _ := clusterca.ParseCertPEM([]byte(st.CAPEM))
	cert, err := clusterca.ParseCertPEM([]byte(st.CertPEM))
	if err != nil {
		return st, fmt.Errorf("the node cert: %w", err)
	}
	if err := cert.CheckSignatureFrom(ca); err != nil {
		return st, fmt.Errorf("the node cert is not signed by that CA: %w", err)
	}
	// Only the pinned cert is kept: cluster-ca.crt is read as a bundle, so an
	// extra root after it would be trusted without the pin.
	st.CAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}))
	if st.WGAddress == "" {
		return st, errors.New("the panel gave this node no address")
	}
	return st, nil
}

// workerUnit is the systemd unit for `stackrd worker`. The worker listens on
// its tunnel address only (bound before stackr0 has it, see worker.Run); it
// brings the tunnel up from its saved mesh spec at start, the first one from
// the join answer. --panel-url is where it recovers that spec when the
// controller goes quiet. After=docker.service keeps DOCKER-USER there.
func workerUnit(stateDir, wgAddr string, wgPort int, panel string) string {
	return fmt.Sprintf(`[Unit]
Description=stackr worker
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
ExecStart=%[1]s worker --state-dir %[2]s --addr %[4]s:%[3]s --wg-port %[5]d --panel-url %[6]s
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`, joinBinary, stateDir, joinWorkerPort, wgAddr, wgPort, panel)
}

// join is `stackr-install join`: turn this machine into a worker node of
// the panel named by the command an admin copied.
func join(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("stackr-install join", flag.ContinueOnError)
	panel := fs.String("panel", "", "the panel's URL, https://... (required)")
	token := fs.String("token", "", "the join token (required)")
	caSHA := fs.String("ca-sha256", "", "SHA-256 of the cluster CA cert, as the panel printed (required)")
	stateDir := fs.String("state-dir", "/var/lib/stackr-worker", "where the worker keeps its certs and state")
	release := fs.String("version", "", "release to install (default: this installer's own)")
	pin := fs.String("digest", "", "image digest of --version, from the panel; used only when this installer carries none")
	dry := fs.Bool("dry-run", false, "print what would change, change nothing")
	wgPort := fs.Int("wg-port", mesh.DefaultPort, "UDP port of this node's mesh WireGuard")
	yes := fs.Bool("yes", false, "install Docker with Docker's install script without asking, when it is missing")
	verbose := fs.Bool("verbose", false, "show each command's own output: image pulls, container ids")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := checkWGPort(*wgPort); err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimRight(*panel, "/"))
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "":
		return errors.New("--panel must be the panel's https URL, like https://stkr.example.com")
	case *token == "":
		return errors.New("--token is missing")
	}
	fp, err := normalizeFP(*caSHA)
	if err != nil {
		return err
	}
	ver, err := checkVersion(*release, version)
	if err != nil {
		return err
	}
	r := runner{dry: *dry, out: out, verbose: *verbose}
	if !r.dry && os.Geteuid() != 0 {
		return errors.New("run as root: joining installs packages and a system service")
	}

	r.say("Joining", u.String(), "as a stackr worker")
	if err := r.ensureDocker(ctx, *yes); err != nil {
		return err
	}
	// A rejoin runs on a box that already is a worker: its own services
	// hold the ports, and its networks already sit in stackr's ranges.
	_, err = os.Stat(filepath.Join(*stateDir, "node.crt"))
	fresh := err != nil
	oldID := oldNodeID(*stateDir)
	// A box with no node cert left but stackr's mesh or networks still on it
	// has no membership to keep: clear them, the reserved-range check would
	// refuse them.
	if fresh && (meshUp() || len(stackrBridges(ctx)) > 0) {
		r.say("  this box still carries stackr's mesh or networks from before; clearing them")
		clearOld(ctx, r, *stateDir)
	}
	miss := requirements(gatherHost(ctx), true, fresh)
	if fresh && !r.dry {
		ps := fixedPorts(true, *wgPort)
		if meshUp() {
			ps = ps[1:]
		}
		miss = append(miss, busyPorts(ps, hostBusy)...)
	}
	if err := failRequirements(r, miss); err != nil {
		return err
	}
	if err := r.ensureWireGuard(ctx); err != nil {
		return err
	}
	if _, err := r.ensureLogCap(ctx); err != nil { // a rejoin's old worker restarts with Docker
		return err
	}
	r.conntrackAcct() // tile traffic on this node
	if err := r.mkdir(*stateDir, 0o700); err != nil {
		return err
	}
	// The installer the panel serves is built inside the panel image, so it
	// cannot carry that image's digest: the panel passes it on the command.
	dg, err := joinPin(ver, version, digest, *pin)
	if err != nil {
		return err
	}
	if err := r.fetchWorker(ctx, installspec.Image(ver), dg); err != nil {
		return err
	}
	if r.dry {
		r.say("  would request to join, wait for confirmation, write node.crt, node.key and cluster-ca.crt to", *stateDir,
			"and start stackr-worker.service")
		return nil
	}

	key, kb, resume, err := joinKey(*stateDir, *token)
	if err != nil {
		return err
	}
	csr, err := clusterca.NewCSR(key)
	if err != nil {
		return err
	}
	// a resumed join already sent its WireGuard key: keep it
	if !fresh && !resume {
		if err := dropWGKeys(*stateDir); err != nil {
			return err
		}
	}
	wgPub, err := worker.EnsureWGKey(*stateDir) // the worker reads the same wg.key later
	if err != nil {
		return err
	}
	r.say("  made this node's keys")
	j := joinCall{panel: u.String(), token: *token, caSHA: fp, poll: 10 * time.Second, say: r.say,
		client: &http.Client{Timeout: 30 * time.Second}}
	hf := worker.HostFacts()
	st, err := j.run(ctx, csr, wgPub, map[string]any{
		"kernel": hf.Kernel, "cpus": hf.CPUs, "mem_bytes": hf.MemBytes, "arch": hf.Arch,
		"interfaces": worker.Interfaces(), "wg_port": *wgPort, "stackr_bridges": stackrBridges(ctx),
		"docker_networks": dockerNetNames(ctx), // so a refusal names the network, not its bridge
	}, resume)
	if err != nil {
		return err
	}
	r.say("  confirmed: node", st.NodeID, "at", st.WGAddress)
	// Before the new state: the old mesh.json names the exit links to clear.
	if staleMembership(oldID, st.NodeID) {
		r.say("  this box was another node before (" + oldID + "); clearing its mesh, networks and containers")
		clearOld(ctx, r, *stateDir)
	}
	if err := writeJoinState(*stateDir, st, kb); err != nil {
		return err
	}
	var spec worker.MeshSpec
	if err := json.Unmarshal(st.Mesh, &spec); err != nil {
		return fmt.Errorf("the node's mesh spec: %w", err)
	}
	if err := worker.ResetTrust(filepath.Join(*stateDir, "cluster-ca.crt"), pinnedRoots(spec.TrustRoots, fp), spec.ControllerSerials); err != nil {
		return err
	}
	if err := os.WriteFile(joinUnitPath, []byte(workerUnit(*stateDir, strings.Split(st.WGAddress, "/")[0], *wgPort, u.String())), 0o644); err != nil {
		return err
	}
	if err := r.ensureFirewallBoot(ctx, filepath.Join(*stateDir, worker.StateFile)); err != nil {
		return err
	}
	// restart, not enable --now: on a rejoin the old worker still runs, on
	// the old cert and trust.
	for _, c := range [][]string{{"daemon-reload"}, {"enable", "stackr-worker.service"}, {"restart", "stackr-worker.service"}} {
		if err := r.run(ctx, "systemctl", c...); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(*stateDir, pendingFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r.say("This node is a worker now.")
	r.say("Continue setup in the panel:")
	r.say(" ", nodeLink(u.String(), st.NodeID))
	return nil
}

// pendingFile, in the state dir, keeps a join that has not finished: the
// hash of its token and the node key its request carried, so the same
// command run again resumes it instead of failing on a spent token.
const pendingFile = "join.pending"

// joinKey is this join's node key: the one an earlier run of the same
// command made and sent (resume), else a new one, kept before it is sent.
func joinKey(stateDir, token string) (key crypto.Signer, keyPEM []byte, resume bool, err error) {
	h := sha256.Sum256([]byte(token))
	tag, path := hex.EncodeToString(h[:]), filepath.Join(stateDir, pendingFile)
	if b, err := os.ReadFile(path); err == nil {
		if first, rest, ok := strings.Cut(string(b), "\n"); ok && first == tag {
			if k, err := clusterca.ParseKeyPEM([]byte(rest)); err == nil {
				return k, []byte(rest), true, nil
			}
		}
	}
	k, err := clusterca.NewKey()
	if err != nil {
		return nil, nil, false, err
	}
	if keyPEM, err = clusterca.KeyPEM(k); err != nil {
		return nil, nil, false, err
	}
	return k, keyPEM, false, os.WriteFile(path, append([]byte(tag+"\n"), keyPEM...), 0o600)
}

// oldNodeID is the node id in the box's old node cert, "" when there is none.
func oldNodeID(stateDir string) string {
	b, err := os.ReadFile(filepath.Join(stateDir, "node.crt"))
	if err != nil {
		return ""
	}
	c, err := clusterca.ParseCertPEM(b)
	if err != nil {
		return ""
	}
	return c.Subject.CommonName
}

// staleMembership: the box was a node the panel no longer has (forgotten,
// or of another cluster), so the join made a new node. A rejoin keeps the
// node's id and its envs, which must stay running.
func staleMembership(oldID, newID string) bool {
	return oldID != "" && oldID != newID
}

// clearOld takes a former node's leftovers off the box, as an uninstall
// without --purge does: the worker service, stackr's containers and networks,
// its firewall rules and mesh, and the proxy's certificates. Env volumes,
// images and the state dir stay. A
// failure is a warning: the join goes on, the new worker sets its mesh again.
func clearOld(ctx context.Context, r runner, stateDir string) {
	err := uninstallEnv{r: r, read: read, yes: true, formerNode: true, stateDir: stateDir, installDir: envOr("STACKR_DATA_DIR", "/var/lib/stackr")}.run(ctx, false)
	if err != nil {
		r.say("  warning: clearing the old node:", err)
	}
}

// nodeLink opens the node's drawer on the panel's cluster map.
func nodeLink(panel, nodeID string) string {
	return panel + "/-/cluster?drawer=" + url.QueryEscape("node:"+nodeID)
}

// pinnedRoots keeps the roots of a join answer whose fingerprint is the
// --ca-sha256 pin. The answer is vouched for by that pin alone, so an extra
// root in it is one the admin never named; the rollover pair reaches the
// node later over mTLS.
func pinnedRoots(pems []string, pin string) []string {
	var out []string
	for _, p := range pems {
		if fp, err := fingerprint([]byte(p)); err == nil && fp == pin {
			out = append(out, p)
		}
	}
	return out
}

// writeJoinState puts what the join answer gave next to the node's key:
// certs, the first mesh spec and the node's name (uninstall --purge asks for
// it; an older panel names none, and then no file is written).
func writeJoinState(stateDir string, st joinStatus, keyPEM []byte) error {
	files := map[string]struct {
		b    []byte
		mode os.FileMode
	}{
		"node.key": {keyPEM, 0o600}, "node.crt": {[]byte(st.CertPEM), 0o644}, "cluster-ca.crt": {[]byte(st.CAPEM), 0o644},
		worker.MeshFile: {st.Mesh, 0o600},
	}
	if st.NodeName != "" {
		files[nodeNameFile] = struct {
			b    []byte
			mode os.FileMode
		}{[]byte(st.NodeName + "\n"), 0o644}
	}
	for name, f := range files {
		if err := os.WriteFile(filepath.Join(stateDir, name), f.b, f.mode); err != nil {
			return err
		}
	}
	return nil
}

// dropWGKeys removes the mesh and exit keys of a box that joined before, so
// a rejoin (after break glass, say) comes back on new WireGuard keys.
func dropWGKeys(stateDir string) error {
	for _, f := range []string{"wg.key", "exit.key", "wg.key.prev", "exit.key.prev"} {
		if err := os.Remove(filepath.Join(stateDir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// run runs one command on the box, its output going to the installer's.
func (r runner) run(ctx context.Context, name string, args ...string) error {
	if r.dry {
		r.say("  would run:", name, quote(args))
		return nil
	}
	r.say(" ", name, strings.Join(args[:min(2, len(args))], " "))
	if err := r.exec(ctx, name, args...); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args[:min(2, len(args))], " "), err)
	}
	return nil
}

func have(name string) bool { _, err := exec.LookPath(name); return err == nil }

// ensureWireGuard makes sure the kernel has WireGuard. The worker talks to it
// through netlink, so no userspace tools are needed. A container shares the
// host's kernel: there the module must already be loaded on the host.
func (r runner) ensureWireGuard(ctx context.Context) error {
	if _, err := os.Stat("/sys/module/wireguard"); err == nil {
		r.say("  have wireguard")
		return nil
	}
	if err := r.run(ctx, "modprobe", "wireguard"); err != nil {
		return fmt.Errorf("wireguard: the kernel has no module (in a container, load it on the host): %w", err)
	}
	return nil
}

// fetchWorker puts the release's stackrd and stackr-install on the host,
// taking them out of the panel image (the one place releases publish them).
func (r runner) fetchWorker(ctx context.Context, image, dg string) error {
	const tmp = "stackr-worker-extract"
	if err := r.pull(ctx, image, dg); err != nil {
		return err
	}
	r.say("  taking stackrd out of the image")
	if r.exists(ctx, "container", tmp) { // a run that died halfway left it
		_ = r.quietDocker(ctx, "rm", "-f", tmp)
	}
	if err := r.quietDocker(ctx, "create", "--name", tmp, image); err != nil {
		return err
	}
	// stackrd is required. The installer is best effort: an image from
	// before releases carried it has none, and uninstall then comes from
	// the installer the admin already has.
	err := r.quietDocker(ctx, "cp", tmp+":/stackrd", joinBinary+".new")
	instErr := errors.New("skipped")
	if err == nil {
		instErr = r.quietDocker(ctx, "cp", tmp+":/stackr-install", joinInstaller+".new")
	}
	_ = r.quietDocker(ctx, "rm", "-f", tmp)
	if err != nil {
		return err
	}
	if r.dry {
		return nil
	}
	if err := os.Chmod(joinBinary+".new", 0o755); err != nil {
		return err
	}
	if instErr == nil {
		if err := os.Chmod(joinInstaller+".new", 0o755); err != nil {
			return err
		}
		if err := os.Rename(joinInstaller+".new", joinInstaller); err != nil {
			return err
		}
	} else {
		r.say("  this release's image carries no stackr-install; keeping the installed one")
	}
	return os.Rename(joinBinary+".new", joinBinary) // rename: a running worker keeps its old file
}

// stackrBridges are the host interfaces of the Docker networks stackr made
// (label stackr.managed): a rejoining box still carries them, and the
// controller's reserved-range check skips them there. A user-defined bridge
// network's interface is br- and the first 12 of its id.
func stackrBridges(ctx context.Context) []string {
	ids, _ := read(ctx, "docker", "network", "ls", "-q", "--no-trunc", "--filter", "label=stackr.managed=true")
	out := []string{}
	for _, id := range strings.Fields(ids) {
		if len(id) >= 12 {
			out = append(out, "br-"+id[:12])
		}
	}
	return out
}
