// Package tile is the tile drawer: one templ per tab, each drawn from its
// view struct inside Drawer (v0's panel header with the tile's actions, the
// image-update strip, the tab strip, a refused action's message). Every
// answer replaces #drawer-view whole, so a tab's forms and confirms all
// target it.
package tile

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"github.com/FyrmForge/stackr/internal/ui/access"
	c "github.com/FyrmForge/stackr/internal/ui/components"
	dnsui "github.com/FyrmForge/stackr/internal/ui/dns"
)

// Root is the id every drawer answer replaces (outerHTML).
const Root = c.DrawerRoot

// Drawer is every tile drawer answer: the shared drawer frame around one
// tab.
func Drawer(v View, body templ.Component) templ.Component {
	d := c.DrawerView{
		Node:     v.Node,
		Title:    v.Name,
		Kind:     v.Source,
		Base:     v.Base,
		Tabs:     v.tabs(),
		Labels:   labels,
		Tab:      v.Tab,
		Error:    v.Error,
		Note:     v.Note,
		Icon:     v.Kind,
		Status:   v.Status,
		Location: v.Location,
		EnvColor: v.EnvColor,
		Actions:  actions(v),
	}
	if v.Live != "" && v.Tab != "terminal" {
		d.Notice = heldRegion(v)
	} else if v.Held > 0 {
		d.Notice = LiveHeld(v)
	}
	if v.Live != "" && v.Tab != "terminal" { // the shell session of the Terminal tab is left alone
		d.Stream = v.Live + "?tab=" + v.Tab
		if v.Was != "" {
			d.Stream += "&was=" + url.QueryEscape(v.Was)
		}
	}
	if v.NewDigest != "" || v.OutsideFile {
		d.Strip = strips(v)
	}
	return c.Drawer(d, body)
}

// View is the drawer around one tab.
type View struct {
	Node     string // the card's node id, for ?drawer=
	Name     string
	Kind     string // service | image | cron | function
	Source   string // the header subtitle: the image it runs or the repo it builds
	Base     string // the drawer URL: tabs add ?tab=, actions add /<verb>
	Tab      string
	Error    string // a refused action's message
	Note     string // what an action did ("Saved. A redeploy is queued.")
	Status   string // a TileBadge word; "" = unknown
	Was      string // the word drawn: the stream starts from it, so a change since the draw is sent
	Held     int    // addresses of the tile the proxy holds closed: the header's chip
	Stopped  bool   // offer Start, not Stop / Restart
	Paused   bool   // cron: offer Resume
	Rebuild  bool   // a git tile: offer Rebuild
	Terminal bool   // the viewer may open a shell (tile.write): show the Terminal tab
	ReadOnly bool   // the viewer may not write: no action buttons; Settings read-only, no Database access or Delete row
	Location string // "stack / env"
	EnvColor string
	Domained bool // the tile has a domain: only then does it see requests (Metrics tab)
	// OutsideFile: the stack runs from its file and the file does not
	// declare this tile, so the next promote removes it.
	OutsideFile bool

	NewDigest  string // a newer image than the one running; "" = none
	AutoUpdate bool   // the watcher deploys it by itself

	Live string // the tile's live stream (…/live); "" = none
}

// Tabs are the tabs a kind has, in strip order. Variables, database
// access, placement and backups are rows of Settings. A key a kind lacks
// falls back to its first tab.
func Tabs(kind string) []string {
	if kind == "cron" || kind == "function" {
		return []string{"runs", "jobs", "logs", "metrics", "settings"}
	}
	return []string{"status", "jobs", "logs", "metrics", "settings"}
}

// tabs is Tabs plus Terminal after Logs, for a viewer who may shell in and
// a kind that keeps a container (cron and function tiles run per job).
func (v View) tabs() []string {
	t := Tabs(v.Kind)
	if i := slices.Index(t, "logs"); v.Terminal && v.Kind != "cron" && v.Kind != "function" {
		t = slices.Insert(slices.Clone(t), i+1, "terminal")
	}
	return t
}

// Tab is the tab a request asks for, as the kind has it. terminal says
// the Terminal tab is offered.
func Tab(kind, tab string, terminal, readOnly bool) string {
	if !slices.Contains(View{Kind: kind, Terminal: terminal, ReadOnly: readOnly}.tabs(), tab) {
		return Tabs(kind)[0]
	}
	return tab
}

var labels = map[string]string{
	"status": "Overview",
	"jobs":   "Deployments",
}

