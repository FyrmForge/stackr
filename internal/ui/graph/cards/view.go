// Package cards draws the canvas cards in v0's look (canvas.templ
// nodeCardFace): the env canvas's cards, their sub-tiles and the traffic
// lanes, and the face pieces (Class, Icon, Top, Status) internal/ui/graph
// draws the drill-down cards with. The graph service decides every field;
// the templ only draws. The <graph-node> wrapper around a card (position,
// hidden inputs, node-moved POST) is internal/ui/graph's; a card face and
// its sub-tiles go inside it as siblings, so a sub-tile's click never
// reaches the card's own drawer GET.
package cards

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	c "github.com/FyrmForge/stackr/internal/ui/components"
)

// CardView is one card on the env canvas. ID is its node id: the tile id
// (service, cron, function, operated, slice, ref), the volume id, or one of
// proxy, internet, vars, secrets. Tile ids are what the Traffic verb names
// its ends with, so a lane needs no mapping.
type CardView struct {
	ID     string
	Kind   string // service | image | cron | function | operated | slice | ref | volume | proxy | internet | vars | secrets
	Name   string
	Detail string // image or repo; cron schedule; "manual" / "on deploy"; engine; "database on pg"
	Drawer string // the drawer GET with its ?tab=; "" = no drawer
	Tab    string // the tab Drawer opens on, pushed as ?tab=

	Host   bool // privileged or devices: the red "host" chip
	Access Access

	RestartPending bool // a saved change waits for the tile's next restart

	Sync  string // env sync review: new | edited | removed; "" = none
	Ghost bool   // a tile the sync would add: dashed, no drawer, nothing running

	NoBackup   bool      // a volume with no schedule: the strip says so
	CapMB      int64     // a volume's size cap in MB; 0 = none
	LastBackup time.Time // a volume's newest finished backup; zero = none
	Faded      bool      // a removed volume: drawn faded

	Via    string // the entry the tile's address comes in through: a chip
	Aside  Aside
	Footer FooterView
	Subs   []SubView // attached volumes, replicas 2 to 4
}

// Aside is the head's last row after the kind chip: the server card's chip
// and faint text, or a tile's published ports (Title is the full list).
type Aside struct{ Chip, Text, Title string }

// Access is a tile's elevated access on its card: the chip naming the
// strongest permission it holds (red like "host", which it replaces), and
// "Waiting for an admin" while a request is open.
type Access struct {
	Chip, Title string
	Waiting     bool
}

// FooterView is a card's live strip (v0 NodeFooter). The env events
// stream re-sends it as event "footer:<card id>" whenever one of its facts
// moves.
type FooterView struct {
	Kind     string    // the card's kind: which strip it is
	Status   string    // tile word (running, degraded, waiting, ...); "" = idle
	Waiting  string    // the param a "waiting" tile misses
	Under    string    // building/queued over a running tile: "running", the word beneath
	Job      string    // that job's kind; "" = unknown
	Since    time.Time // that job's start; zero = none, the line reads as the word alone
	Phase    string    // that job's step ("Pulling image"); "" = the word
	Fail     string    // the last deploy's error while it failed; "" = none
	FailHref string    // a stack card: the failed push's job log; "" = none
	// Note is the work in progress on a stack card ("Building at f9cdc50,
	// started "); NoteAt follows it, NoteHref is the link after it, NoteLink
	// its word. "" = none.
	Note, NoteLink, NoteHref string
	NoteAt                   time.Time
	StoppedAt                string    // a tile the failed promote never reached: the tile it stopped at
	StopHref                 string    // that promote's job log
	Wait                     int       // env card: the release waiting to be promoted here; 0 = none
	Up, Want                 int       // replica roll-up, drawn when Want > 1
	LastRun                  string    // cron/function: "ok · ", "never run", "running · since ", LastAt follows
	LastAt                   time.Time // the last run's start; zero = none
	LastFmt                  string    // LastAt's layout: "15:04" while running, else "02-01 15:04"
	NextRun                  time.Time // cron: the next tick; zero = paused
	Trigger                  string    // function: "manual" / "on deploy", where a cron's next run goes
	Domain                   string    // exposure: the first domain
	More                     int       // exposure: how many other domains
	Domains                  int       // org canvas: "N domains" in place of the hosts (v0 DomainCount)
	Nav                      bool      // the card is itself a link: the host is text, never a nested <a>
	Consumers                int       // slice: the tiles that reach it
	NewVersion               bool      // image watch saw a newer digest or tag: the footer says so where the domain would be
	ExtUpdates               int       // operated postgres: packages with a newer build; 0 = none
	Held                     int       // addresses of the tile the proxy holds closed: an online tile says so
}

