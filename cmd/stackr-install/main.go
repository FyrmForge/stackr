// Command stackr-install installs stackr on a bare Docker host: data dir,
// master key, recovery key, the proxy and the panel containers. Re-running it converges:
// every step looks before it writes.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/term"

	"github.com/FyrmForge/stackr/internal/cliconfig"
	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/panelmaint"
	"github.com/FyrmForge/stackr/internal/worker"
)

// version is set at build time via ldflags: the release this binary installs.
var version = "dev"

// digest is set at build time via ldflags by the release workflow: the
// sha256 digest of this release's panel image, which the registry answered to
// the push. Empty in a dev or rig build.
var digest = ""

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "stackr-install:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "restore" {
		return restore(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "join" {
		return join(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "uninstall" {
		return uninstall(ctx, args[1:], out, os.Stdin)
	}
	if len(args) > 0 && args[0] == "disk-check" {
		return diskCheck(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "docker-logcap" {
		return dockerLogCap(ctx, out)
	}
	if len(args) > 0 && args[0] == "firewall-unit" {
		return firewallUnitCmd(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "firewall-boot" {
		return firewallBootCmd(ctx, args[1:], out)
	}
	fs := flag.NewFlagSet("stackr-install", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), `Usage: stackr-install [flags]
       stackr-install restore | join | uninstall | docker-logcap [flags]
       stackr-install disk-check

With no subcommand it installs stackr on this host, or converges an install
on the answers it saved. The subcommands:
  restore        bring a panel back from a backup on a bare host
  join           join this host to a stackr server as a node
  uninstall      take stackr off this host
  docker-logcap  cap Docker's container logs (stackrd runs it on the host)
  disk-check     start the node disk mount units, so a disk attached after boot
                 comes back without a reboot (the panel's restart loop follows)
Each takes -h for its own flags.

Flags:
`)
		fs.PrintDefaults()
	}
	in := installspec.Input{DataDir: "/var/lib/stackr"}
	if d := os.Getenv("STACKR_DATA_DIR"); d != "" {
		in.DataDir = d
	}
	fs.StringVar(&in.Root, "domain", "", "root domain; tiles get names under it (required)")
	fs.StringVar(&in.PanelHost, "panel-host", "", "the panel's own name (default stkr.<domain>)")
	fs.BoolVar(&in.HTTPS, "https", true, "serve HTTPS with automatic certificates")
	fs.StringVar(&in.Email, "email", "", "ACME contact address (required with --https)")
	fs.StringVar(&in.Proxies, "proxy", "", "CDN or load balancer ranges whose X-Forwarded-For is trusted")
	fs.StringVar(&in.HTTPPort, "http-port", "80", "host port for HTTP")
	fs.StringVar(&in.HTTPSPort, "https-port", "443", "host port for HTTPS")
	release := fs.String("version", "", "release to install (default: this installer's own)")
	dry := fs.Bool("dry-run", false, "print what would change, change nothing")
	adminEmail := fs.String("admin-email", "", "the stackr admin's email; the password comes from "+passwordEnv+" or a prompt")
	fs.StringVar(&in.NodeName, "node-name", "", "the controller's node name on a fresh install (default: this machine's hostname)")
	fs.IntVar(&in.WGPort, "wg-port", 0, fmt.Sprintf("UDP port of the controller's mesh WireGuard (default %d)", mesh.DefaultPort))
	allowDown := fs.Bool("allow-downgrade", false, "move the panel to an older release than it runs (migrations may not reverse)")
	yes := fs.Bool("yes", false, "ask nothing: install Docker with Docker's install script when it is missing, and skip the questions (flags give the answers)")
	verbose := fs.Bool("verbose", false, "show each command's own output: image pulls, container ids")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unknown command %q: run with flags only, or one of restore, join, uninstall, docker-logcap, disk-check (-h lists them)", fs.Arg(0))
	}
	if in.WGPort != 0 {
		if err := checkWGPort(in.WGPort); err != nil {
			return err
		}
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	ver, err := checkVersion(*release, version)
	if err != nil {
		return err
	}
	image := installspec.Image(ver)
	dg, err := pinFor(ver, version, digest)
	if err != nil {
		return err
	}
	r := runner{dry: *dry, out: out, verbose: *verbose}

	if !r.dry {
		if err := preflight(ctx, r, *yes); err != nil {
			return err
		}
	}

	// A re-run converges on the saved answers; a flag given must still
	// match them (checked below). Only a fresh install makes the admin; so
	// does a re-run of one that failed before its panel came up.
	saved, err := installspec.Load(in.DataDir)
	fresh := err != nil
	if fresh {
		in.InstallID = newInstallID()
		if in.NodeName == "" {
			h, _ := os.Hostname()
			in.NodeName = installspec.CleanNodeName(h)
		}
		// the prompt checks it too, but --yes, a flag or no terminal skip it
		if in.NodeName, err = installspec.CheckNodeName(in.NodeName); err != nil {
			return fmt.Errorf("--node-name: %w", err)
		}
	} else {
		fillFrom(&in, saved, given)
	}
	if !r.dry {
		if fresh {
			r.pruneStackrNets(ctx, read)
		}
		miss := requirements(gatherHost(ctx), false, fresh)
		if fresh {
			miss = append(miss, busyPorts(controllerPorts(in.WGPort, meshUp()), hostBusy)...)
		}
		if err := failRequirements(r, miss); err != nil {
			return err
		}
	}
	password := os.Getenv(passwordEnv)
	noPanel := false
	if !fresh && !r.dry {
		id, _ := panelVersion(ctx)
		noPanel = id == ""
	}
	needAdmin := fresh || noPanel || given["admin-email"]
	if term.IsTerminal(int(os.Stdin.Fd())) && (fresh || noPanel) && !*yes {
		a := answers{root: in.Root, panel: in.PanelHost, email: in.Email, proxies: in.Proxies, adminEmail: *adminEmail, node: in.NodeName,
			https: map[bool]string{true: "Yes", false: "No"}[in.HTTPS]} // a given --https steers the follow-ups
		summary := func() string { return summaryText(a) }
		qs := installQuestions(&a, given, fresh, needAdmin, *adminEmail != "", password != "", summary)
		if err := ask(qs); err != nil {
			return err
		}
		if a.next == nextCancel {
			return errCancelled
		}
		r.dry = r.dry || a.next == nextDryRun
		apply(&in, a, given, adminEmail)
		if password == "" {
			password = a.password
		}
	}
	if needAdmin {
		switch {
		case *adminEmail == "":
			return errors.New("the admin's email is missing: pass --admin-email, or run in a terminal to be asked")
		case password == "":
			return fmt.Errorf("the admin's password is missing: set %s, or run in a terminal to be asked", passwordEnv)
		}
		if *adminEmail, err = checkEmail(*adminEmail); err != nil {
			return fmt.Errorf("--admin-email: %w", err)
		}
		if _, err := checkPassword(password); err != nil {
			return fmt.Errorf("%s: %w", passwordEnv, err)
		}
	}
	// Our own proxy holds the ports on a re-run.
	proxyUp := r.exists(ctx, "container", installspec.ProxyName)
	busy := portBusy
	if r.dry || proxyUp {
		busy = nil
	}
	if err := check(&in, busy); err != nil {
		return err
	}
	if in.HTTPS && fresh && !r.dry {
		if note := dnsNote(in.PanelHost, net.LookupHost, net.InterfaceAddrs); note != "" {
			r.say("warning:", note)
		}
	}
	in.Bind = r.bridgeGateway(ctx)
	in.BridgeSubnet = r.bridgeSubnet(ctx)
	in.DockerRoot = r.dockerRoot(ctx)

	// A re-run with other answers would leave the running containers
	// disagreeing with the saved ones the upgrade rebuilds from. Bind and
	// BridgeSubnet are read off the box, not answered, so they never count:
	// an install.json from before a field existed still re-runs.
	if old, err := installspec.Load(in.DataDir); err == nil &&
		!reflect.DeepEqual(withBox(old, in), in) {
		return fmt.Errorf("already installed with other answers (%s); change them there or reinstall from a clean data dir",
			filepath.Join(in.DataDir, installspec.File))
	}

	// The journal first: a move or layout change in progress is seen (and a
	// layout change undone) before any key or container is touched.
	if err := r.panelDB(ctx, in); err != nil {
		return err
	}

	// Decided before anything is written: a refused downgrade changes nothing.
	panelID, cur := panelVersion(ctx)
	mv := stay
	if panelID != "" {
		mv = decide(cur, ver)
	}
	if mv == down && !*allowDown {
		return downgradeErr(cur, ver)
	}

	r.say("Installing stackr", ver)
	// Before any container is made; on an existing box the restart bounces
	// the running panel, which the upgrade's archive step needs back.
	restarted, err := r.ensureLogCap(ctx)
	if err != nil {
		return err
	}
	if err := r.ensureFirewallBoot(ctx, filepath.Join(in.DataDir, "keys", worker.StateFile)); err != nil {
		return err
	}
	if restarted && panelID != "" {
		if err := waitHealthy(ctx, in); err != nil {
			return err
		}
	}
	if err := r.mkdir(filepath.Join(in.DataDir, "keys"), 0o700); err != nil {
		return err
	}
	if err := r.masterKey(in.DataDir); err != nil {
		return err
	}
	newKey, err := r.recoveryKey(in.DataDir)
	if err != nil {
		return err
	}
	shownKey, waiting := unsavedShown(newKey, fresh || noPanel)
	if waiting && !r.dry {
		r.say("  An unsaved recovery key waits in the panel, Backups.")
	}
	newKey = shownKey
	if err := r.write(filepath.Join(in.DataDir, installspec.File),
		func() error { return installspec.Save(in) }); err != nil {
		return err
	}
	in.DisksBind = installspec.HostDisksBind("") // decided per run, never saved
	r.conntrackAcct()
	if err := r.pull(ctx, image, dg); err != nil {
		return err
	}
	if !r.exists(ctx, "volume", installspec.ProxyVolume) {
		if err := r.docker(ctx, "volume", "create", installspec.ProxyVolume); err != nil {
			return err
		}
	}
	if mv != stay {
		r.say("  moving the panel from", cmp.Or(cur, "a dev build"), "to", ver)
		if err := runSteps(ctx, r.upgradeSteps(in, panelID, ver, proxyUp)); err != nil {
			return err
		}
	} else {
		if err := r.ensureProxy(ctx, image, in, proxyUp); err != nil {
			return err
		}
		if err := r.ensureRegistry(ctx, in.DataDir); err != nil {
			return err
		}
		// The panel may be renamed stackr-<version> by an upgrade; its label
		// is what stays.
		if panelID != "" {
			r.say("  have panel", panelID)
			// A panel made before the disks bind never gets it from its own
			// upgrade (the old code builds the spec), so recreate it once.
			if in.DisksBind && !r.dry && !r.hasDisksBind(ctx, panelID) {
				if err := r.rebindPanel(ctx, in, panelID, ver); err != nil {
					return err
				}
			}
		} else if err := r.runPanel(ctx, image, in); err != nil {
			return err
		}
	}
	if err := r.write(wrapperPath,
		func() error { return os.WriteFile(wrapperPath, []byte(wrapper(in.DataDir)), 0o755) }); err != nil {
		return err
	}
	cli := false
	if needAdmin {
		apiKey, err := r.createAdmin(ctx, in, image, *adminEmail, password)
		if err != nil {
			return fmt.Errorf("admin: %w; stackr is installed without its admin. Re-run: %s=<password> stackr-install --admin-email %s",
				err, passwordEnv, *adminEmail)
		}
		if apiKey != "" {
			// Not fatal: the recovery key below is shown only this once.
			if err := r.loginCLI(in, apiKey, ""); err != nil {
				r.say("  cli login:", err.Error())
			} else {
				cli = true
			}
		}
	}
	admin := ""
	if needAdmin {
		admin = *adminEmail
	}
	_, _ = fmt.Fprint(out, doneText(in, newKey, admin, cli, r.dry))
	return nil
}

// dnsNote is what to say before the certificate is asked for when host does
// not point at this box: "" when it does, or when that cannot be told (an
// address behind NAT or a CDN shows as someone else's, so a mismatch is
// only a heads-up).
func dnsNote(host string, lookup func(string) ([]string, error), addrs func() ([]net.Addr, error)) string {
	ips, err := lookup(host)
	if err != nil || len(ips) == 0 {
		return host + " does not resolve yet; point its DNS at this server before the certificate can be issued"
	}
	local, _ := addrs()
	for _, a := range local {
		if ipn, ok := a.(*net.IPNet); ok && slices.Contains(ips, ipn.IP.String()) {
			return ""
		}
	}
	return host + " resolves to " + strings.Join(ips, ", ") + ", none of this box's addresses; fine behind NAT or a CDN, else fix its DNS before the certificate is asked for"
}

// ensureProxy creates the proxy, or replaces one made from another spec (an
// older image, no admin socket mount) keeping the stackr-caddy volume.
func (r runner) ensureProxy(ctx context.Context, image string, in installspec.Input, up bool) error {
	// A crashed earlier swap left the old proxy aside: put it back when the
	// main one is gone, drop it when the main one runs.
	aside := installspec.ProxyName + "-old"
	if r.exists(ctx, "container", aside) {
		if up {
			if err := r.docker(ctx, "rm", "-f", aside); err != nil {
				return err
			}
		} else {
			if err := r.docker(ctx, "rename", aside, installspec.ProxyName); err != nil {
				return err
			}
			if err := r.docker(ctx, "start", installspec.ProxyName); err != nil {
				return err
			}
			up = true
		}
	}
	want := installspec.Proxy(image, in)
	if !up {
		return r.docker(ctx, want.RunArgs()...)
	}
	have, _ := read(ctx, "docker", "inspect", "-f", `{{index .Config.Labels "`+installspec.LabelSpec+`"}}`, installspec.ProxyName)
	if strings.TrimSpace(have) == want.Labels[installspec.LabelSpec] {
		r.say("  have", installspec.ProxyName)
		return nil
	}
	r.say("  replacing", installspec.ProxyName, "(its spec changed)")
	// Set the old one aside and stop it (that frees the ports); it comes back
	// if the new one will not run, so a failure never leaves the box proxyless.
	if err := r.docker(ctx, "rename", installspec.ProxyName, aside); err != nil {
		return err
	}
	if err := r.docker(ctx, "stop", aside); err != nil {
		return r.rollbackProxy(ctx, aside, err)
	}
	if err := r.docker(ctx, want.RunArgs()...); err != nil {
		return r.rollbackProxy(ctx, aside, err)
	}
	return r.docker(ctx, "rm", "-f", aside)
}

// rollbackProxy removes what the failed run left and restarts the old proxy.
func (r runner) rollbackProxy(ctx context.Context, aside string, cause error) error {
	r.say("  proxy swap failed, restoring the old one")
	_ = r.docker(ctx, "rm", "-f", installspec.ProxyName)
	if err := r.docker(ctx, "rename", aside, installspec.ProxyName); err != nil {
		return fmt.Errorf("%w; restore old proxy: %v", cause, err)
	}
	if err := r.docker(ctx, "start", installspec.ProxyName); err != nil {
		return fmt.Errorf("%w; restart old proxy: %v", cause, err)
	}
	return cause
}

// passwordEnv carries the admin password on an unattended run: never a flag,
// which shell history and ps would keep.
const passwordEnv = "STACKR_ADMIN_PASSWORD"

// fillFrom takes each answer not given as a flag from the saved install.
func fillFrom(in *installspec.Input, saved installspec.Input, given map[string]bool) {
	for flag, pick := range map[string]func(){
		"domain":     func() { in.Root = saved.Root },
		"panel-host": func() { in.PanelHost = saved.PanelHost },
		"https":      func() { in.HTTPS = saved.HTTPS },
		"email":      func() { in.Email = saved.Email },
		"proxy":      func() { in.Proxies = saved.Proxies },
		"http-port":  func() { in.HTTPPort = saved.HTTPPort },
		"https-port": func() { in.HTTPSPort = saved.HTTPSPort },
		"wg-port":    func() { in.WGPort = saved.WGPort },
		"node-name":  func() { in.NodeName = saved.NodeName },
	} {
		if !given[flag] {
			pick()
		}
	}
	in.InstallID = saved.InstallID
}

// apply copies the asked answers into the install; given flags stay.
func apply(in *installspec.Input, a answers, given map[string]bool, adminEmail *string) {
	in.Root, in.PanelHost, in.Email, in.Proxies = a.root, a.panel, a.email, a.proxies
	if a.node != "" {
		in.NodeName = a.node
	}
	if !given["https"] {
		in.HTTPS = a.https != "No"
	}
	if a.adminEmail != "" {
		*adminEmail = a.adminEmail
	}
}

// summaryText is what the install will be, shown before the last pick.
func summaryText(a answers) string {
	scheme := "https"
	if a.https == "No" {
		scheme = "http"
	}
	s := fmt.Sprintf("\n  Panel   %s://%s\n  Tiles   *.%s\n", scheme, a.panel, strings.TrimPrefix(a.root, "*."))
	if a.adminEmail != "" {
		s += fmt.Sprintf("  Admin   %s\n", a.adminEmail)
	}
	return s
}

// createAdmin waits for the panel, then makes the admin inside it; the
// password goes in on stdin so no flag, env or inspect ever holds it. It
// answers the admin's first API key, for the CLI on this box.
func (r runner) createAdmin(ctx context.Context, in installspec.Input, image, email, password string) (string, error) {
	if r.dry {
		r.say("  would create the admin", email)
		return "", nil
	}
	if err := waitHealthy(ctx, in); err != nil {
		return "", err
	}
	panel, err := read(ctx, "docker", "ps", "-q", "--filter", "label="+installspec.LabelRole+"=panel")
	if err != nil || panel == "" {
		return "", errors.New("the panel container is not running")
	}
	panel = strings.Fields(panel)[0]
	// An older panel has no create-admin: its stackrd would boot a second
	// server instead. Only this installer's own image is asked.
	if got, _ := read(ctx, "docker", "inspect", "-f", "{{.Config.Image}}", panel); got != image {
		return "", fmt.Errorf("the panel runs %s, not %s; upgrade it from the panel first", got, image)
	}
	check := exec.CommandContext(ctx, "docker", "exec", panel, "/stackrd", "create-admin", "--check")
	if err := check.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 3 {
			r.say("  have an admin")
			return "", nil
		}
		return "", fmt.Errorf("check for an admin: %w", err)
	}
	r.say("  creating the admin", email)
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", panel, "/stackrd", "create-admin", "--email", email)
	cmd.Stdin = strings.NewReader(password + "\n")
	b, err := cmd.CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(b)); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return adminKey(string(b)), nil
}

// adminKey is the API key on stackrd create-admin's "api key: " line.
func adminKey(out string) string { return outLine(out, "api key: ") }

// outLine is the rest of the first line of out that starts with prefix.
func outLine(out, prefix string) string {
	for l := range strings.Lines(out) {
		if k, ok := strings.CutPrefix(strings.TrimSpace(l), prefix); ok {
			return k
		}
	}
	return ""
}

// waitHealthy polls the panel's health route; a first boot migrates first.
func waitHealthy(ctx context.Context, in installspec.Input) error {
	address := panelmaint.DirectAddress(in.Bind, installspec.PanelPort)
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		if panelmaint.Healthy(ctx, in.DataDir, address) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the panel did not come up within 90s; see docker logs %s", installspec.PanelName)
		case <-time.After(time.Second):
		}
	}
}

