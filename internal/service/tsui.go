package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tsui.go is what the Tailscale connector screen and its API read and do:
// the status view, the access-rule snippet, the Headscale records file and
// its "applied" ack, and the uninstall.

const (
	// TailscaleAlias is the literal an admin may give where an image goes.
	TailscaleAlias = "tailscale"
	tsDefaultTag   = "tag:stackr"
)

// HeadscaleRecords is the dns.extra_records_path file Headscale watches and
// its hash, which the owner acks once the file is in place.
type HeadscaleRecords struct {
	File    string   `json:"file"`
	Hash    string   `json:"hash"`
	Hosts   []string `json:"hosts"`
	Applied bool     `json:"applied"`
	// None: no host wants split DNS yet, so there is no file to put anywhere.
	None bool `json:"none"` // no host and no file was ever put in place: nothing to apply. With a file applied before, an empty list still has to be applied
	// Check is a client side command that shows the name resolves; "" while no host.
	Check string `json:"check"`
}

// TailscaleView is the connector screen's state. Installed is false until the
// bound install exists.
type TailscaleView struct {
	Installable  bool   `json:"installable"` // an image is set and nothing is bound
	Installed    bool   `json:"installed"`
	InstallID    string `json:"install_id,omitempty"`
	Connected    bool   `json:"connected"`
	Mode         string `json:"mode,omitempty"` // tailscale | headscale
	Tag          string `json:"tag,omitempty"`
	Phase        string `json:"phase,omitempty"` // joining | joined | failed, "" before the first report
	Joined       bool   `json:"joined"`
	TailnetIP    string `json:"tailnet_ip,omitempty"`
	Listener     string `json:"listener,omitempty"`
	ListenerOK   bool   `json:"listener_ok"`
	DNSInSync    bool   `json:"dns_in_sync"`
	LastReport   string `json:"last_report,omitempty"` // when the connector last reported (RFC 3339)
	Snippet      string `json:"snippet,omitempty"`
	Removing     bool   `json:"removing"`
	CleanupError string `json:"cleanup_error,omitempty"`
	// Joining: the connection is being joined now (held by the server);
	// JoinError is why the last try failed. Working: a removal's retry or force runs now.
	Joining   bool   `json:"joining"`
	JoinError string `json:"join_error,omitempty"`
	Working   bool   `json:"working"`
	// Waiting: connected, but the device is not up yet (the row's badge is busy).
	Waiting bool `json:"waiting"`
	// Headscale is set in Headscale mode once the connector has a tailnet address.
	Headscale *HeadscaleRecords `json:"headscale,omitempty"`
}

// TailscaleSnippet is the access-rule text: the tag is owned and members reach
// it on TCP 80 and 443 and on 53 (UDP and TCP).
func TailscaleSnippet(tag string, headscale bool) string {
	if tag == "" {
		tag = tsDefaultTag
	}
	owner := "autogroup:admin"
	if headscale {
		owner = "group:admin"
	}
	if !headscale {
		return fmt.Sprintf("\"tagOwners\": {\"%s\": [\"%s\"]},\n\"grants\": [{\"src\": [\"autogroup:member\"], \"dst\": [\"%s\"], \"ip\": [\"tcp:80\", \"tcp:443\", \"udp:53\", \"tcp:53\"]}]", tag, owner, tag)
	}
	return fmt.Sprintf("\"tagOwners\": {\"%s\": [\"%s\"]},\n\"acls\": [{\"action\": \"accept\", \"src\": [\"autogroup:member\"], \"dst\": [\"%s:80,443,53\"]}]", tag, owner, tag)
}

// RecordsText is the extra records file for hosts, all pointing at ip, and
// its hash. The hash is the connector's RecordsHash: sha256 of the sorted
// lines "<host> A <ip>\n".
func RecordsText(hosts []string, ip netip.Addr) (file, hash string) {
	hs := slices.Clone(hosts)
	slices.Sort(hs)
	hs = slices.Compact(hs)
	type rec struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	recs := make([]rec, 0, len(hs))
	var b strings.Builder
	for _, h := range hs {
		recs = append(recs, rec{h, "A", ip.String()})
		fmt.Fprintf(&b, "%s A %s\n", h, ip)
	}
	raw, _ := json.MarshalIndent(recs, "", "  ")
	sum := sha256.Sum256([]byte(b.String()))
	return string(raw), hex.EncodeToString(sum[:])
}