// SubView is a sub-tile: the strip of a card dealt under its card, with
// its own drawer.
type SubView struct {
	ID     string
	Kind   string // volume | share | replica
	Label  string
	Detail string // mount path, engine
	Status string // replica state: the dot
	Drawer string
	Tab    string

	NoBackup bool // a volume with no schedule
}

// maxDeck is how many sub-tiles a card deals under it; the CSS has places to
// spare (ui/css/input.css, "Sub-tiles are the deck under a card").
const maxDeck = 3

// moreSuffix marks the summary sub-tile's node id after its card's own.
const moreSuffix = ":more"

// dealt is the sub-tiles v draws: its mounts, all that fit, else the last
// place counts the rest by kind and opens the card's own drawer, on its
// mounts where the kind lists them. Replicas come after and are all drawn:
// each is a live status dot.
// ponytail: mounts plus replicas past the CSS's eight places overlap; cap replicas when a tile runs six.
func dealt(v CardView) []SubView {
	n := slices.IndexFunc(v.Subs, func(s SubView) bool { return s.Kind == "replica" })
	if n < 0 {
		n = len(v.Subs)
	}
	if n <= maxDeck {
		return v.Subs
	}
	more := SubView{
		ID:     v.ID + moreSuffix,
		Kind:   "volume",
		Label:  hidden(v.Subs[maxDeck-1 : n]),
		Drawer: v.Drawer,
		Tab:    v.Tab,
	}
	if url, _, ok := strings.Cut(v.Drawer, "?tab="); ok && slices.Contains([]string{"service", "image", "cron", "function"}, v.Kind) {
		more.Tab = "settings&open=storage"
		more.Drawer = url + "?tab=" + more.Tab
	}
	return append(append(slices.Clone(v.Subs[:maxDeck-1]), more), v.Subs[n:]...)
}