// wrapper runs the CLI inside the panel: with a domain the panel publishes
// nothing, so when the proxy or DNS is broken this is the way in.
// step 4: the CLI speaks HTTP only, so /stackr must dial $HOST:$PORT from
// the panel's env (the bridge gateway, not localhost) and needs a way to
// authenticate from inside the container.
// The CLI's login lives in the data dir (mounted at the same path in the
// panel): in the container's home it went with every upgrade's recreate.
const wrapperPath = "/usr/local/bin/stkr"

// legacyWrapperPath is the name boxes installed before the rename have. An
// install or upgrade never touches it; only uninstall removes it.
const legacyWrapperPath = "/usr/local/bin/stackr"

// The STACKR_* variables the CLI reads (STACKR_KEY, STACKR_ORG, the backup
// keys) are passed on by name, so their values stay off argv.
func wrapper(dataDir string) string {
	return `#!/bin/sh
envs=""
for v in $(env | sed -n 's/^\(STACKR_[A-Z0-9_]*\)=.*/\1/p'); do [ "$v" = STACKR_CONFIG ] || envs="$envs -e $v"; done
exec docker exec -i $envs -e STACKR_CONFIG=` + filepath.Join(dataDir, "cli.json") + ` "$(docker ps -q --filter label=stackr.role=panel | head -n1)" /stackr "$@"
`
}