type StatusView struct {
	Word     string
	Replicas []ReplicaView
	// PausedFor is the volume whose backup holds it paused, since
	// PausedSince; "" = none.
	PausedFor   string
	PausedSince time.Time
	Job         *c.JobStatusView // the newest job; nil = none yet
	JobWhen     time.Time
	URLs        []DomainRow
	Port        string        // the container port; "" = none
	Ports       []string      // published host:container pairs
	Access      []access.Perm // elevated access held or waiting, strongest first
}

// Closed is what a closed address says and what its viewer can do about it:
// Text is the line under it; Review is a plain link to the admin's request
// list, Deploy the drawer's own deploy action; both "" = nothing to do.
type Closed struct{ Text, Review, Deploy string }

// HeldText is the header chip: how many addresses are closed.
func HeldText(n int) string {
	if n == 1 {
		return "1 address closed"
	}
	return strconv.Itoa(n) + " addresses closed"
}

// Tag is "old" or "new" while a deploy overlaps the tile's containers; "" = a replica.
type ReplicaView struct{ ID, Name, State, Health, Tag string }

type LogsView struct {
	Replicas  []ReplicaView
	Container string // the replica followed; "" = the first
	Run       string // a run's log instead of a replica's
	Runs      bool   // a cron or function: its logs are its runs'
	Pane      c.LogPaneView
	History   string // the log viewer's URL; "" = log history is off
}

// TerminalView is the Terminal tab: the shell endpoint for the chosen
// replica.
type TerminalView struct {
	Replicas  []ReplicaView
	Container string // the replica shelled into; "" = none running
	URL       string // the terminal websocket endpoint, container included
}

type DomainsView struct {
	Refs    string // where the ${{ popup loads from, for a domain
	Rows    []DomainRow
	Admin   bool              // raw Caddy snippets are an admin's
	Managed []string          // the managed domains the tile may use: the add form's list
	Replace *ReplaceOffer     // an add refused on a record stackr did not create
	NoIP    *NoIPRefusal      // an add refused on an ingress node with no public IP
	Ask     *c.AskView        // an add refused until it flips an address: one yes posts it again
	Kept    map[string]string // a refused add's form, drawn again open; nil = none
	Port    string            // the tile's container port: the add form's prefill
	// GateRefs are the env's variable and secret names as `${{ params.c.n }}`
	// references: the gate password is picked from them, never typed.
	GateRefs []string
	// AutoHost is the generated name the auto button would attach, "" = not known.
	AutoHost string
}

// preview is the address line before anything is typed: the form's own
// script keeps it live.
func (d DomainsView) preview() string {
	h := d.typed("host")
	if len(d.Managed) > 0 {
		h = d.Managed[0]
	}
	return "https://" + h
}

// ReplaceOffer is the "Replace it" question: Vals is the refused add's
// form, replace on, posted again on yes; Form is that form, drawn again
// open so a Cancel keeps what was typed.
type ReplaceOffer struct {
	Host, Vals string
	Form       map[string]string
	Adopt      bool // the record already points at our node: ask to manage it, not replace it
}

// NoIPRefusal names the ingress node with no public IP; Link opens its
// Network tab ("" = the viewer is not a server admin).
type NoIPRefusal struct {
	Node, Link string
}

// typed is the refused add's value of form key k, "" with none.
func (d DomainsView) typed(k string) string {
	if d.Replace != nil {
		return d.Replace.Form[k]
	}
	return d.Kept[k]
}

type DomainRow struct {
	ID, Host, Path, Port string
	HTTPS, Auto          bool
	Redirect             string
	Raw                  string
	// Closed is set when the proxy holds this address closed.
	Closed *Closed
	// Move is where the address stands in a move between public and private
	// ("Going private, 2 of 4: ..."); "" = not moving.
	Move string
	// Gate is the basic-auth user ("" = none); Locked is why the address
	// answers nobody ("" = not locked).
	Gate, Locked string
	// Source is where the name's DNS comes from: a managed domain's
	// connector ("managed by example.com via Namecheap (server)"); "" = set
	// by hand. A generated name says so on its own.
	Source string
	Cert   c.CertView // an HTTPS host's certificate state
	// Applying: the proxy push that carries the row has not landed;
	// ApplyErr is why the last one failed ("" = none).
	Applying bool
	ApplyErr string
	// Records is the host's custom DNS records; nil = no managed domain
	// covers it.
	Records *dnsui.RecordsView
	// Access is "Who can reach it"; nil for a raw Caddy row, which no guard covers.
	Access *DomainAccessView
	// Ingress is "Tile ingress"; nil for a raw Caddy row.
	Ingress *TileIngressView
}