// hidden counts the sub-tiles past the deck: "+4 NAS mounts · +3 volumes".
func hidden(subs []SubView) string {
	var parts []string
	for _, k := range [][2]string{{"share", "NAS mount"}, {"volume", "volume"}} {
		n := 0
		for _, s := range subs {
			if s.Kind == k[0] {
				n++
			}
		}
		if n == 0 {
			continue
		}
		p := "+" + itoa(n) + " " + k[1]
		if n > 1 {
			p += "s"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " · ")
}

// Lane is one traffic direction at the last sample (the Traffic verb's
// Edge): From and To are node ids.
type Lane struct {
	From, To string
	BPS      float64
}

// Rate spells bytes per second the way a lane label reads it.
func Rate(bps float64) string {
	switch {
	case bps >= 1<<20:
		return fmt.Sprintf("%.1f MB/s", bps/(1<<20))
	case bps >= 1<<10:
		return fmt.Sprintf("%.1f KB/s", bps/(1<<10))
	}
	return fmt.Sprintf("%.0f B/s", bps)
}

// Width is the lane's stroke: thicker with the rate, 4 px at most (v0).
func (l Lane) Width() string {
	w := min(4, 1.5+math.Log10(1+l.BPS/1024))
	return strconv.FormatFloat(w, 'f', 2, 64)
}

// System says a kind lives in the column behind the divider: the node
// wrapper sets <graph-node system> from it.
func System(kind string) bool {
	return kind == "proxy" || kind == "internet" || kind == "server" || kind == "entry"
}

// Class is a card face's look by kind (v0 nodeClass). System cards and
// ghost refs are dashed placeholders; volumes and slices sit inset; a
// stack or env card is a deck ([data-deck] draws its layers); the rest
// are raised. card-* classes carry the CSS the canvas block keys on.
func Class(kind string) string {
	const base = "card-face relative block h-full rounded-xl border"
	switch {
	case System(kind):
		return base + " card-system border-dashed border-rw-strong bg-rw-bg/80"
	case kind == "ref":
		return base + " card-ref border-dashed border-rw-accent/50 bg-rw-surface/60 hover:border-rw-accent/80"
	case kind == "volume":
		return base + " bg-rw-inset border-rw-border hover:border-rw-accent/60"
	case kind == "slice":
		return base + " bg-rw-inset border-rw-border hover:border-rw-accent/60 shadow-rw"
	case kind == "stack" || kind == "env":
		return base + " card-deck bg-rw-surface border-rw-border hover:border-rw-accent/60"
	}
	return base + " bg-rw-surface border-rw-border hover:border-rw-accent/60 shadow-rw"
}

// syncChip is the tag a sync review puts on a card: its words and tone.
// It rides the card's top edge: the face has no height to spare for a row.
func syncChip(tag string) (text, class string) {
	switch tag {
	case "new":
		return "New", "border-rw-success/60 text-rw-success"
	case "removed":
		return "Removed", "border-rw-danger/60 text-rw-danger"
	}
	return "Edited", "border-rw-warn/60 text-rw-warn"
}

// KindLabel is the chip under a card's name (v0 kindLabel); "" where the
// canvas already says what the card is.
func KindLabel(kind string) string {
	switch kind {
	case "service", "image":
		return "service"
	case "cron", "function", "slice", "proxy", "connector":
		return kind
	case "xinstall":
		return "connector"
	case "operated":
		return "database"
	}
	return ""
}

// Chip is one tag on a card's head.
type Chip struct{ Text, Class, Title string }

const maxChips = 2

// Chips are the tags a card's head shows, most important first ("Waiting for
// an admin" folds last), cut to maxChips; more is how many folded into "+N".
func Chips(kind string, host bool, acc Access, noted bool, via string) (shown []Chip, more int) {
	const danger = "border-rw-danger/40 bg-rw-danger/10 text-rw-danger"
	var all []Chip
	if acc.Waiting {
		all = append(all, Chip{"Waiting for an admin", "border-rw-warn/40 bg-rw-warn/10 text-rw-warn", ""})
	}
	if acc.Chip != "" {
		all = append(all, Chip{acc.Chip, danger, acc.Title})
	} else if host {
		all = append(all, Chip{"host", danger, "runs privileged or with host devices"})
	}
	if l := KindLabel(kind); l != "" && !noted {
		all = append(all, Chip{l, "border-rw-border bg-rw-inset text-rw-muted", ""})
	}
	if via != "" {
		all = append(all, Chip{via, "border-rw-accent/40 bg-rw-accent/10 text-rw-accentHi", ""})
	}
	// "Waiting for an admin" takes most of the head's width: alone, the rest fold into "+N"
	n := maxChips
	if acc.Waiting {
		n = 1
	}
	if len(all) > n {
		return all[:n], len(all) - n
	}
	return all, 0
}

// run is the colour a last-run line reads in, by its first word. A failed
// run is red only once the tile word is error (three in a row); one
// failure is amber, as the tile is degraded.
func run(line, status string) string {
	switch {
	case strings.HasPrefix(line, "running"):
		return "warn"
	case strings.HasPrefix(line, "ok"):
		return "success"
	case strings.HasPrefix(line, "failed") && status == "error":
		return "danger"
	case strings.HasPrefix(line, "failed"):
		return "warn"
	}
	return "faint"
}

// word is the footer's status line (v0 nodeStatus): its tone and words.
func word(status, waiting string) (tone, text string) {
	switch status {
	case "running", "done":
		return "success", "Online"
	case "live":
		return "success", "Live"
	case "error":
		return "danger", "Crashed"
	case "failed":
		return "danger", "Deploy failed"
	case "notdeployed":
		return "faint", "Not deployed"
	case "pushfailed":
		return "danger", "Push failed"
	case "unhealthy":
		return "warn", "Unhealthy"
	case "degraded":
		return "warn", "Degraded"
	case "offline":
		return "danger", "Placement offline"
	case "unreachable": // a server card's node
		return "danger", "Not answering"
	case "tunnel-down":
		return "warn", "Tunnel down, host alive"
	case "waiting":
		if waiting == "" {
			return "warn", "Waiting for a value"
		}
		return "warn", "Waiting for " + waiting
	case "paused":
		return "warn", "Paused"
	case "starting": // an installed connector's container
		return "warn", "Starting"
	case "stopped":
		return "faint", "Stopped"
	case "warning":
		return "warn", "Has a warning"
	case "building":
		return "warn", "Building"
	case "queued":
		return "warn", "Queued"
	case "installing":
		return "warn", "Installing"
	case "updating":
		return "warn", "Updating"
	case "removing":
		return "warn", "Removing"
	case "":
		return "faint", "idle"
	case "none": // never deployed, as its drawer says
		return "faint", "not deployed"
	}
	return "faint", status
}

// ClosedLine says the card's line is "Online, N addresses closed": a running
// single-replica tile with no release waiting and a closed address.
func (f FooterView) ClosedLine() bool {
	return f.Held > 0 && f.Status == "running" && f.Wait == 0 && f.Want <= 1
}

// heldWord is the status line of an online tile that has closed addresses.
func heldWord(n int) string {
	if n == 1 {
		return "Online, 1 address closed"
	}
	return "Online, " + itoa(n) + " addresses closed"
}

// heldSuffix tells a replica line that addresses are closed too.
func heldSuffix(n int) string {
	if n == 0 {
		return ""
	}
	return ", " + itoa(n) + " closed"
}

// heldTone is amber for a line that has closed addresses, else green.
func heldTone(n int) string {
	if n > 0 {
		return "warn"
	}
	return "success"
}

// elapsed is mm:ss since t, h:mm:ss from an hour (local-time.ts ticks it on).
func elapsed(t time.Time) string {
	s := int(max(time.Since(t), 0) / time.Second)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

// replica is the dot of a replica sub-tile by its container state.
func replica(state string) string {
	switch state {
	case "running":
		return "success"
	case "exited", "dead":
		return "danger"
	case "old", "new": // a deploy's overlap, never red
		return "neutral"
	}
	return "warn"
}

// tone* spell a tone as the classes templ needs whole (tailwind scans
// the source for full class names).
func toneText(t string) string {
	switch t {
	case "success":
		return "text-rw-success"
	case "danger":
		return "text-rw-danger"
	case "warn":
		return "text-rw-warn"
	}
	return "text-rw-faint"
}

// toneBorder is toneDot's hollow form.
func toneBorder(t string) string {
	switch t {
	case "success":
		return "border-rw-success"
	case "danger":
		return "border-rw-danger"
	case "warn":
		return "border-rw-warn"
	}
	return "border-rw-faint"
}

// progressWord is the live job's word: its step when it has named one.
func progressWord(f FooterView) string {
	if f.Phase != "" {
		return f.Phase
	}
	if f.Status == "building" {
		if v := jobVerb(f.Job); v != "" {
			return v
		}
	}
	_, w := word(f.Status, "")
	return w
}

// jobVerb is what a live job of that kind is doing to the tile, so a card
// never keeps the word of the state the job is changing.
func jobVerb(kind string) string {
	switch kind {
	case "deploy", "promote", "env-sync", "seed", "pr":
		return "Deploying"
	case "start":
		return "Starting"
	case "restart":
		return "Restarting"
	case "stop":
		return "Stopping"
	}
	return ""
}

// failMax is how much of an error a card shows; its end says most.
const failMax = 48

// FailLine is the end of a failed deploy's error for a card's line, and the
// whole of its last line for the title; "" when nothing failed.
func FailLine(err string) (short, full string) {
	return c.ErrTail(err, failMax)
}

func toneDot(t string) string {
	switch t {
	case "success":
		return "bg-rw-success"
	case "danger":
		return "bg-rw-danger"
	case "warn":
		return "bg-rw-warn"
	}
	return "bg-rw-faint"
}

// consumers is a slice card's count, where a service shows its domain.
func consumers(n int) string {
	if n == 1 {
		return "1 consumer"
	}
	return itoa(n) + " consumers"
}

// domains is v0's domainCount.
func domains(n int) string {
	if n == 1 {
		return "1 domain"
	}
	return itoa(n) + " domains"
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

// VolFacts is a volume card's second line: its last backup and its cap.
func VolFacts(v CardView) string {
	cap := "no cap"
	switch {
	case v.CapMB > 0 && v.CapMB%1024 == 0:
		cap = itoa(int(v.CapMB/1024)) + " GB cap"
	case v.CapMB > 0:
		cap = itoa(int(v.CapMB)) + " MB cap"
	}
	switch {
	case v.NoBackup:
		return "No backup · " + cap
	case v.LastBackup.IsZero():
		return "Not backed up yet · " + cap
	}
	return "Backup " + v.LastBackup.Format("02-01") + " · " + cap
}