// preflight refuses a box that cannot be installed on.
func preflight(ctx context.Context, r runner, yes bool) error {
	if os.Geteuid() != 0 {
		return errors.New("run as root (docker, /var/lib and port 80 all need it)")
	}
	return r.ensureDocker(ctx, yes)
}

// portBusy dials first: in a non-root run a low port cannot be bound
// whether it is taken or not.
func portBusy(port string) bool {
	if c, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
		_ = c.Close()
		return true
	}
	l, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return true
	}
	_ = l.Close()
	return false
}

// runner is the only thing that changes the box. dry prints each change
// instead; reads always run for real.
type runner struct {
	dry bool
	out io.Writer
	// verbose shows each command's own output (pull progress, container
	// ids); without it a step is its one line, and only a failure shows
	// what the command said.
	verbose bool
}

func (r runner) say(a ...any) { _, _ = fmt.Fprintln(r.out, a...) }

// docker runs one docker command as one line of output.
func (r runner) docker(ctx context.Context, args ...string) error {
	if !r.dry {
		r.say("  docker", strings.Join(args[:min(2, len(args))], " "))
	}
	return r.quietDocker(ctx, args...)
}

// quietDocker is docker inside a step that said its own line.
func (r runner) quietDocker(ctx context.Context, args ...string) error {
	if r.dry {
		r.say("  would run: docker", quote(args))
		return nil
	}
	return r.exec(ctx, "docker", args...)
}