// TileIngressView is an address's "Tile ingress": what applies, why, and
// what it may be set to.
type TileIngressView struct {
	Picked  string // the name that applies
	Label   string // Picked as text
	Why     string // where the value comes from; "" = none to say
	Private bool   // Picked has no public address record
	Blocked string // Private but not servable: the reason; "" = it can be
	Choices []IngressChoice
	Edit    string     // where the editor posts; "" = no pencil
	Open    bool       // the editor is open after a refusal
	Error   string     // a refused save's reason
	Ask     *c.AskView // a refusal that lists what the save flips: one yes, then the save goes through
	Refused bool       // drawn again after a refusal: Picked is the typed pick, still to save
}

// IngressChoice is one radio of the editor.
type IngressChoice struct {
	Name, Label, Hint string
	Disabled          bool // cannot be picked now: Tailscale with no connector
}

// DomainAccessView is a domain's "Who can reach it": its stored values and, while
// the editor is open, what is staged in it.
type DomainAccessView struct {
	Through   string   // "" (server default), direct or proxy
	Mode      string   // anyone or only
	Addresses []string // as written; refs stay refs
	Default   string   // what the server default resolves to: direct or proxy
	Problem   string   // why the allow list cannot be resolved; "" = it can
	Edit      string   // where the editor posts; "" = read only
	Open      bool     // the editor is open (a staged add or remove, a refusal)
	Error     string   // a refused save's reason
	// TailnetOnly: the address's Tile ingress is Tailscale, so only the
	// tailnet reaches it whatever the server default says.
	TailnetOnly bool
}

// InternetView is a tile's "Internet access": its own value and, left empty,
// what it inherits and from where.
type InternetView struct {
	Own     string // "", open or none
	Eff     string // the value in effect: open or none
	Inherit string // what an empty Own would be: open or none
	From    string // the rung Inherit comes from; "" = the default
	NoOpen  bool   // the viewer may not pick Open
	Edit    string // where the editor posts; "" = read only
}

// Word is the value in effect as text.
func (a InternetView) Word() string {
	if a.Eff == "none" {
		return "None"
	}
	return "Open"
}

// InheritWord is what an empty value would be: the rung's, else open.
func (a InternetView) InheritWord() string {
	if a.Inherit == "none" {
		return "None"
	}
	return "Open"
}

// Tag is the rung marker of an inherited value.
func (a InternetView) Tag() string {
	if a.Own != "" {
		return ""
	}
	return a.From
}

func throughWord(t string) string {
	switch t {
	case "direct":
		return "Direct"
	case "proxy":
		return "Trusted proxies"
	}
	return "Server default"
}

// Read is the row as text: how it is reached, who may visit.
func (a DomainAccessView) Read() string {
	who := "anyone"
	switch n := len(a.Addresses); {
	case a.Mode != "only":
	case n == 1:
		who = "1 address"
	default:
		who = strconv.Itoa(n) + " addresses"
	}
	if a.TailnetOnly {
		if a.Mode != "only" {
			return "Tailnet only"
		}
		return "Tailnet only, " + who
	}
	return throughWord(a.Through) + ", " + who
}

// PortsRead is the port sources as text.
func (a DomainAccessView) PortsRead() string {
	switch n := len(a.Addresses); {
	case a.Mode != "only":
		return "Anyone"
	case n == 1:
		return "1 address"
	default:
		return strconv.Itoa(n) + " addresses"
	}
}

// Quiet says the row holds nothing of its own: the server default, anyone.
func (a DomainAccessView) Quiet() bool { return a.Through == "" && a.Mode != "only" && !a.TailnetOnly }

// DefaultWord is what the server default resolves to, for its radio.
func (a DomainAccessView) DefaultWord() string {
	if a.Default == "proxy" {
		return "Server default (trusted proxies)"
	}
	return "Server default (direct)"
}

// RedirectCode is the status the Caddy route sends: a generated redirect
// (a rename's old host) is a 308, a declared one a 301.
func (r DomainRow) RedirectCode() string {
	if r.Auto {
		return "308"
	}
	return "301"
}

type EnvView struct {
	Rows []EnvRow
	Text string   // KEY=VALUE per line, for the editor
	Kept []string // multi-line values the editor cannot hold; they stay as they are
	Raw  bool     // the KEY=VALUE text instead of the rows
	// Refs is where the ${{ popup loads the references from.
	Refs string
}

type EnvRow struct {
	Name, Value string
	Ref         bool // the value holds a ${{ }} reference
	Multi       bool // the value is on more than one line: shown, edited in the raw text
}