// tsHosts are the hosts the connector holds in DNS now (private hosts that
// want split DNS, and the panel when on); ok false while the inventory is incomplete.
func (o *Orchestrator) tsHosts(ctx context.Context) ([]string, bool, error) {
	if o.ts.hosts != nil { // a test's fixed list
		return o.ts.hosts(ctx)
	}
	inv, err := o.connectorAddresses(ctx, nil)
	if err != nil || !inv.Complete {
		return nil, false, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		if h = canonHost(h); h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, a := range inv.Addresses {
		if a.PrivateDNS {
			add(a.Host)
		}
	}
	if inv.Panel != nil && inv.Panel.PrivateDNS {
		add(inv.Panel.Host)
	}
	return out, true, nil
}

// headscaleRecords is the current records file; ok false until the connector
// has a tailnet address and the inventory is complete.
func (o *Orchestrator) headscaleRecords(ctx context.Context, b tsBinding) (HeadscaleRecords, bool, error) {
	s, _ := o.ts.get(b.InstallID)
	ip, err := netip.ParseAddr(s.TailnetIP)
	if err != nil {
		return HeadscaleRecords{}, false, nil
	}
	hosts, ok, err := o.tsHosts(ctx)
	if err != nil || !ok {
		return HeadscaleRecords{}, false, err
	}
	file, hash := RecordsText(hosts, ip)
	slices.Sort(hosts)
	r := HeadscaleRecords{File: file, Hash: hash, Hosts: hosts, Applied: b.HeadscaleApplied == hash, None: len(hosts) == 0 && b.HeadscaleApplied == ""}
	if len(hosts) > 0 {
		r.Check = "tailscale dns query " + hosts[0]
	}
	return r, true, nil
}

// tsConnSettings is the mode and tag of the bound connection.
func (o *Orchestrator) tsConnSettings(ctx context.Context, b tsBinding) (mode, tag string) {
	if b.ConnectorID == "" {
		return "", ""
	}
	c, err := o.conns.Of(ctx, nil, b.ConnectorID)
	if err != nil {
		return "", ""
	}
	var st struct {
		Settings struct {
			Mode string `json:"mode"`
			Tag  string `json:"tag"`
		} `json:"settings"`
	}
	_ = json.Unmarshal([]byte(c.Settings), &st)
	return st.Settings.Mode, st.Settings.Tag
}

// tsControlHost is the host of the Headscale address the bound connection
// joined, "" in Tailscale mode or with no connection.
func (o *Orchestrator) tsControlHost(ctx context.Context, b tsBinding) string {
	if b.ConnectorID == "" {
		return ""
	}
	c, err := o.conns.Of(ctx, nil, b.ConnectorID)
	if err != nil {
		return ""
	}
	var st struct {
		Settings struct {
			Mode       string `json:"mode"`
			ControlURL string `json:"control_url"`
		} `json:"settings"`
	}
	if json.Unmarshal([]byte(c.Settings), &st) != nil || st.Settings.Mode != "headscale" {
		return ""
	}
	u, err := url.Parse(st.Settings.ControlURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// IsTailscaleInstall says install id is the bound Tailscale install.
func (o *Orchestrator) IsTailscaleInstall(ctx context.Context, id string) bool {
	_, ok, err := o.tsBoundTo(ctx, id)
	return err == nil && ok
}

// TailscaleInstallRef is the connector image "install Tailscale" uses, "" when none is set.
func (o *Orchestrator) TailscaleInstallRef() string { return o.cfg.TailscaleImage }

// TailscaleStatus is the connector screen's state, for a server admin. It
// only reads: the Headscale warning is kept by the run loop.
func (o *Orchestrator) TailscaleStatus(ctx context.Context, by *Principal) (TailscaleView, error) {
	if err := o.connAuth(by, nil); err != nil {
		return TailscaleView{}, err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return TailscaleView{}, err
	}
	if !bound {
		return TailscaleView{Installable: o.cfg.TailscaleImage != ""}, nil
	}
	v := TailscaleView{Installed: true, InstallID: b.InstallID, Connected: b.ConnectorID != "",
		Removing: b.State == tsRemoving, CleanupError: b.CleanupError}
	j, r := o.ts.joinOf(b.InstallID), o.ts.removalOf(b.InstallID)
	v.Joining, v.JoinError, v.Working = j.Running, j.Err, r.Running
	v.Mode, v.Tag = o.tsConnSettings(ctx, b)
	v.Waiting = v.Connected && o.TailscaleBusyChip(ctx, b.ConnectorID) != ""
	if v.Connected {
		v.Snippet = TailscaleSnippet(v.Tag, v.Mode == "headscale")
	}
	if s, ok := o.ts.get(b.InstallID); ok {
		v.Phase, v.Joined, v.TailnetIP, v.ListenerOK = s.Phase, s.Phase == "joined", s.TailnetIP, s.ListenerOK
		v.LastReport = s.At.UTC().Format(time.RFC3339)
		if plan, err := o.ingressPlan(ctx); err == nil {
			v.DNSInSync = s.DNSGen != "" && s.DNSGen == plan.Generation
		}
	}
	if in, err := o.extconn.Get(ctx, b.InstallID); err == nil {
		if def, err := o.DefaultIngress(ctx); err == nil {
			if ctl, err := o.controllerID(ctx); err == nil {
				if ap := privateListenAddr(in, def != ctl); ap.IsValid() {
					v.Listener = ap.String()
				}
			}
		}
	}
	if v.Mode == "headscale" && v.Connected && !v.Removing {
		if r, ok, err := o.headscaleRecords(ctx, b); err != nil {
			return TailscaleView{}, err
		} else if ok {
			v.Headscale = &r
		}
	}
	return v, nil
}

// tsProblems keeps the Headscale warning in step with the records, from the
// run loop: it opens while the records file is not applied and clears with
// Headscale mode off, a connection gone or a removal on.
func (o *Orchestrator) tsProblems(ctx context.Context) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound {
		return
	}
	if mode, _ := o.tsConnSettings(ctx, b); mode == "headscale" && b.ConnectorID != "" && b.State != tsRemoving {
		if r, ok, err := o.headscaleRecords(ctx, b); err == nil && ok {
			o.headscaleWarning(ctx, b.InstallID, r.Applied || r.None) // no records, nothing to apply
		}
		return
	}
	o.clearProblem(ctx, warnKey(b.InstallID, "headscale_dns"))
}

// TailscaleDialogHref is the Connectors page with the Tailscale connection's
// dialog open, "" when no connection is bound. The Headscale records live in it.
func (o *Orchestrator) TailscaleDialogHref(ctx context.Context) string {
	if b, bound, err := o.tsBindingOf(ctx); err == nil && bound && b.ConnectorID != "" {
		return "/-/admin/connectors?settings=" + b.ConnectorID
	}
	return ""
}

// tsRecordsDue says the Headscale warning is open: the records file waits for
// the owner. It reads the same problem the banner and the badges count.
func (o *Orchestrator) tsRecordsDue(ctx context.Context) bool {
	b, bound, err := o.tsBindingOf(ctx)
	return err == nil && bound && o.hasProblem(ctx, warnKey(b.InstallID, "headscale_dns"))
}

// headscaleWarning keeps xconn.<id>.headscale_dns open until the records are applied.
func (o *Orchestrator) headscaleWarning(ctx context.Context, installID string, applied bool) {
	key := warnKey(installID, "headscale_dns")
	if applied {
		o.clearProblem(ctx, key)
		return
	}
	o.openProblem(ctx, key, SevWarning, "Headscale's DNS is out of date. Put the new records file in place, then click Applied.")
}

// ApplyHeadscaleRecords is the owner's ack that the records file with hash is
// in place. It is kept only when hash is the current file's.
func (o *Orchestrator) ApplyHeadscaleRecords(ctx context.Context, by *Principal, hash string) error {
	if err := o.connAuth(by, nil); err != nil {
		return err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return err
	}
	if mode, _ := o.tsConnSettings(ctx, b); !bound || b.State != tsActive || mode != "headscale" {
		return errs.Conflictf("Tailscale is not connected in Headscale mode.")
	}
	r, ok, err := o.headscaleRecords(ctx, b)
	if err != nil {
		return err
	}
	if !ok {
		return errs.Conflictf("The records are not ready yet. Wait for the connector to join.")
	}
	if hash != r.Hash {
		return errs.Conflictf("The list changed. Copy the new file and apply again.")
	}
	b.HeadscaleApplied = hash
	if err := o.saveTSBinding(ctx, b); err != nil {
		return err
	}
	o.clearProblem(ctx, warnKey(b.InstallID, "headscale_dns"))
	return nil
}

func tsRemovalReviewRequired() error {
	return errs.Conflictf("Use the connector's lifecycle removal review. Upgrade a legacy Tailscale installation before removing it.")
}

// UninstallTailscale keeps the former removal endpoint safe for open pages.
func (o *Orchestrator) UninstallTailscale(ctx context.Context, by *Principal, installID string, _ bool) (string, error) {
	if err := o.connAuth(by, nil); err != nil {
		return "", err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return "", err
	}
	if !bound {
		return "", errs.ErrNotFound
	}
	if b.InstallID != installID {
		return "", errs.Refusedf("That install is not the Tailscale connector.")
	}
	return "", tsRemovalReviewRequired()
}

// RemoveTailscale is UninstallTailscale of the bound install, whichever it
// is; errs.ErrNotFound when none is installed.
func (o *Orchestrator) RemoveTailscale(ctx context.Context, by *Principal, force bool) (string, error) {
	if err := o.connAuth(by, nil); err != nil {
		return "", err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return "", err
	}
	if !bound {
		return "", errs.ErrNotFound
	}
	return o.UninstallTailscale(ctx, by, b.InstallID, force)
}

// InstallTailscale supports the legacy bundled image and reopening setup.
// Contract 2 images require explicit approval through InstallConnector.
func (o *Orchestrator) InstallTailscale(ctx context.Context, by *Principal) (id string, fresh bool, err error) {
	if err := o.connAuth(by, nil); err != nil {
		return "", false, err
	}
	ref := o.cfg.TailscaleImage
	if ref == "" {
		return "", false, errs.ErrNotFound
	}
	if b, bound, err := o.tsBindingOf(ctx); err != nil {
		return "", false, err
	} else if bound && b.ConnectorID == "" && b.State == tsActive {
		return b.InstallID, false, nil
	}
	// held on the server for the whole install, so the list shows it whatever draws meanwhile
	if !o.ts.startInstall() {
		return "", false, errs.Conflictf("Tailscale is already installing.")
	}
	defer o.ts.endInstall()
	pl, err := o.PlanConnectorInstall(ctx, by, ConnectorPlanIn{Image: ref, SupportsLifecycle: true})
	if err != nil {
		return "", false, err
	}
	if pl.Contract >= 2 {
		return "", false, errs.Refusedf("Review the connector's permissions before installing Tailscale.")
	}
	in := ConnectorInstallIn{Image: pl.Image, Digest: pl.Digest, Source: ref, MemoryMB: pl.MemoryMB, CPU: pl.CPU, SupportsLifecycle: true}
	for _, n := range pl.Nodes {
		if n.Default && n.Why == "" {
			in.NodeID = n.ID
		}
	}
	for _, x := range pl.Permissions {
		in.Approved = append(in.Approved, x.Name)
	}
	v, err := o.InstallConnector(ctx, by, in)
	return v.ID, err == nil, err
}

// TailscaleInstalling says the pick's install runs now (held by the server).
func (o *Orchestrator) TailscaleInstalling() bool { return o.ts.installing() }

// tsRejoinWanted: values ask a join again of connection id, which is the bound
// Tailscale connection; installID is its install, was the device it runs now.
func (o *Orchestrator) tsRejoinWanted(ctx context.Context, orgID *string, id string, values map[string]string) (installID, was string, ok bool) {
	if orgID != nil || values["reenrol"] != "true" {
		return "", "", false
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID == "" || b.ConnectorID != id {
		return "", "", false
	}
	s, _ := o.ts.get(b.InstallID)
	return b.InstallID, s.DeviceID, true
}

// TailscaleJoiningAgain says connection id is the bound Tailscale one and its
// join with new credentials runs: until the connector reports the new device.
func (o *Orchestrator) TailscaleJoiningAgain(ctx context.Context, id string) bool {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID == "" || b.ConnectorID != id {
		return false
	}
	j := o.ts.joinOf(b.InstallID)
	return j.Running && j.Again
}

// TailscaleSeen forgets that the last join with new credentials ended well,
// as the dialog opens: it said "Saved." once, to whoever was looking.
func (o *Orchestrator) TailscaleSeen(ctx context.Context, id string) {
	if b, bound, err := o.tsBindingOf(ctx); err == nil && bound && b.ConnectorID == id {
		o.ts.seenRejoin(b.InstallID)
	}
}

// TailscaleSetupRow is the list's row of an installed Tailscale that has no
// connection yet: to finish, or to remove. Joining: its connection is being
// joined now (no actions); Error is why the last join failed.
type TailscaleSetupRow struct {
	InstallID string
	Joining   bool
	Removing  bool
	Error     string
	Lifecycle *ConnectorLifecycleView
}

// TailscaleSetupRow reads the row shown before the connection is ready.
func (o *Orchestrator) TailscaleSetupRow(ctx context.Context, by *Principal) (TailscaleSetupRow, bool, error) {
	t, err := o.TailscaleStatus(ctx, by)
	if err != nil || !t.Installed || t.Connected {
		return TailscaleSetupRow{}, false, err
	}
	row := TailscaleSetupRow{InstallID: t.InstallID, Joining: t.Joining, Removing: t.Working, Error: t.JoinError}
	run, err := o.connectorLifecycle.Active(ctx, t.InstallID)
	if err == nil {
		view := o.connectorLifecycleView(ctx, run)
		row.Lifecycle = &view
		return row, true, nil
	}
	if !errors.Is(err, errs.ErrNotFound) {
		return TailscaleSetupRow{}, false, err
	}
	return row, !t.Removing || t.Working, nil
}

const PanelRemovalWarning = "Removing this cuts off panel access. Continue?"

// TailscaleRemovalCutsOffPanel reports whether removing this install cuts off
// the panel's only access mode.
func (o *Orchestrator) TailscaleRemovalCutsOffPanel(ctx context.Context, installID string) bool {
	on, err := o.panelTailnetOnly(ctx)
	return (err != nil || on) && o.IsTailscaleInstall(ctx, installID)
}

// ConnectorRemoveWords is the title and warning of the confirm that removes
// connection c, by what it is.
func (o *Orchestrator) ConnectorRemoveWords(ctx context.Context, c Connector) (title, warning string) {
	if o.IsTailscaleConnection(ctx, c.ID) {
		if on, err := o.panelTailnetOnly(ctx); err != nil || on {
			return PanelRemovalWarning, "The panel stays closed to public traffic."
		}
		return "Remove Tailscale?", "stackr logs the device out of your tailnet and removes the connector."
	}
	return "Remove " + c.Name + "?", ConnectorWarning(c)
}

// ConnectorCanForget indicates whether to offer the account's removal form.
func ConnectorCanForget(c Connector) bool { return c.RemovalState != store.ConnectorRemoving }

// ConnectorWarning is what removing connection c does, by its capabilities.
func ConnectorWarning(c Connector) string {
	switch {
	case c.RemovalState == store.ConnectorRemoved:
		return "Clear its managed DNS domains and configuration bindings first. Stackr then forgets this connection and its shares."
	case slices.Contains(c.Capabilities, CapDNS):
		return "stackr deletes the DNS records it made and stops managing its domains. Refused while a tile uses one."
	case slices.Contains(c.Capabilities, CapGit):
		return "Organizations and stacks bound to it must be unbound first. It stays installed at the provider; uninstall it there too."
	}
	return "stackr forgets the account. Nothing changes at the provider."
}

// ResolveTailscaleImage turns the literal "tailscale" into the configured ref.
// Anything else comes back as it was. A server without the image refuses the alias.
func (o *Orchestrator) ResolveTailscaleImage(image string) (string, error) {
	if strings.TrimSpace(image) != TailscaleAlias {
		return image, nil
	}
	if o.cfg.TailscaleImage == "" {
		return "", errs.Invalidf("image", "This server has no Tailscale connector image.")
	}
	return o.cfg.TailscaleImage, nil
}

// PanelTailscaleHint is the line at the panel over Tailscale switch.
const PanelTailscaleHint = settings.PanelTailscaleHint

// PanelHeldNote is the line under the panel over Tailscale switch while the
// panel's tailnet DNS waits for the connector's probe.
const PanelHeldNote = "Tailnet DNS waits: stackr can't reach the panel over the tailnet yet."

// TailscaleUpdateState is the connector's update as every screen draws it:
// Available (the install runs another digest than the bundled ref), Updating
// (one runs now, held by the server), and Err (why the last one failed).
type TailscaleUpdateState struct {
	Available, Updating bool
	// Blocked: a join, removal or move runs, so an update is not offered now.
	Blocked bool
	Err     string
}

// TailscaleUpdateState reads the update state. A ref without a digest (a dev
// tag) is never Available.
func (o *Orchestrator) TailscaleUpdateState(ctx context.Context) (TailscaleUpdateState, error) {
	_, want, pinned := strings.Cut(o.cfg.TailscaleImage, "@")
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || !pinned {
		return TailscaleUpdateState{}, err
	}
	in, err := o.extconn.Get(ctx, b.InstallID)
	if err != nil {
		return TailscaleUpdateState{}, err
	}
	u := o.ts.updateOf(b.InstallID)
	return TailscaleUpdateState{Available: in.Digest != want, Updating: o.ts.updating(b.InstallID), Blocked: o.ts.updateBlock(b.InstallID) != "", Err: u.Err}, nil
}

// TailscaleUpdate says an update can be started now: another digest, none running.
func (o *Orchestrator) TailscaleUpdate(ctx context.Context) (bool, error) {
	st, err := o.TailscaleUpdateState(ctx)
	return st.Available && !st.Updating && !st.Blocked, err
}

// updateRefusal is why startUpdate said no: another job, else an update already running.
func (o *Orchestrator) updateRefusal(id string) error {
	if why := o.ts.updateBlock(id); why != "" {
		return errs.Conflictf("%s", why)
	}
	return errs.Conflictf("Tailscale is already updating.")
}

// UpdateTailscale moves the bound install to the bundled ref with no review,
// the way the pick installs it: every permission the new manifest asks for is
// approved. The install is marked updating for the whole move, so any screen
// that draws meanwhile shows it.
func (o *Orchestrator) UpdateTailscale(ctx context.Context, by *Principal) (ConnectorInstallView, error) {
	if err := o.connAuth(by, nil); err != nil {
		return ConnectorInstallView{}, err
	}
	st, err := o.TailscaleUpdateState(ctx)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if st.Updating {
		return ConnectorInstallView{}, errs.Conflictf("Tailscale is already updating.")
	}
	if !st.Available {
		return ConnectorInstallView{}, errs.Conflictf("Tailscale is up to date.")
	}
	b, _, err := o.tsBindingOf(ctx)
	if err != nil {
		return ConnectorInstallView{}, err
	}
	if !o.ts.startUpdate(b.InstallID) {
		return ConnectorInstallView{}, o.updateRefusal(b.InstallID)
	}
	return o.runUpdate(ctx, by, b.InstallID)
}

// StartUpdateTailscale is UpdateTailscale for a screen: the update is marked
// running before this returns and goes on in the background, whatever the client
// does. The row shows Updating from the first answer, and the job holds it
// until the new device reports.
func (o *Orchestrator) StartUpdateTailscale(ctx context.Context, by *Principal) error {
	if err := o.connAuth(by, nil); err != nil {
		return err
	}
	st, err := o.TailscaleUpdateState(ctx)
	if err != nil {
		return err
	}
	if st.Updating {
		return errs.Conflictf("Tailscale is already updating.")
	}
	if !st.Available {
		return errs.Conflictf("Tailscale is up to date.")
	}
	b, _, err := o.tsBindingOf(ctx)
	if err != nil {
		return err
	}
	if !o.ts.startUpdate(b.InstallID) {
		return o.updateRefusal(b.InstallID)
	}
	ctx = context.WithoutCancel(ctx)
	go func() { _, _ = o.runUpdate(ctx, by, b.InstallID) }()
	return nil
}

// runUpdate runs the started update to its end: a failure keeps its words, a
// success keeps the job on the row until the new device reports.
func (o *Orchestrator) runUpdate(ctx context.Context, by *Principal, installID string) (ConnectorInstallView, error) {
	v, err := o.updateTailscaleTo(ctx, by, installID)
	if err != nil {
		o.ts.endUpdate(installID, tsWhy(err, "The update failed. Check the server log."))
	} else {
		o.ts.endUpdateWell(installID)
	}
	return v, err
}

func (o *Orchestrator) updateTailscaleTo(ctx context.Context, by *Principal, installID string) (ConnectorInstallView, error) {
	ref := o.cfg.TailscaleImage
	pl, err := o.PlanConnectorUpdate(ctx, by, nil, installID, ConnectorPlanIn{Image: ref, SupportsLifecycle: true})
	if err != nil {
		return ConnectorInstallView{}, err
	}
	req := ConnectorUpdateIn{Image: pl.Image, Digest: pl.Digest, Source: ref, SupportsLifecycle: true, SettingsRevision: pl.SettingsRevision}
	if pl.Change != nil && len(pl.Change.PermissionsAdded) != 0 {
		return ConnectorInstallView{}, errs.Conflictf("Review this update in the connector installation settings to approve its new permissions.")
	}
	for _, x := range pl.Permissions {
		req.Approved = append(req.Approved, x.Name)
	}
	return o.UpdateConnectorInstall(ctx, by, nil, installID, req)
}

// TailscaleModalView is what the Tailscale connection's dialog shows; it is
// comparable, so a live stream can send on any change.
type TailscaleModalView struct {
	Name      string // the connection's name: the dialog's title
	Device    string // "<device name>, <tailnet IP>", else why not
	Update    TailscaleUpdateState
	Connected bool   // connection id is the bound one: the switch shows
	PanelOn   bool   // panel_tailscale
	Held      bool   // the panel's tailnet DNS waits
	Chip      string // the connection's busy chip ("" = none): the dialog's status follows it
	// PausedNote carries the HTTPS check or the reason private access is paused.
	PausedNote string
	// Joining: a join with new credentials runs (held by the server) and the
	// Device line is the old one; JoinError is why it failed, Saved that it ended well.
	Joining, Saved bool
	JoinError      string
	// Headscale mode: the records file to put in place and whether it is. Records
	// is "" until the connector has an address; the strings keep the view comparable.
	Headscale            bool
	Records, Hash, Check string
	Applied              bool
	NoRecords            bool // the connector has an address, no host wants records and none were ever applied
}

// TailscaleModal is connection id's dialog state.
func (o *Orchestrator) TailscaleModal(ctx context.Context, id string) (TailscaleModalView, error) {
	if !o.IsTailscaleConnection(ctx, id) {
		return TailscaleModalView{}, errs.ErrNotFound
	}
	v := TailscaleModalView{Connected: true}
	if c, err := o.conns.Of(ctx, nil, id); err == nil {
		v.Name = c.Name
	}
	b, _, err := o.tsBindingOf(ctx)
	if err != nil {
		return v, err
	}
	if j := o.ts.joinOf(b.InstallID); j.Again {
		v.Joining, v.Saved, v.JoinError = j.Running, j.Done, j.Err
	}
	if mode, _ := o.tsConnSettings(ctx, b); mode == "headscale" && b.State == tsActive {
		v.Headscale = true
		if r, ok, err := o.headscaleRecords(ctx, b); err != nil {
			return v, err
		} else if ok {
			v.Records, v.Hash, v.Check, v.Applied, v.NoRecords = r.File, r.Hash, r.Check, r.Applied, r.None
		}
	}
	var s tsRun
	var joined bool
	v.Device, s, joined = o.tsDevice(ctx, id)
	if !joined && s.Phase != "" && s.Phase != "joining" && v.Device != tsRejoining && v.Device != tsJoiningAgain {
		v.Device += " (" + s.Phase + ")"
	}
	if v.Update, err = o.TailscaleUpdateState(ctx); err != nil {
		return v, err
	}
	on, err := o.settings.Get(ctx, "panel_tailscale")
	if err != nil {
		return v, err
	}
	v.PanelOn = on == "true"
	v.Held, err = o.PanelSplitHeldBack(ctx)
	v.PausedNote = o.TailscalePanelNote(ctx)
	if err == nil && !v.PanelOn {
		v.PausedNote, err = o.TailscalePanelLine(ctx)
	}
	v.Chip = o.TailscaleBusyChip(ctx, id)
	return v, err
}

// TailscaleRemoving says connector id is the bound Tailscale connection and
// its disconnect runs: the row shows it, with no button, until it is gone.
func (o *Orchestrator) TailscaleRemoving(ctx context.Context, id string) bool {
	b, bound, err := o.tsBindingOf(ctx)
	return err == nil && bound && b.ConnectorID != "" && b.ConnectorID == id && b.State == tsRemoving
}

// TailscaleRemoval is how the disconnect of connection id stands: Error is
// why its cleanup failed ("" while it runs or waits), Working that a retry or
// a force runs now (held by the server).
type TailscaleRemoval struct {
	Removing, Working bool
	CutsOffPanel      bool
	Error             string
	Mode              string // tailscale | headscale
}

// TailscaleForceWarning is what a force uninstall does and leaves, as true as the code: it
// takes off the split DNS entries it can reach at Tailscale, and nothing at Headscale.
func TailscaleForceWarning(mode string) string {
	if mode == "headscale" {
		return "stackr does not clean up Headscale. Delete the node (headscale nodes delete) and the panel's line in the records file yourself."
	}
	return "stackr removes the split DNS entries it can reach. Delete the device in Tailscale yourself."
}

// Chip is the row's state word: "Not removed" once the cleanup failed and nothing runs.
func (r TailscaleRemoval) Chip() string {
	if r.Error != "" && !r.Working {
		return "Not removed"
	}
	return "Removing"
}

// TailscaleRemovalOf reads it; Removing is false for any other connection.
func (o *Orchestrator) TailscaleRemovalOf(ctx context.Context, id string) TailscaleRemoval {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID == "" || b.ConnectorID != id {
		return TailscaleRemoval{}
	}
	// a removal that is running counts from the click, before the binding says removing
	running := o.ts.removalOf(b.InstallID).Running
	if b.State != tsRemoving && !running {
		return TailscaleRemoval{}
	}
	mode, _ := o.tsConnSettings(ctx, b)
	return TailscaleRemoval{Removing: true, Working: running, Error: b.CleanupError, Mode: mode, CutsOffPanel: o.TailscaleRemovalCutsOffPanel(ctx, b.InstallID)}
}

// TailscaleRowSub is the list subtitle of connector id when it is the bound
// Tailscale connection: "<device name>, <tailnet IP>" once joined, "Not
// joined yet" after a report that says otherwise, "Waiting for the
// connector's report" while none came since the panel started. "" for any
// other connector.
func (o *Orchestrator) TailscaleRowSub(ctx context.Context, id string) string {
	sub, _, _ := o.tsDevice(ctx, id)
	return sub
}

// TailscaleBusyChip is the badge word of connection id while its device is not
// up, "" when it is: the row's badge, the device line and the add dialog's
// "Connected" all read it, so they tell one story. Updating while an update
// runs, Joining again while new credentials join, Joining until the connector
// reports (or while it joins), Not joined for any other report that is not up.
func (o *Orchestrator) TailscaleBusyChip(ctx context.Context, id string) string {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID == "" || b.ConnectorID != id {
		return ""
	}
	if o.ts.updating(b.InstallID) {
		return "Updating"
	}
	if j := o.ts.joinOf(b.InstallID); j.Running && j.Again {
		return "Joining again"
	}
	s, ok := o.ts.get(b.InstallID)
	switch {
	case b.State == tsActive && o.tsSilent(b.InstallID, time.Now()): // no report for tsSilence, no job, not just after a restart
		return tsNotAnswering
	case !ok || s.Phase == "joining":
		return "Joining"
	case s.Phase != "joined" || s.TailnetIP == "":
		return "Not joined"
	}
	return ""
}

// tsNotAnswering is the chip while the connector posts nothing.
const tsNotAnswering = "Not answering"

// tsJoiningAgain is the device line while new credentials join.
const tsJoiningAgain = "Joining again"

// tsRejoining is the device line while an update runs.
const tsRejoining = "Rejoining after the update"

// tsDevice is TailscaleRowSub with the connector's last report and whether
// the device is joined.
func (o *Orchestrator) tsDevice(ctx context.Context, id string) (sub string, s tsRun, joined bool) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.ConnectorID == "" || b.ConnectorID != id {
		return "", tsRun{}, false
	}
	if j := o.ts.joinOf(b.InstallID); j.Running && j.Again {
		return tsJoiningAgain, tsRun{}, false
	}
	s, ok := o.ts.get(b.InstallID)
	if !ok { // the status is memory only: none since the panel started
		return "Waiting for the connector's report", s, false
	}
	if o.ts.updating(b.InstallID) { // the new container joins again: the old report is not the state
		return tsRejoining, s, false
	}
	if s.Phase == "joining" {
		return "Joining the tailnet", s, false
	}
	if s.Phase != "joined" || s.TailnetIP == "" {
		return "Not joined yet", s, false
	}
	if _, err := o.conns.Of(ctx, nil, id); err != nil {
		return "Not joined yet", s, false
	}
	return o.tsDeviceName(ctx, b, s) + ", " + s.TailnetIP, s, true
}

// tsDeviceName is the name the tailnet gave the device (the connector's
// report), the configured name only before the first status.
func (o *Orchestrator) tsDeviceName(ctx context.Context, b tsBinding, s tsRun) string {
	if s.DeviceName != "" {
		return s.DeviceName
	}
	var st struct {
		Settings struct {
			DeviceName string `json:"device_name"`
		} `json:"settings"`
	}
	if c, err := o.conns.Of(ctx, nil, b.ConnectorID); err == nil {
		_ = json.Unmarshal([]byte(c.Settings), &st)
	}
	return cmp.Or(strings.TrimSpace(st.Settings.DeviceName), "stackr")
}

// tsLeftoverNote is what the owner still deletes by hand after the cleanup of
// binding b: "" when the connector deleted the machine, or no cleanup ran.
func (o *Orchestrator) tsLeftoverNote(ctx context.Context, b tsBinding) string {
	s, ok := o.ts.get(b.InstallID)
	if !ok || s.Cleanup != tsCleanupDone || s.DeviceDeleted {
		return ""
	}
	mode, _ := o.tsConnSettings(ctx, b)
	return tsLeftoverText(mode, o.tsDeviceName(ctx, b, s), s.LoggedOut)
}

// tsLeftoverText is the note for device name, which the connector logged out
// (loggedOut) or not and could not delete, in the control server's words.
func tsLeftoverText(mode, name string, loggedOut bool) string {
	lead := "Logged out. "
	if !loggedOut {
		lead = "Could not log out. "
	}
	if mode == "headscale" {
		return lead + "Delete node " + name + " in Headscale (headscale nodes delete)."
	}
	return lead + "Delete " + name + " in Tailscale Machines."
}

// TailscaleLeftovers are the notes of what is left to delete by hand after a
// disconnect or a replaced device, oldest first, one per line in the setting.
// They stay until dismissed one by one: a new add deletes nothing in the old tailnet.
func (o *Orchestrator) TailscaleLeftovers(ctx context.Context) []string {
	v, _, _ := o.store.Settings.Get(ctx, tsLeftoverKey)
	return slices.DeleteFunc(strings.Split(v, "\n"), func(n string) bool { return n == "" })
}

// addTSLeftover keeps note next to the ones already there.
func (o *Orchestrator) addTSLeftover(ctx context.Context, note string) error {
	note = strings.Join(strings.Fields(note), " ")
	notes := o.TailscaleLeftovers(ctx)
	if note == "" || slices.Contains(notes, note) {
		return nil
	}
	return o.store.Settings.Set(ctx, tsLeftoverKey, strings.Join(append(notes, note), "\n"))
}

// DismissTailscaleLeftover clears one note.
func (o *Orchestrator) DismissTailscaleLeftover(ctx context.Context, by *Principal, note string) error {
	if err := o.connAuth(by, nil); err != nil {
		return err
	}
	left := slices.DeleteFunc(o.TailscaleLeftovers(ctx), func(n string) bool { return n == note })
	if len(left) == 0 {
		return o.store.Settings.Delete(ctx, tsLeftoverKey)
	}
	return o.store.Settings.Set(ctx, tsLeftoverKey, strings.Join(left, "\n"))
}