// exec runs a command; its output shows with --verbose, and is always kept
// so its last lines go into the error when the command fails (runPanel reads
// Docker's refusal there).
func (r runner) exec(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if r.verbose {
		w := io.MultiWriter(r.out, &buf)
		cmd.Stdout, cmd.Stderr = w, w
	}
	err := cmd.Run()
	if out := strings.TrimSpace(buf.String()); err != nil && out != "" {
		lines := strings.Split(out, "\n")
		return fmt.Errorf("%w: %s", err, strings.Join(lines[max(0, len(lines)-5):], "\n"))
	}
	return err
}

func (r runner) write(path string, do func() error) error {
	if r.dry {
		r.say("  would write", path)
		return nil
	}
	return do()
}

func (r runner) mkdir(path string, mode os.FileMode) error {
	if r.dry {
		r.say("  would create", path)
		return nil
	}
	return os.MkdirAll(path, mode)
}

// masterKey writes 32 random bytes as hex unless a key is already there.
// It is never shown: the recovery key is what an admin keeps.
func (r runner) masterKey(dataDir string) error {
	path := filepath.Join(dataDir, installspec.KeyFile)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	return r.write(path, func() error {
		return os.WriteFile(path, []byte(hex.EncodeToString(b)+"\n"), 0o600)
	})
}