// AccessView is the slices a tile reaches: the entries its slice_access
// names, the creds it holds (a slice it only refs shows once bound), and
// the env's slice tiles for the add form.
type AccessView struct {
	Entries  []AccessEntry
	Bindings []AccessBinding
	Slices   []string
}

// AccessEntry is one slice_access entry; Link "" = no such slice tile.
type AccessEntry struct{ Slice, Link, Access string }

type AccessBinding struct {
	Slice, Link, Access, User string
	Since                     time.Time
}

// JobsView: Poll is the tab's URL, re-fetched every 2s while a job is
// moving (Fast) and every 5s when idle, so a job started elsewhere appears.
type JobsView struct {
	Rows []JobRow
	Poll string
	Fast bool
}

// Cancel is the cancel action's URL; "" = no button (finished, or no verb).
// Line is the release line the job makes ("rebuild"), Waits why a queued
// job has not started; "" = none. Href is the job's log page.
type JobRow struct {
	Kind, Line, State, Error, Cancel, Waits, Href string
	Retry                                         string // POST target: the tile's normal deploy, on a failed row
	When                                          time.Time
	Here                                          bool // a failed promote stopped at this tile
}

type ImageView struct {
	Ref, Digest, LastDigest, LastTag, LastError string
	// Status is image watch's verdict in words (Image.Status); Version the
	// version label of LastDigest, "" = none read.
	Status, Version string
	// VersionUnread: the last version label read failed (shown as unknown).
	VersionUnread bool
	Checked       time.Time // zero = never
}

// SettingsView is the Settings tab: one accordion row per group, each row
// its own form. What saves on its own (domains, variables, database
// access, ingress and exits) sits in its row.
type SettingsView struct {
	Name, Kind string
	// RenameCuts: a new name loses a forward auth approval a domain of the tile
	// uses, so its site is offline until an admin approves it again.
	RenameCuts bool
	Refs       string            // where the ${{ popup loads the references from
	Vals       map[string]string // form key → stored value; a key the kind does not carry is absent
	From       map[string]string // an empty limit: the rung it inherits from ("org")
	Inherit    map[string]string // an empty limit: the value it inherits ("2 cores")
	Open       string            // the row open on load; "" = none
	Domains    *DomainsView      // nil = the kind has no endpoint
	Image      *ImageView        // nil = nothing pulled to watch
	Env        EnvView
	Access     AccessView
	Volumes    []VolumeRow
	Mounts     Mounts
	Placement  string // the ingress and exits fragment's URL
	// Ports is "Allowed sources" of the server ports; nil = nothing to limit
	// (no published ports, or the host network).
	Ports *DomainAccessView
	// Internet is the "Internet access" row; nil = the tile has none (host
	// network, or a kind that runs nothing long).
	Internet *InternetView
	Exposed  string // the image's EXPOSE port when the tile sets none ("9200"); "" = none known
	Ingress  string // where traffic comes in, "h4 (from env)"; "" = not known
	OwnExits bool   // the tile lists its own exits
	// PlacementSet: the tile picks its own ingress or exits
	PlacementSet bool
	// ConfigRepo: the stack has a config repo, so Files has something to read
	ConfigRepo bool
}

// rowRefused: the refusal drawn here came from a row's settings form (it
// posts fields); a domain or variables form in the same row does not, so
// its port is never the container port's.
func rowRefused(ctx context.Context) bool {
	r := c.RefusedHere(ctx)
	return r != nil && r.Vals.Has("fields")
}

// kept is a field's value: what was typed when its row's save was
// refused, else stored. Summaries and marks read Vals, never this.
func (s SettingsView) kept(ctx context.Context, key string) string {
	if rowRefused(ctx) {
		return c.Kept(ctx, key, s.Vals[key])
	}
	return s.Vals[key]
}

// on is a checkbox's state, as kept.
func (s SettingsView) on(ctx context.Context, key string) bool {
	if rowRefused(ctx) {
		return c.KeptOn(ctx, key, s.Vals[key] == "1")
	}
	return s.Vals[key] == "1"
}

// keptErr is the refusal's reason under the field it names.
func keptErr(ctx context.Context, key string) string {
	if rowRefused(ctx) {
		return c.KeptErr(ctx, key, "")
	}
	return ""
}

// Has: the kind carries this key, so the form draws its field.
func (s SettingsView) Has(key string) bool {
	_, ok := s.Vals[key]
	return ok
}