// recoveryKey makes the recovery key pair unless the box has one. The private
// half goes to keys/recovery.pending before the public half and generation 1
// go to keys/recovery.pub. The pending private half is returned until the
// panel confirms it (the installer never deletes it), so a cut install runs
// again with the same key. "" = nothing unsaved. A pending key that does not
// fit a box that has a public half is not unsaved; the panel ignores it too.
// A dry run reads nothing.
func (r runner) recoveryKey(dataDir string) (string, error) {
	if r.dry {
		return "<made on a real run>", nil
	}
	pub, _, err := installspec.LoadRecovery(dataDir)
	if err != nil {
		return "", err
	}
	pendingPath := filepath.Join(dataDir, installspec.RecoveryPendingFile)
	raw, rerr := os.ReadFile(pendingPath)
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) && pub == "" {
		return "", rerr // never overwrite a pending key we could not read
	}
	var id *age.X25519Identity
	if rerr == nil {
		if p, err := age.ParseX25519Identity(strings.TrimSpace(string(raw))); err == nil {
			id = p
		}
	}
	if pub != "" {
		if id == nil || id.Recipient().String() != pub {
			return "", nil
		}
		return id.String(), nil
	}
	if id == nil {
		if id, err = age.GenerateX25519Identity(); err != nil {
			return "", err
		}
		if err := r.write(pendingPath, func() error {
			return installspec.WriteKeyFile(pendingPath, []byte(id.String()+"\n"))
		}); err != nil {
			return "", err
		}
	}
	if err := r.write(filepath.Join(dataDir, installspec.RecoveryPubFile), func() error {
		return installspec.SaveRecovery(dataDir, id.Recipient().String(), 1)
	}); err != nil {
		return "", err
	}
	return id.String(), nil
}

// unsavedShown is what a run prints of an unsaved recovery key: the key on a
// first install (fresh or no panel yet), else nothing and waiting = true, so
// the run says the key waits in the panel.
func unsavedShown(key string, first bool) (shown string, waiting bool) {
	if key == "" {
		return "", false
	}
	if first {
		return key, false
	}
	return "", true
}

// Conntrack byte counters feed the tile traffic lanes: on now, and after a
// reboot. Only connections opened from here on are counted. A box that
// refuses (no conntrack module, a read-only /proc) still installs; the panel
// warns at boot.
const (
	acctKnob = "/proc/sys/net/netfilter/nf_conntrack_acct"
	acctConf = "/etc/sysctl.d/99-conntrack-acct.conf"
)

func (r runner) conntrackAcct() {
	for _, f := range [][2]string{
		{acctKnob, "1\n"},
		{acctConf, "net.netfilter.nf_conntrack_acct=1\n"},
	} {
		path, body := f[0], f[1]
		if err := r.write(path, func() error { return os.WriteFile(path, []byte(body), 0o644) }); err != nil {
			r.say("  warning: tile traffic stays empty:", err)
		}
	}
}

// pinFor is the digest ver's image must have: this installer's own release
// carries one. "" = no pin, only for a build with no digest embedded (a dev
// or rig build), which pulls by tag. An installer with a digest knows no other
// release's, so it refuses one rather than pull that by tag.
func pinFor(ver, own, dg string) (string, error) {
	if dg == "" {
		return "", nil
	}
	if !installspec.ValidDigest(dg) {
		return "", fmt.Errorf("this installer carries a malformed image digest %q", dg)
	}
	if strings.TrimPrefix(ver, "v") != strings.TrimPrefix(own, "v") {
		return "", fmt.Errorf("this installer pins only its own release (%s) by digest, not %s: use the installer of %s (or --image, which pulls what it names)", own, ver, ver)
	}
	return dg, nil
}