// ShowFiles: the Files field draws when the stack has a config repo or the
// tile already holds files lines; its key is then left out of Keys, so a
// save leaves the stored value alone.
func (s SettingsView) ShowFiles() bool {
	return s.ConfigRepo || s.Vals["files"] != ""
}

// Any: the kind carries one of keys, so their row draws.
func (s SettingsView) Any(keys ...string) bool {
	return slices.ContainsFunc(keys, s.Has)
}

// Keys are the drawn fields among keys, posted back so a row's save
// writes only these (an unticked checkbox posts nothing, and still
// clears).
func (s SettingsView) Keys(keys ...string) string {
	ks := slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return !s.Has(k) || k == "files" && !s.ShowFiles() })
	slices.Sort(ks)
	return strings.Join(ks, " ")
}

// The rows' form keys. Shm size and depends on sit under Run's advanced.
var (
	sourceKeys   = []string{"git_url", "branch", "image", "update_policy", "tag_policy"}
	buildKeys    = []string{"dockerfile", "build_context", "watch_paths", "build_args"}
	scheduleKeys = []string{"schedule", "trigger", "timeout_minutes"}
	runKeys      = []string{"entrypoint", "command", "user", "restart_policy", "replicas", "shm_size_mb", "depends_on"}
	networkKeys  = []string{"port", "endpoint_protocol"}
	storageKeys  = []string{"volumes", "files"}
	healthKeys   = []string{"health_http_path", "health_http_status", "health_http_interval_s", "health_http_timeout_s", "health_http_retries", "health_exec_cmd", "health_exec_interval_s", "health_exec_timeout_s", "health_exec_retries", "health_exec_start_period_s"}
	resourceKeys = []string{"cpu_limit", "mem_limit_mb"}
	hostKeys     = []string{"privileged", "devices", "lan", "internet", "build_internet", "published_ports", "published_allow", "host_network"}
	// the row's own form leaves published_allow out: its editor saves apart,
	// and a save of the form must never write it
	hostFormKeys = []string{"privileged", "devices", "lan", "published_ports", "host_network"}
)

// defaults are what a field holds when nobody set it; every other key's
// default is empty.
var defaults = map[string]string{
	"replicas":          "1",
	"restart_policy":    "always",
	"update_policy":     "manual",
	"trigger":           "manual",
	"endpoint_protocol": "http",
	"dockerfile":        "Dockerfile",
	"build_context":     ".",
	"timeout_minutes":   "30", // the tile leaf's DefaultTimeout
}

// identity keys say what the tile is, not how it differs: never marked.
var identity = map[string]bool{"git_url": true, "branch": true, "image": true, "schedule": true}

// Changed: the field differs from what the tile would hold unset.
func (s SettingsView) Changed(key string) bool {
	v := s.Vals[key]
	return !identity[key] && v != "" && v != defaults[key]
}

// builds: a repo tile, or a run kind pointed at a repo.
func (s SettingsView) builds() bool {
	return s.Any(buildKeys...) && (s.Kind == "service" || s.Vals["git_url"] != "")
}

// lines counts a textarea's non-empty lines.
func lines(v string) int {
	n := 0
	for l := range strings.SplitSeq(v, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// count is "no volumes", "1 volume", "2 volumes".
func count(n int, one, many string) string {
	switch n {
	case 0:
		return "no " + many
	case 1:
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// join is a summary's parts, the empty ones dropped.
func join(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(p string) bool { return p == "" }), " · ")
}

func generalSummary(s SettingsView) string { return join(s.Name, s.Kind) }

func sourceSummary(s SettingsView) string {
	if u := s.Vals["git_url"]; u != "" {
		u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "git@")
		return join(u, cmp.Or(s.Vals["branch"], "default branch"))
	}
	pol := ""
	if s.Has("update_policy") {
		pol = "notify on a new version"
		if s.Vals["update_policy"] == "auto" {
			pol = "deploy new versions"
		}
	}
	return join(cmp.Or(s.Vals["image"], "no image"), pol)
}

func buildSummary(s SettingsView) string {
	args := ""
	if n := lines(s.Vals["build_args"]); n > 0 {
		args = count(n, "build arg", "build args")
	}
	return join(cmp.Or(s.Vals["dockerfile"], "Dockerfile"), "context "+cmp.Or(s.Vals["build_context"], "."), args)
}

func scheduleSummary(s SettingsView) string {
	when := s.Vals["schedule"]
	if s.Has("trigger") {
		when = "runs manually"
		if s.Vals["trigger"] == "on_deploy" {
			when = "runs on every deploy"
		}
	}
	most := ""
	if m := s.Vals["timeout_minutes"]; m != "" {
		most = "max " + m + " min"
	}
	return join(cmp.Or(when, "no schedule"), most)
}

var restartWords = map[string]string{"always": "restart always", "on-failure": "restart on failure", "no": "never restart"}

func runSummary(s SettingsView) string {
	cmdWord := "image command"
	if s.Vals["command"] != "" {
		cmdWord = "own command"
	}
	if s.Vals["entrypoint"] != "" {
		cmdWord = "own entrypoint"
		if s.Vals["command"] != "" {
			cmdWord = "own entrypoint and command"
		}
	}
	restart, reps := "", ""
	if s.Has("restart_policy") {
		restart = restartWords[cmp.Or(s.Vals["restart_policy"], "always")]
	}
	if s.Has("replicas") {
		n, _ := strconv.Atoi(s.Vals["replicas"])
		reps = count(max(n, 1), "replica", "replicas")
	}
	return join(cmdWord, restart, reps)
}

func networkSummary(s SettingsView) string {
	port := ""
	if s.Has("port") {
		port = "no port"
		if p := s.Vals["port"]; p != "" {
			port = p + " " + cmp.Or(s.Vals["endpoint_protocol"], "http")
		}
	}
	doms := ""
	if s.Domains != nil {
		doms = count(len(s.Domains.Rows), "domain", "domains")
	}
	ing := ""
	if s.Ingress != "" {
		ing = "ingress " + s.Ingress
	}
	exits := ""
	if s.OwnExits {
		exits = "own exits"
	}
	return cmp.Or(join(port, doms, ing, exits), "exits from the env")
}

func storageSummary(s SettingsView) string {
	return join(count(lines(s.Vals["volumes"]), "mount", "mounts"), count(lines(s.Vals["files"]), "file", "files"))
}

func healthSummary(s SettingsView) string {
	var what []string
	if p := s.Vals["health_http_path"]; p != "" {
		what = append(what, "HTTP GET "+p+every(s.Vals["health_http_interval_s"]))
	}
	if s.Vals["health_exec_cmd"] != "" {
		what = append(what, "command"+every(s.Vals["health_exec_interval_s"]))
	}
	if len(what) == 0 {
		return "no check"
	}
	return strings.Join(what, ", ")
}

func every(i string) string {
	if i == "" {
		return ""
	}
	return " every " + i + " s"
}

// limit is one limit in words: its own value, or what it inherits and
// from where.
func (s SettingsView) limit(key, one, many string) string {
	v, from := s.Vals[key], ""
	if v == "" {
		v, from = s.Inherit[key], s.From[key]
	}
	w := "no limit"
	switch v {
	case "", "0":
	case "1":
		w = v + " " + one
	default:
		w = v + " " + many
	}
	if from != "" {
		w += " (from " + from + ")"
	}
	return w
}

func resourcesSummary(s SettingsView) string {
	return join(s.limit("cpu_limit", "core", "cores"), s.limit("mem_limit_mb", "MB", "MB"))
}

func variablesSummary(s SettingsView) string {
	if len(s.Env.Rows) == 0 {
		return "none"
	}
	return strconv.Itoa(len(s.Env.Rows)) + " set"
}

func accessSummary(s SettingsView) string {
	var parts []string
	for _, e := range s.Access.Entries {
		parts = append(parts, e.Slice+" "+e.Access)
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func hostSummary(s SettingsView) string {
	var parts []string
	if s.Vals["privileged"] != "" {
		parts = append(parts, "privileged")
	}
	if n := lines(s.Vals["devices"]); n > 0 {
		parts = append(parts, count(n, "device", "devices"))
	}
	if s.Vals["lan"] != "" {
		parts = append(parts, "LAN")
	}
	if s.Internet != nil && s.Internet.Eff == "none" {
		parts = append(parts, "no internet")
	}
	if s.Vals["build_internet"] == "none" {
		parts = append(parts, "build: no internet")
	}
	if n := lines(s.Vals["published_ports"]); n > 0 {
		parts = append(parts, count(n, "server port", "server ports"))
	}
	if n := lines(s.Vals["published_allow"]); n > 0 && strings.TrimSpace(s.Vals["published_allow"]) != "anyone" {
		parts = append(parts, count(n, "allowed source", "allowed sources"))
	}
	if s.Vals["host_network"] != "" {
		parts = append(parts, "host network")
	}
	if len(parts) == 0 {
		if s.Has("build_internet") && !s.Any(hostFormKeys...) { // only build internet here: it needs no approval
			return "none"
		}
		return "none, needs an admin"
	}
	return strings.Join(parts, ", ")
}

// rowSet: a row whose list the tile fills itself (domains, ingress and
// exits, variables, database access) differs from a bare tile.
func rowSet(s SettingsView, key string) bool {
	switch key {
	case "network":
		return s.PlacementSet || (s.Domains != nil && len(s.Domains.Rows) > 0)
	case "variables":
		return len(s.Env.Rows) > 0
	case "dbaccess":
		return len(s.Access.Entries) > 0
	}
	return false
}

// settingsRows are the accordion's rows the kind has, in order; a row is
// marked when one of its fields is.
func settingsRows(v View, s SettingsView) []c.AccRow {
	all := []struct {
		on        bool
		key, name string
		sum       func(SettingsView) string
		keys      []string
		body      templ.Component
	}{
		{true, "general", "General", generalSummary, nil, general(v, s)},
		{s.Any(sourceKeys...), "source", "Source", sourceSummary, sourceKeys, sourceRow(v, s)},
		{s.builds(), "build", "Build", buildSummary, buildKeys, buildRow(v, s)},
		{s.Any(scheduleKeys...), "schedule", "Schedule", scheduleSummary, scheduleKeys, scheduleRow(v, s)},
		{s.Any(runKeys...), "run", "Run", runSummary, runKeys, runRow(v, s)},
		{true, "network", "Network", networkSummary, networkKeys, networkRow(v, s)},
		{s.Any(storageKeys...), "storage", "Volumes & mounts", storageSummary, storageKeys, storageRow(v, s)},
		{s.Any(healthKeys...), "health", "Health", healthSummary, healthKeys, healthRow(v, s)},
		{s.Any(resourceKeys...), "resources", "Resources", resourcesSummary, resourceKeys, resourcesRow(v, s)},
		{true, "variables", "Variables", variablesSummary, nil, Env(v, s.Env)},
		{true, "dbaccess", "Database access", accessSummary, nil, Access(v, s.Access)},
		{s.Any(hostKeys...), "host", "Host access", hostSummary, hostKeys, hostRow(v, s)},
		{!v.ReadOnly, "delete", "Delete", func(SettingsView) string { return "" }, nil, deleteRow(v)},
	}
	var out []c.AccRow
	for _, r := range all {
		if r.on {
			out = append(out, c.AccRow{Key: r.key, Title: r.name, Summary: r.sum(s), Changed: slices.ContainsFunc(r.keys, s.Changed) || rowSet(s, r.key), Body: r.body})
		}
	}
	return out
}

type RunsView struct {
	Next time.Time // cron: the next tick; zero = paused or none
	Rows []RunRow
	Poll string // re-fetched every 2s while a run is live (Fast), else every 5s; "" = no poll
	Fast bool
}

type RunRow struct {
	ID, Status, Trigger, Took, Exit string
	Started                         time.Time
	Mem, CPU                        string // peak memory and CPU time; "" = not measured
	Live                            bool   // offer stop
}

type VolumeRow struct {
	ID, Name, State, Drawer string
	OnDisk                  bool // stored on the node disk
}

// Mounts is the Storage row's mounts: one row per volumes line, as stored
// or as typed into a refused save. Declared are the env's volumes and
// Shares the org's shares a row's source picker offers; Host: the viewer
// may pick a host path. Declare links to env Settings. Managed: the stack
// file declares the volumes, so a new one cannot be made here.
type Mounts struct {
	Rows     []MountRow
	Declared []string
	Shares   []string
	Host     bool
	Declare  string
	Managed  bool
}

// MountRow is one volumes line; Line is its line in the volumes value
// (1-based), 0 for the blank row. Kind is "vol", "share" or "host" ("" for
// the blank row, "new" for a volume the save creates first). Src is the
// volume or share name; Sub the share subfolder, the host path or the new
// volume's name.
type MountRow struct {
	Kind, Src, Sub, Path string
	RO                   bool
	Line                 int
}

// Volumes are the volumes the row's picker offers: the declared ones, and
// the row's own when the env does not declare it, so it stays as saved.
func (m Mounts) Volumes(r MountRow) []string {
	if r.Kind != "vol" || r.Src == "" || slices.Contains(m.Declared, r.Src) {
		return m.Declared
	}
	return append(slices.Clone(m.Declared), r.Src)
}

// ShareNames is the same for shares.
func (m Mounts) ShareNames(r MountRow) []string {
	if r.Kind != "share" || r.Src == "" || slices.Contains(m.Shares, r.Src) {
		return m.Shares
	}
	return append(slices.Clone(m.Shares), r.Src)
}

// HostOK says the row may pick a host path: an admin, or a row that has one.
func (m Mounts) HostOK(r MountRow) bool { return m.Host || r.Kind == "host" }

// NewOK says the picker offers "New volume": the env's volumes are ours to add.
func (m Mounts) NewOK() bool { return !m.Managed }

// lineErr is the refusal on one line of the volumes value ("volumes.2").
// A refusal that names no line marks every line, as it is about them all.
func lineErr(ctx context.Context, line int) string {
	if line == 0 {
		return ""
	}
	if r := c.RefusedHere(ctx); r != nil {
		for k := range r.More {
			if strings.HasPrefix(k, "volumes.") {
				return keptErr(ctx, "volumes."+strconv.Itoa(line))
			}
		}
	}
	return keptErr(ctx, "volumes")
}

func shareSub(m MountRow) string {
	if m.Kind == "share" {
		return m.Sub
	}
	return ""
}

func hostPath(m MountRow) string {
	if m.Kind == "host" {
		return m.Sub
	}
	return ""
}

func newName(m MountRow) string {
	if m.Kind == "new" {
		return m.Sub
	}
	return ""
}

// mountText is a saved mount at rest: "media / Movies → /source/Movies".
func mountText(m MountRow) string {
	from := m.Src
	switch {
	case m.Kind == "host", m.Kind == "new":
		from = m.Sub
	case m.Kind == "share" && m.Sub != "":
		from += " / " + m.Sub
	}
	return cmp.Or(from, "No source") + " → " + m.Path
}

// mountErr is the refusal on a row: the blank one stays clean.
func mountErr(ctx context.Context, m MountRow) string { return lineErr(ctx, m.Line) }

// portHint is the Container port's: what it is, and the image's own port.
func portHint(exposed string) string {
	h := "Where the proxy sends traffic inside the container. Nothing opens on the node."
	if exposed != "" {
		h += " The image listens on " + exposed + "."
	}
	return h
}

func placementWord(set bool) string {
	if set {
		return ": set on this tile"
	}
	return ": inherited"
}

// domainSource says where a domain row's name comes from (item 34).
func domainSource(r DomainRow) string {
	switch {
	case r.Auto:
		return "Generated name."
	case r.Source != "":
		return "DNS " + r.Source + "."
	}
	return "DNS set by hand."
}

// PortRow is one published host port: the mapping, the protocol and its
// grant (nil = none read).
type PortRow struct {
	Map, Proto string
	Grant      *access.Perm
}

// PortRows pairs each published "host:container[/udp]" line with its port
// grant, and returns the other perms untouched.
func PortRows(ports []string, perms []access.Perm) (rows []PortRow, rest []access.Perm) {
	used := map[int]bool{}
	for _, l := range ports {
		m, proto := l, "tcp"
		if a, p, ok := strings.Cut(l, "/"); ok {
			m, proto = a, p
		}
		host, _, _ := strings.Cut(m, ":")
		want := host
		if proto == "udp" {
			want += "/udp"
		}
		r := PortRow{Map: strings.Replace(m, ":", " to ", 1), Proto: proto}
		for i, p := range perms {
			if p.Kind == access.KindPort && p.Detail == want && !used[i] {
				used[i], r.Grant = true, &perms[i]
				break
			}
		}
		rows = append(rows, r)
	}
	for i, p := range perms {
		if used[i] {
			continue
		}
		// An old and a new src: line both read "Image and command"; one row,
		// waiting if either waits.
		if p.Kind == access.KindSource {
			if j := slices.IndexFunc(rest, func(r access.Perm) bool { return r.Kind == access.KindSource }); j >= 0 {
				rest[j].Waiting = rest[j].Waiting || p.Waiting
				continue
			}
		}
		rest = append(rest, p)
	}
	return rows, rest
}

// ask is the editor's Ask, aimed at the editor's own form.
func (t TileIngressView) ask() c.AskView {
	a := *t.Ask
	a.Action, a.Target = t.Edit, "#"+Root
	return a
}

// ask is the add form's Ask, aimed at the add form.
func (d DomainsView) ask(action string) c.AskView {
	a := *d.Ask
	a.Action, a.Target = action, "#"+Root
	return a
}

// moreErr is whether the refusal is about a field of the Add domain form's
// folded More part: it opens, or nobody sees the reason.
func moreErr(ctx context.Context) bool {
	for _, k := range []string{"path", "redirect_to", "forward_auth", "gate_user", "gate_pw"} {
		if c.KeptErr(ctx, k, "") != "" {
			return true
		}
	}
	return false
}