// hasDigest reports whether repoDigests (docker's RepoDigests of an image)
// holds the panel image at dg.
func hasDigest(repoDigests []string, dg string) bool {
	return slices.Contains(repoDigests, installspec.DigestRef(dg))
}

// pull makes image (the tag everything runs by) the image with digest dg.
// With a digest: an image whose RepoDigests hold it is kept, else the digest
// is pulled and tagged, replacing a tag that points elsewhere (a moved tag, a
// stale or hand-loaded copy). An image already here under the digest (a dev
// build's, loaded by hand) is tagged without a pull: the pin is the same. With no digest (dev or rig build only) it pulls
// by tag and keeps one already here.
func (r runner) pull(ctx context.Context, image, dg string) error {
	if dg == "" {
		r.say("  no image digest in this build (dev build): pulling", image, "by tag")
		if r.exists(ctx, "image", image) {
			r.say("  have", image)
			return nil
		}
		return r.docker(ctx, "pull", image)
	}
	if out, err := read(ctx, "docker", "image", "inspect", "--format", "{{json .RepoDigests}}", image); err == nil {
		var have []string
		if json.Unmarshal([]byte(out), &have) == nil && hasDigest(have, dg) {
			r.say("  have", image, "("+dg+")")
			return nil
		}
	}
	ref := installspec.DigestRef(dg)
	if r.exists(ctx, "image", ref) { // the pinned image, already here: a dev build's, loaded by hand
		r.say("  have", ref)
		return r.docker(ctx, "tag", ref, image)
	}
	if err := r.docker(ctx, "pull", ref); err != nil {
		return fmt.Errorf("%w\n  a dev build's image is not on the registry: load it on this machine first (docker save | docker load, see the nodes guide)", err)
	}
	return r.docker(ctx, "tag", ref, image)
}

func (r runner) exists(ctx context.Context, kind, name string) bool {
	_, err := read(ctx, "docker", kind, "inspect", name)
	return err == nil
}

// bridgeGateway is the default bridge's gateway, where the panel listens and
// what `host-gateway` resolves to inside the proxy.
func (r runner) bridgeGateway(ctx context.Context) string {
	gw, err := read(ctx, "docker", "network", "inspect", "bridge", "--format", "{{(index .IPAM.Config 0).Gateway}}")
	if err != nil || gw == "" {
		return "172.17.0.1" // docker's default; a dry run off-box lands here
	}
	return gw
}

// bridgeSubnet is the default bridge's subnet, where Caddy gets its address.
func (r runner) bridgeSubnet(ctx context.Context) string {
	sn, err := read(ctx, "docker", "network", "inspect", "bridge", "--format", "{{(index .IPAM.Config 0).Subnet}}")
	if err != nil || sn == "" {
		return "172.17.0.0/16" // docker's default; a dry run off-box lands here
	}
	return sn
}

// dockerRoot is the daemon's data root; empty when it cannot be read, which
// mounts nothing.
func (r runner) dockerRoot(ctx context.Context) string {
	root, err := read(ctx, "docker", "info", "--format", "{{.DockerRootDir}}")
	if err != nil {
		return ""
	}
	return root
}

func read(ctx context.Context, name string, args ...string) (string, error) {
	b, err := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimSpace(string(b)), err
}

// quote breaks the line before every flag so a container create is readable.
func quote(args []string) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			if strings.HasPrefix(a, "-") {
				b.WriteString(" \\\n      ")
			} else {
				b.WriteByte(' ')
			}
		}
		if strings.ContainsAny(a, " \t'\"$") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		b.WriteString(a)
	}
	return b.String()
}

// loginCLI logs the CLI on this box in with the new admin's API key by
// writing its config: no call, so it works before DNS and the certificate
// do, and the key never reaches an argument or the screen. The admin has no
// org yet, so none is stored.
func (r runner) loginCLI(in installspec.Input, key, org string) error {
	p := filepath.Join(in.DataDir, "cli.json")
	return r.write(p, func() error {
		return cliconfig.Save(p, cliconfig.Config{Server: strings.TrimRight(in.BaseURL(), "/"), Key: key, Org: org})
	})
}

// docsCLILogin is where the guide explains the CLI login.
const docsCLILogin = "https://github.com/FyrmForge/stackr/blob/master/docs/guide/nodes.md#log-the-cli-in"

// doneText closes the run; admin is the account made this run, if any, and
// cli says the installer logged the CLI on this box in.
func doneText(in installspec.Input, key, admin string, cli, dry bool) string {
	status := "stackr is running."
	if dry {
		status = "Dry run finished, nothing was installed. A real run would end with:"
	}
	login := ""
	if admin != "" {
		login = fmt.Sprintf("  log in    %s with the password you chose\n", admin)
	}
	s := fmt.Sprintf(`
%s

  panel     %s
%s  data      %s
  cli       stkr <command>            (reaches the panel through its URL)
  upgrade   Admin, Update in the panel
  people    invite them from the org's People tab
`, status, in.BaseURL(), login, in.DataDir)
	if key != "" {
		s += fmt.Sprintf(`
Recovery key, shown once. Save it somewhere off this box: it opens the
panel's own backups, and restoring them needs it.

  %s
`, key)
	}
	if cli {
		s += fmt.Sprintf(`
The CLI on this box is logged in as the admin. For a laptop, make an API
key in the panel and log in there: %s
`, docsCLILogin)
	}
	if !in.HTTPS {
		return s
	}
	root := strings.TrimPrefix(in.Root, "*.")
	w := max(len(in.PanelHost), len(root)+2)
	return s + fmt.Sprintf(`
DNS: two records, both pointing at this server:

  %-*s  A    <this server's public IP>
  %-*s  A    <this server's public IP>

The second is not optional. Stacks get hostnames under %s, and each
one needs to resolve before a certificate can be issued for it.

Until DNS is live there is no way in: the panel publishes no port, so
everything arrives through Caddy, the CLI on this box included.
`, w, in.PanelHost, w, "*."+root, root)
}

// newInstallID names this box's panel archives in a shared bucket.
func newInstallID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail
	}
	return hex.EncodeToString(b)
}

// withBox is old with the fields read off the box taken from now.
func withBox(old, now installspec.Input) installspec.Input {
	old.Bind, old.BridgeSubnet, old.DockerRoot = now.Bind, now.BridgeSubnet, now.DockerRoot
	return old
}

// runPanel runs the panel container. When Docker refuses it with the disks
// bind (the host's mounts are private), it is run again without. A container
// that failed to start is removed first: the retry reuses its name.
func (r runner) runPanel(ctx context.Context, image string, in installspec.Input) error {
	err := r.docker(ctx, installspec.Panel(image, in).RunArgs()...)
	if !in.DisksBind || !installspec.DisksBindRefused(err) {
		return err // any other failure is returned as it is: nothing is removed or retried
	}
	// docker run left the container it could not start; the retry reuses its name
	if rerr := r.quietDocker(ctx, "rm", "-f", installspec.PanelName); rerr != nil {
		return fmt.Errorf("%w (and the failed container was not removed: %v)", err, rerr)
	}
	r.say("  panel started without the disks mount: this host's mounts do not allow it")
	in.DisksBind = false
	return r.docker(ctx, installspec.Panel(image, in).RunArgs()...)
}

// hasDisksBind: the panel container has the node disks bind.
func (r runner) hasDisksBind(ctx context.Context, id string) bool {
	out, err := read(ctx, "docker", "inspect", "-f", "{{range .HostConfig.Binds}}{{println .}}{{end}}", id)
	return err != nil || strings.Contains(out, ":"+installspec.HostRoot+installspec.DisksDir+":") // unreadable: leave the panel alone
}

// rebindPanel swaps the running panel for one of the same version that has
// the disks bind, through the upgrade's own swap (the old one comes back if
// the new one fails) and under a name its running one does not hold. Docker
// refusing the bind there leaves a panel without it, as before.
func (r runner) rebindPanel(ctx context.Context, in installspec.Input, id, ver string) error {
	name := installspec.PanelName + "-" + strings.TrimPrefix(ver, "v") + "-b"
	if cur, _ := read(ctx, "docker", "inspect", "-f", "{{.Name}}", id); strings.TrimPrefix(cur, "/") == name {
		name = installspec.PanelName + "-" + strings.TrimPrefix(ver, "v")
	}
	r.say("  recreating the panel so it sees node disks")
	return runSteps(ctx, []step{
		{"panel swap", func(ctx context.Context) error { return r.swapPanelAs(ctx, name, in, ver) }},
		{"health", func(ctx context.Context) error {
			return waitHealthy(ctx, in)
		}},
	})
}
