// Package graph builds one canvas: which cards and edges exist at a level
// of the tree, their worst-of status, ghost refs, and where unsaved cards
// go (arrange.go). It reads many leaves and writes only through
// leaf/canvas. The web layer maps a View to templ; it decides nothing.
package graph

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/canvas"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	lrun "github.com/FyrmForge/stackr/internal/service/internal/leaf/run"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/stack"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	ltraffic "github.com/FyrmForge/stackr/internal/service/internal/leaf/traffic"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Flow struct {
	// NoBackup marks live, non-archive volumes with no schedule; nil = none asked.
	NoBackup func(ctx context.Context, vs []store.Volume) map[string]bool
	// LastBackup is when the volume's newest finished backup began; false = none.
	LastBackup func(ctx context.Context, volumeID string) (time.Time, bool)
	Orgs       *org.Leaf
	Stacks     *stack.Leaf
	Envs       *environment.Leaf
	Tiles      *tile.Leaf
	Params     *params.Leaf
	Tiers      *tier.Leaf
	Volumes    *volume.Leaf
	Domains    *domain.Leaf
	Operated   *operated.Leaf
	Conns      *connector.Leaf
	Releases   *release.Leaf
	Jobs       *job.Leaf
	Runs       *lrun.Leaf
	Canvas     *canvas.Leaf
	Images     *image.Leaf
	// Target is a slice tile's instance tile as a deploy resolves it
	// (flow/deploy); an error is why it does not resolve.
	Target func(ctx context.Context, s store.Tile) (store.Tile, error)
	// Slice is a slice tile's status word (flow/operated SliceWord).
	Slice func(ctx context.Context, s store.Tile) (string, error)
	// Word turns an operated tile's container word into the instance's
	// (flow/operated Word): "starting" while its logins are not back.
	Word func(ctx context.Context, t store.Tile, st tile.State) (string, error)
	// ExtUpdates is how many extension packages of an operated instance have
	// an update (the daily check); nil = none asked.
	ExtUpdates func(ctx context.Context, m store.OperatedInstance) int
	// Noun is what slice tile s is on instance m, as the card says it.
	Noun func(ctx context.Context, m store.OperatedInstance, s store.Tile) string
	// Label is an instance's engine as the card says it; nil = its name.
	Label func(m store.OperatedInstance) string
	// Held is how many of a tile's addresses the proxy holds closed; nil = none.
	Held func(tileID string) int
	// RestartPending says a saved change waits for the tile's next restart;
	// nil = none.
	RestartPending func(tileID string) bool
	// PausedFor is the volume whose running backup holds a tile paused, and
	// since when; nil = none asked.
	PausedFor func(ctx context.Context, t store.Tile) (string, time.Time, bool)
	// Phase is the step a live job of a tile is at ("Pulling image");
	// "" = no word beyond the job's own. nil = none asked.
	Phase func(ctx context.Context, j store.Job, tileSlug string) string
	// PushFail is the error of a stack's last push when it failed; nil = none asked.
	PushFail func(ctx context.Context, stackID string) (jobID, msg string, failed bool)
	// Stop is the env's last promote when it failed at a tile; nil = none asked.
	Stop func(ctx context.Context, envID string) (Stopped, bool)
	// Building is the stack's push job that is queued or running; nil = none asked.
	Building func(ctx context.Context, stackID string) (jobID, sha string, at time.Time, queued, ok bool)
	// Parked is the first value a job of the stack (of one env when envID is
	// not "") waits for, and where to set it; nil = none asked.
	Parked func(ctx context.Context, stackID, envID string) (param, href string, ok bool)
	// Server is the node the env runs on, as its published ports reach it;
	// ok false (or nil) = no server card.
	Server func(ctx context.Context, envID string) (Server, bool)
	// Entries are the outside services the env's addresses come in through,
	// one per connection; nil = none asked.
	Entries func(ctx context.Context, envID string) []Entry
	// Installs are the outside connectors installed at a level the viewer
	// may see: an org canvas gets the org's, home the server level ones;
	// nil = none asked. status false skips every read of the container.
	Installs func(ctx context.Context, s canvas.Scope, status bool) []Install
}

// Install is an installed outside connector's card. Detail is the line under
// the label, Status one of running, starting, stopped or warning. Open says
// the viewer may open its drawer.
type Install struct {
	ID, Label, Detail, Status string
	Open                      bool
}

// Entry is an entry card: Name is the connection's kind label, Detail the
// ingress it offers, Status a node word, Hosts the addresses that use it
// (each tile with one gets Name as a chip).
type Entry struct {
	ID, Name, Detail, Status string
	Hosts                    []string
}

// Server is the server card's facts. Addr is the address the ports open on
// ("host ports" when unknown), Chip says how it is reached ("public", "NAT",
// "" = unknown), Aside is the faint word after it. Status is a node word.
type Server struct{ Name, Addr, Chip, Aside, Status string }

// Node kinds besides the tile kinds (service, image, operated, cron,
// function), which a tile card carries as is.
const (
	KindOrg       = "org"
	KindStack     = "stack"
	KindEnv       = "env"
	KindConnector = "connector"
	KindVars      = "vars"
	KindSlice     = "slice"
	KindRef       = "ref" // ghost: lives up the tree or in another env
	KindVolume    = "volume"
	KindReplica   = "replica" // sub-tile only
	KindShare     = "share"   // sub-tile only: a share mount
	KindProxy     = "proxy"
	KindInternet  = "internet"
	KindServer    = "server"   // the node a tile's published ports open on
	KindEntry     = "entry"    // an outside service in front of the proxy
	KindInstall   = "xinstall" // an installed outside connector
)

// Edge kinds (data-edge-kind).
const (
	EdgeRef     = "ref"
	EdgeIngress = "ingress"
	EdgeEgress  = "egress"
	EdgeShared  = "shared"
	EdgeStartup = "startup"
	EdgeSource  = "source"
	EdgePort    = "port"  // server -> a tile with published ports
	EdgeEntry   = "entry" // entry card -> proxy, plain, not in the legend
)

// Card sizes and gaps in world pixels, v0's geometry (graph-ref §6).
const (
	CardW = 220
	CardH = 124 // border 2 + p-3.5 28 + head 54.5 (name, image, one chip row) + footer 23 with its 16px fail/stop/note line above it, which must clear the chip row; was 104 before UI 10
	VolH  = 96  // a detached volume card: wrapped name, state, cap, last backup
	SubH  = 30  // the room each sub-tile strip takes when placing (never drawn height)
	Grid  = 22
	GapX  = 40 // clear space a placement keeps around a card
	GapY  = 30

	colSystemX = -280
	colEntryX  = colSystemX - 280 // the entry cards, left of the system column
	colGap     = 360
	rowStart   = 80
	rowGap     = CardH + 36 // a row pitch that clears a card and GapY, 140 at the old 104 height
	localGap   = CardW + 80 // column pitch inside a cluster
	wallGap    = 60         // the divider stands this far right of the system column
)

type View struct {
	Scope   canvas.Scope
	Nodes   []Node
	Edges   []Edge
	Notes   []store.Annotation
	Walled  bool   // system and workload cards both drawn: a divider between them
	Divider int    // world x of that divider (0 is a real place)
	Compare []Rung // stack and env canvas: the env-compare pill, ladder order
}

type Node struct {
	ID     string // org:<id> stack:<id> env:<id> connector:<id> vars; env: tile id (a slice's too), instance tile id (a ghost when in another env), volume id, proxy, internet
	Kind   string
	Name   string
	Slug   string // drill-down and drawer address
	Detail string
	Status string // worst-of word; "" before the status pass
	X, Y   int
	W, H   int
	Saved  bool   // the position is a row, not arranged
	System bool   // behind the divider
	Static bool   // not draggable (a sync preview card)
	Sync   string // env sync tag: new | edited | removed; "" = none
	Color  string
	Deck   int // 0-2 layers behind a drill-down card
	Subs   []Sub
	// Ports are a tile's published ports in declared order; Chip and Aside
	// are the server card's chip and the faint text after it.
	Ports       []Port
	Chip, Aside string
	// Via is the entry a tile's address comes in through ("Cloudflare"); "" = none.
	Via string

	// Tile facts (session C's footers and chips).
	Replicas       int
	Running        int
	Domains        []string
	Volumes        []string
	Host           bool // privileged or devices
	LastRun        *store.Run
	NextRun        *time.Time // unpaused cron only
	NewVersion     bool       // image watch saw a newer digest
	RestartPending bool       // a saved change waits for the next restart
	ExtUpdates     int        // operated postgres: packages with an update; 0 = none
	Held           int        // addresses of the tile the proxy holds closed
	Waiting        string     // the param a parked job waits for
	Under          string     // building/queued over a running tile: the word beneath, "running"
	Job            string     // the kind of that live job ("deploy", "start", "stop"): the card names it
	Since          time.Time  // that job's start (queued: its creation); zero = no such job
	Phase          string     // the live job's step, "" = the word alone
	Fail           string     // the failed deploy's error, whole; "" = none
	FailJob        string     // stack card: the failed push's job; "" = none
	// Stack card: the work in progress under its name, "" = none. NoteAt
	// follows the text (a start time); NoteJob is the job whose log it links
	// to, NoteSet where to set a value; one of them is set with a note.
	Note, NoteJob, NoteSet string
	NoteAt                 time.Time
	Stop, StopJob          string // a tile the failed promote never reached: the tile it stopped at, and that job
	Wait                   int    // env card: the release the rung below runs and this one does not; 0 = none
	// Vars card counts; never a value.
	Params, Secrets int
	Consumers       int // slice: the tiles that ref it, name it in slice_access or hold a cred on it

	// Volume card facts.
	NoBackup   bool       // live volume with no schedule
	CapMB      int64      // size cap in MB; 0 = uncapped
	LastBackup *time.Time // newest finished backup; nil = none
	Orphan     bool       // removed by a stack file or a move: drawn faded
}

// note puts the stack's build in flight, or else the value a parked job
// waits for, on its card.
func (f *Flow) note(ctx context.Context, n *Node, stackID string) {
	if f.Building != nil {
		if id, sha, at, queued, ok := f.Building(ctx, stackID); ok {
			n.NoteJob, n.NoteAt = id, at
			at := ""
			if sha != "" {
				at = " at " + sha
			}
			n.Note = "Building" + at + ", started "
			if queued {
				n.Note = "Waiting to build" + at + ", queued "
			}
			return
		}
	}
	if f.Parked != nil {
		if param, href, ok := f.Parked(ctx, stackID, ""); ok {
			n.Note, n.NoteSet = "Waiting for "+errs.AskShown(param), href
		}
	}
}

// Sub is a sub-tile (an attached volume, a replica); Detail is the strip's
// right-hand word.
type Sub struct {
	ID, Kind, Name, Status, Detail string
	NoBackup                       bool // a volume with no schedule
}

// Port is a published host port ("53/udp") and the container port it maps to.
type Port struct {
	Name string
	To   int
}

// PortsText is the ports as the tile card's chip row says them: all joined
// when at most two and short, else the first and "+N". Title is the full list.
func (n Node) PortsText() (text, title string) {
	var names, full []string
	for _, p := range n.Ports {
		names = append(names, p.Name)
		full = append(full, p.Name+" -> "+strconv.Itoa(p.To))
	}
	text = strings.Join(names, ", ")
	if len(names) > 1 && (len(names) > 2 || len(text) > 14) {
		text = names[0] + " +" + strconv.Itoa(len(names)-1)
	}
	return text, strings.Join(full, ", ")
}

type Edge struct{ Kind, From, To string }

// Stopped is an env's failed promote: where it stopped and which tiles it
// never reached. Tile "" = it failed before any tile ran.
type Stopped struct {
	JobID   string
	Release int
	Tile    string
	Pending []string
	Error   string
	At      time.Time // when the promote failed
}

// Rung is one env of the ladder: the release it runs, and whether one waits
// for it (the rung below runs a newer one, or a release cut for its line).
type Rung struct {
	EnvID, Name, Slug, Color string
	Release                  int // 0 = none yet
	Behind                   bool
	Waiting                  int // Behind: the newest release waiting to be promoted here
}

// Show is what the server draws; the look toggles are the element's.
// Operated draws the ghost card of an operated tile in another env that a
// slice here is cut from (off by default).
type Show struct{ System, Refs, Startup, Traffic, Operated bool }

// All draws everything.
var All = Show{
	System:   true,
	Refs:     true,
	Startup:  true,
	Traffic:  true,
	Operated: true,
}

// In is one build: status=false skips every Docker read (positions and the
// SSE node-set check need structure only). Traffic is the env's last
// sample, fetched by the orchestrator (flow/traffic is not ours to call).
type In struct {
	Show    Show
	Status  bool
	Traffic []ltraffic.Edge
	// Outbound is the env's tiles that ever reached the internet; their box
	// and line stay, whether or not traffic flows now.
	Outbound []store.TileOutbound
	Sync     map[string]string // env canvas: tile slug -> new | edited | removed; nil = no overlay
	New      []store.Tile      // env canvas: the rows a sync would create, drawn as ghosts
}

// Build is the canvas at s.
func (f *Flow) Build(ctx context.Context, s canvas.Scope, in In) (View, error) {
	v := View{Scope: s}
	var err error
	switch s.Kind {
	case canvas.Home:
		err = f.home(ctx, &v, s.ID, in)
	case canvas.Org:
		err = f.org(ctx, &v, s.ID, in)
	case canvas.Stack:
		err = f.stack(ctx, &v, s.ID, in)
	case canvas.Env:
		err = f.env(ctx, &v, s.ID, in)
	default:
		err = fmt.Errorf("graph: unknown canvas %q", s.Kind)
	}
	if err != nil {
		return v, err
	}
	// Arranged before the toggles filter, so turning one off never moves
	// a card (v0), and Place saves the points a filtered canvas drew.
	saved, err := f.Canvas.Positions(ctx, s)
	if err != nil {
		return v, err
	}
	arrange(&v, saved)
	filter(&v, in.Show)
	wall(&v)
	v.Notes, err = f.Canvas.Annotations(ctx, s)
	return v, err
}

// wall stands the divider right of the system column when both sides
// have cards; it follows the system cards, never the workloads (v0).
func wall(v *View) {
	system, work := false, false
	right := 0
	for _, n := range v.Nodes {
		switch {
		case !n.System:
			work = true
		case !system || n.X+n.W > right:
			right = n.X + n.W
			system = true
		}
	}
	v.Walled = system && work
	if v.Walled {
		v.Divider = right + wallGap
	}
}

func card(id, kind, name string) Node {
	return Node{
		ID:   id,
		Kind: kind,
		Name: name,
		W:    CardW,
		H:    CardH,
	}
}

// deck is the layers drawn behind a drill-down card: one per child, two at
// most (v0's deckLayers).
func deck(children int) int { return max(0, min(children, 2)) }

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// ---- home, org, stack ------------------------------------------------------

func (f *Flow) home(ctx context.Context, v *View, userID string, in In) error {
	orgs, err := f.Orgs.ListForUser(ctx, userID)
	if err != nil {
		return err
	}
	for _, og := range orgs {
		sts, err := f.Stacks.List(ctx, og.ID)
		if err != nil {
			return err
		}
		ms, err := f.Orgs.Members(ctx, og.ID)
		if err != nil {
			return err
		}
		n := card("org:"+og.ID, KindOrg, og.Name)
		n.Slug, n.Deck = og.Slug, deck(len(sts))
		n.Detail = plural(len(sts), "stack") + " · " + plural(len(ms), "member") // v0's org card line
		if og.SetupDoneAt == nil {
			n.Detail = "Setup unfinished" // it answers nothing but its wizard (v0 orgDetail)
		}
		if in.Status {
			for _, st := range sts {
				ts, err := f.Tiles.ListByStack(ctx, st.ID)
				if err != nil {
					return err
				}
				if n.Status, err = f.worstOf(ctx, n.Status, ts); err != nil {
					return err
				}
			}
		}
		v.Nodes = append(v.Nodes, n)
	}
	f.installs(ctx, v, canvas.Scope{Kind: canvas.Home, ID: userID}, in.Status)
	return nil
}

// installs draws the installed connectors of the level as cards, no lines.
func (f *Flow) installs(ctx context.Context, v *View, s canvas.Scope, status bool) {
	if f.Installs == nil {
		return
	}
	for _, i := range f.Installs(ctx, s, status) {
		n := card("xinstall:"+i.ID, KindInstall, i.Label)
		n.Detail = i.Detail
		if i.Open {
			n.Slug = i.ID
		}
		if status {
			n.Status = i.Status
		}
		v.Nodes = append(v.Nodes, n)
	}
}

func (f *Flow) org(ctx context.Context, v *View, orgID string, in In) error {
	sts, err := f.Stacks.List(ctx, orgID)
	if err != nil {
		return err
	}
	cs, err := f.Conns.List(ctx, orgID)
	if err != nil {
		return err
	}
	for _, c := range cs {
		n := card("connector:"+c.ID, KindConnector, c.Name)
		n.Slug, n.Detail = c.ID, c.Host
		if c.Shared {
			n.Detail += " · shared"
		}
		v.Nodes = append(v.Nodes, n)
	}
	f.installs(ctx, v, canvas.Scope{Kind: canvas.Org, ID: orgID}, in.Status)
	live, err := f.Conns.ListConnected(ctx, orgID)
	if err != nil {
		return err
	}
	og, err := f.Orgs.Get(ctx, orgID)
	if err != nil {
		return err
	}
	ss, err := f.orgScopes(ctx, orgID)
	if err != nil {
		return err
	}
	vars, err := f.vars(ctx, ss...)
	if err != nil {
		return err
	}
	v.Nodes = append(v.Nodes, vars...)
	proxied := false
	inOrg := map[string]bool{}
	for _, st := range sts {
		inOrg[st.ID] = true
	}
	used := map[[2]string]bool{} // stack pairs already joined by a reference
	for _, st := range sts {
		es, err := f.Envs.List(ctx, st.ID)
		if err != nil {
			return err
		}
		ts, err := f.Tiles.ListByStack(ctx, st.ID)
		if err != nil {
			return err
		}
		// One reference per stack pair: a slice here is cut from an operated
		// tile of another stack.
		for _, t := range ts {
			if t.Kind != tile.Slice {
				continue
			}
			it, ok, err := f.sliceTarget(ctx, t)
			if err != nil {
				return err
			}
			if pair := [2]string{st.ID, it.StackID}; ok && it.StackID != st.ID && inOrg[it.StackID] && !used[pair] {
				used[pair] = true
				v.Edges = append(v.Edges, Edge{EdgeRef, "stack:" + st.ID, "stack:" + it.StackID})
			}
		}
		n := card("stack:"+st.ID, KindStack, st.Name)
		n.Slug, n.Detail, n.Deck = st.Slug, plural(len(es), "environment"), deck(len(es))
		if in.Status {
			if n.Status, err = f.worstOf(ctx, "", ts); err != nil {
				return err
			}
			if f.PushFail != nil {
				if id, msg, ok := f.PushFail(ctx, st.ID); ok {
					// a worse roll-up (crashed, building, offline...) keeps its word
					if rank[n.Status] < rank["failed"] {
						n.Status, n.Fail, n.FailJob = "pushfailed", msg, id
					}
				}
			}
		}
		if in.Status {
			f.note(ctx, &n, st.ID)
		}
		if n.Domains, err = f.hosts(ctx, ts); err != nil {
			return err
		}
		if len(n.Domains) > 0 {
			v.Edges = append(v.Edges, Edge{EdgeIngress, KindProxy, n.ID})
			proxied = true
		}
		v.Nodes = append(v.Nodes, n)
		// One source line per connector the stack reads: its stack file or a
		// tile's build repo, usually the same repo.
		for _, c := range cs {
			if buildsVia(ts, live, og, st, c.ID) {
				v.Edges = append(v.Edges, Edge{EdgeSource, "connector:" + c.ID, n.ID})
			}
		}
		for _, c := range vars {
			if reads(ts, params.KindOrgParam, c.Name) {
				v.Edges = append(v.Edges, Edge{EdgeShared, c.ID, n.ID})
			}
		}
	}
	if proxied {
		v.Nodes = append(v.Nodes, proxyCard())
	}
	return nil
}

func (f *Flow) stack(ctx context.Context, v *View, stackID string, in In) error {
	es, rs, err := f.ladder(ctx, stackID)
	if err != nil {
		return err
	}
	v.Compare = rs
	proxied := false
	for i, e := range es {
		ts, err := f.Tiles.List(ctx, e.ID)
		if err != nil {
			return err
		}
		n := card("env:"+e.ID, KindEnv, e.Name)
		n.Slug = e.Slug
		n.Color = rs[i].Color
		n.Detail = plural(len(ts), "tile") // v0's env card line
		n.Deck = deck(len(ts))
		n.Wait = rs[i].Waiting
		if in.Status {
			if n.Status, err = f.worstOf(ctx, "", ts); err != nil {
				return err
			}
		}
		if n.Domains, err = f.hosts(ctx, ts); err != nil {
			return err
		}
		if len(n.Domains) > 0 {
			v.Edges = append(v.Edges, Edge{EdgeIngress, KindProxy, n.ID})
			proxied = true
		}
		v.Nodes = append(v.Nodes, n)
	}
	if proxied {
		v.Nodes = append(v.Nodes, proxyCard())
	}
	return nil
}

// ladder is a stack's envs, the ladder first and the envs off it (PR envs,
// ...) after, and the env-compare pill's rung for each, in the same order.
// The stack and the env canvas both draw the pill (v0 envCompareWidget).
func (f *Flow) ladder(ctx context.Context, stackID string) ([]store.Environment, []Rung, error) {
	es, err := f.Envs.Ladder(ctx, stackID)
	if err != nil {
		return nil, nil, err
	}
	all, err := f.Envs.List(ctx, stackID)
	if err != nil {
		return nil, nil, err
	}
	rungs := len(es)
	es = append(es, rest(all, es)...)
	hues := environment.Hues(all)
	rs := make([]Rung, 0, len(es))
	prev := 0
	for i, e := range es {
		r := Rung{
			EnvID: e.ID,
			Name:  e.Name,
			Slug:  e.Slug,
			Color: hues[e.ID],
		}
		if e.ReleaseID != nil {
			rel, err := f.Releases.Get(ctx, *e.ReleaseID)
			if err != nil {
				return nil, nil, err
			}
			r.Release = rel.Number
		}
		// an env off the ladder (a PR env) is promoted to by nothing
		if i < rungs {
			r.Behind = i > 0 && prev > r.Release
			if r.Behind {
				r.Waiting = prev
			}
			// A release cut for this env's line that holds what it runs waits
			// here too, the bottom env and a one-env stack included.
			runs := ""
			if e.ReleaseID != nil {
				runs = *e.ReleaseID
			}
			head, err := f.Releases.Newest(ctx, stackID, runs, release.Lines(e)...)
			if err != nil {
				return nil, nil, err
			}
			if head != "" && head != runs {
				h, err := f.Releases.Get(ctx, head)
				if err != nil {
					return nil, nil, err
				}
				if h.Number > r.Waiting {
					r.Behind, r.Waiting = true, h.Number
				}
			}
			prev = r.Release
		}
		rs = append(rs, r)
	}
	return es, rs, nil
}

// Rungs is the stack's envs in ladder order with the release each runs and
// whether the rung below runs a newer one.
func (f *Flow) Rungs(ctx context.Context, stackID string) ([]Rung, error) {
	_, rs, err := f.ladder(ctx, stackID)
	return rs, err
}

// rest is the envs off the ladder (PR envs, ...), after it.
func rest(all, ladder []store.Environment) []store.Environment {
	on := map[string]bool{}
	for _, e := range ladder {
		on[e.ID] = true
	}
	var out []store.Environment
	for _, e := range all {
		if !on[e.ID] {
			out = append(out, e)
		}
	}
	return out
}

// vars is one card per collection: the distinct names across the scopes the
// level edits (the params grid's rows), sorted by collection.
func (f *Flow) vars(ctx context.Context, ss ...params.Scope) ([]Node, error) {
	names := map[string]map[string]bool{} // collection -> name -> secret
	var err error
	for _, s := range ss {
		ps, e := f.Params.List(ctx, s, true)
		err = errors.Join(err, e)
		for _, p := range ps {
			if names[p.Collection] == nil {
				names[p.Collection] = map[string]bool{}
			}
			names[p.Collection][p.Name] = names[p.Collection][p.Name] || p.Kind == params.Secret
		}
	}
	var out []Node
	for _, coll := range slices.Sorted(maps.Keys(names)) {
		n := card(KindVars+":"+coll, KindVars, coll)
		for _, secret := range names[coll] {
			if secret {
				n.Secrets++
			} else {
				n.Params++
			}
		}
		n.Detail = plural(n.Params+n.Secrets, "variable")
		if n.Secrets > 0 {
			n.Detail += " · " + plural(n.Secrets, "secret")
		}
		out = append(out, n)
	}
	return out, err
}

// orgScopes are the scopes the org's grid edits: its pr block and its tiers,
// or the org-wide block (all) while it has no tiers.
func (f *Flow) orgScopes(ctx context.Context, orgID string) ([]params.Scope, error) {
	ts, err := f.Tiers.List(ctx, orgID)
	ss := []params.Scope{{Kind: "org_pr", ID: orgID}}
	if len(ts) == 0 {
		return append(ss, params.Scope{Kind: "org", ID: orgID}), err
	}
	for _, t := range ts {
		ss = append(ss, params.Scope{Kind: "tier", ID: t.ID})
	}
	return ss, err
}

// envScope is where an env's own params sit (a PR env keeps its own copy).
func envScope(e store.Environment) params.Scope {
	return params.Scope{Kind: "env", ID: e.ID}
}

// buildsVia: the stack's own config repo or a tile of ts clones through
// connector id, resolved as a clone does (connector.ForStack, ForTile). No
// resolve, no line.
func buildsVia(ts []store.Tile, live []store.Connector, og store.Org, st store.Stack, id string) bool {
	if st.ConfigRepo != "" {
		if c, err := connector.ForStack(live, og, st); err == nil && c.ID == id {
			return true
		}
	}
	return slices.ContainsFunc(ts, func(t store.Tile) bool {
		if t.GitURL == "" {
			return false
		}
		c, err := connector.ForTile(live, og, st, t.GitURL)
		return err == nil && c.ID == id
	})
}

// reads: any tile of ts uses a ref of kind k into collection coll.
func reads(ts []store.Tile, k params.Kind, coll string) bool {
	for _, t := range ts {
		for _, r := range refs(t) {
			if r.Kind == k && r.Slug == coll {
				return true
			}
		}
	}
	return false
}

// readsParam is whether t reads the param "collection.name" (or
// "org.collection.name"): its own collection, or a ${{ params.* }} ref.
// ponytail: env values and command only; a param read from another field of
// the tile reads as unrelated.
func readsParam(t store.Tile, param string) bool {
	if strings.HasPrefix(param, t.Slug+".") {
		return true
	}
	for _, r := range refs(t) {
		if (r.Kind == params.KindParam && param == r.Slug+"."+r.Name) ||
			(r.Kind == params.KindOrgParam && param == "org."+r.Slug+"."+r.Name) {
			return true
		}
	}
	return false
}

// refs are every well-formed ${{ }} in a tile's env values and command.
func refs(t store.Tile) []params.Ref {
	var env map[string]string
	_ = json.Unmarshal([]byte(t.EnvJSON), &env)
	src := []string{t.Command}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		src = append(src, env[k])
	}
	var out []params.Ref
	for _, s := range src {
		for _, b := range params.Refs(s) {
			if r, err := params.Parse(b); err == nil {
				out = append(out, r)
			}
		}
	}
	return out
}

// ---- status ---------------------------------------------------------------

// rank orders the words for the worst-of roll-up (graph-ref §1): error >
// building/queued > unhealthy > the rest.
var rank = map[string]int{
	"error":     7,
	"building":  6,
	"removing":  6,
	"queued":    6,
	"waiting":   6,
	"unhealthy": 5,
	"offline":   5,
	"degraded":  4,
	"failed":    4,
	"starting":  3,
	"stopped":   3,
	"paused":    3,
	"running":   2,
	"done":      1,
	"none":      0,
	"":          -1,
}

func worse(a, b string) string {
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func (f *Flow) worstOf(ctx context.Context, w string, ts []store.Tile) (string, error) {
	for _, t := range ts {
		st, err := f.status(ctx, t)
		if err != nil {
			return w, err
		}
		w = worse(w, st.word)
	}
	return w, nil
}

type status struct {
	word     string
	state    tile.State
	lastRun  *store.Run
	waiting  string
	under    string
	job      string
	since    time.Time
	phase    string
	fail     string
	replicas []Sub
}

// status is one tile's word: a live job wins, then a failed one (LayerJob),
// then the containers. A cron or function has no standing container: its
// runs speak (RunWord).
func (f *Flow) status(ctx context.Context, t store.Tile) (status, error) {
	var s status
	j, hasJob, err := f.Jobs.LastShown(ctx, t.ID)
	if err != nil {
		return s, err
	}
	hasJob = hasJob && !parkedElsewhere(t, j)
	up := 0
	switch {
	case tile.RunToCompletion(t.Kind):
		rs, err := f.Runs.List(ctx, t.ID, 0)
		if err != nil {
			return s, err
		}
		if len(rs) > 0 {
			s.lastRun, up = &rs[0], 1
		}
		s.word = RunWord(rs)
	case t.Kind == tile.Slice && f.Slice != nil:
		// no container of its own: its instance's word once provisioned
		switch s.word, err = f.Slice(ctx, t); {
		case errors.Is(err, errs.ErrBusy): // its instance's node is offline
			s.word = "offline"
		case err != nil:
			return s, err
		}
		if s.word == "running" || s.word == "starting" { // a running instance serves it: a failed seed is not a crash
			up = 1
		}
	default:
		s.state, err = f.Tiles.State(ctx, t)
		switch {
		case errors.Is(err, errs.ErrBusy):
			// its node is offline (or not connected): the card says so and
			// the canvas still draws; the page's banner names the node
			s.state.Word = "offline"
		case err != nil:
			return s, err
		}
		s.word = s.state.Word
		if t.Kind == tile.Operated && f.Word != nil {
			if s.word, err = f.Word(ctx, t, s.state); err != nil {
				return s, err
			}
		}
		// v0 deals replicas 2 to 4 under the card (the card is replica 1).
		// Mid-deploy extras are the outgoing and incoming containers, not
		// replicas: they are dealt too, with their generation as the name.
		cs, tags := Generations(s.state.Replicas, t.Replicas, j, hasJob)
		n := 0 // real replicas seen
		for i, c := range cs {
			if c.State == "running" {
				up++
			}
			if tag := tagAt(tags, i); tag != "" {
				s.replicas = append(s.replicas, Sub{ID: fmt.Sprintf("replica:%s:%s", t.ID, c.ID), Kind: KindReplica, Name: tag, Status: tagState(tag, c.State)})
				continue
			}
			if n++; n == 1 || n >= 5 {
				continue
			}
			s.replicas = append(s.replicas, Sub{
				ID:     fmt.Sprintf("replica:%s:%d", t.ID, n),
				Kind:   KindReplica,
				Name:   fmt.Sprintf("replica %d", n),
				Status: c.State,
			})
		}
	}
	hasJob = hasJob && !onlyLocks(j, t.ID)
	if hasJob {
		if j.State == job.Waiting && j.WaitingParam != nil {
			s.waiting = *j.WaitingParam
		}
		if t.Kind == tile.Slice && s.word == "none" && j.State == job.Failed && rollout[j.Kind] {
			// a refused or failed provision of a slice that never was: no
			// instance to have crashed
			s.word = "failed"
			return s, nil
		}
		under := s.word
		s.word = LayerJob(under, up, tile.RunToCompletion(t.Kind), j)
		// only an imported engine's slice says these, and they say more than
		// its failed job: a slice has no container that could have crashed
		if t.Kind == tile.Slice && j.State == job.Failed && (under == "removing" || under == "starting") {
			s.word = under
		}
		if s.word == "building" || s.word == "queued" {
			s.under, s.since, s.job = under, j.CreatedAt, j.Kind
			if j.StartedAt != nil && s.word == "building" {
				s.since = *j.StartedAt
			}
			if f.Phase != nil {
				s.phase = f.Phase(ctx, j, t.Slug)
			}
		}
		if j.State == job.Failed && rollout[j.Kind] {
			s.fail = j.Error
			if s.word == "error" && under == "none" { // never ran: nothing crashed
				s.word = "failed"
			}
		}
	}
	// a first promote parked on a value has made no job of this tile yet
	if s.word == "none" && f.Parked != nil && !tile.RunToCompletion(t.Kind) {
		// only a tile that reads the value waits; the rest keep their word
		if param, _, ok := f.Parked(ctx, t.StackID, t.EnvironmentID); ok && readsParam(t, param) {
			s.word, s.waiting = "waiting", param
		}
	}
	// a backup holds it paused: say whose, and for how long
	if s.word == "paused" && f.PausedFor != nil {
		if vol, since, ok := f.PausedFor(ctx, t); ok {
			s.phase, s.since = "Paused for backup of "+vol, since
		}
	}
	return s, nil
}

// parkedElsewhere: the job waits on a value this tile does not read (an
// env-wide promote parked on another tile's param), so it says nothing of
// this tile. A host-access approval is the tile's own.
func parkedElsewhere(t store.Tile, j store.Job) bool {
	if j.State != job.Waiting || j.WaitingParam == nil {
		return false
	}
	_, approval := hostgrant.Parse(*j.WaitingParam)
	return !approval && !readsParam(t, *j.WaitingParam)
}

// tagState is a generation's dot word: the outgoing one is neutral whatever
// it is doing, the incoming one shows its container's state.
func tagState(tag, state string) string {
	if tag == "old" {
		return tag
	}
	return state
}

func tagAt(tags []string, i int) string {
	if i < len(tags) {
		return tags[i]
	}
	return ""
}

// RunWord is a cron's or function's word from its runs, newest first: the
// newest run's state while it is live, done after a success, none before
// the first. A failure is degraded; three in a row are error. A cancelled
// run is someone pressing stop: it neither breaks nor extends a streak.
func RunWord(rs []store.Run) string {
	failed := 0
	for _, r := range rs {
		switch r.Status {
		case lrun.Cancelled:
			continue
		case lrun.Failed:
			if failed++; failed == 3 {
				return "error"
			}
			continue
		}
		if failed > 0 {
			return "degraded"
		}
		if r.Status == lrun.OK {
			return "done"
		}
		return r.Status // queued, running
	}
	if failed > 0 {
		return "degraded"
	}
	return "none"
}

// LayerJob puts the tile's last job over its word; up is how many replicas
// run (for a run kind, 1 once it has run: an older build is in place). A
// live job wins. A failed one is error only when nothing runs; over a tile
// still up, a failed rollout is degraded (the old version serves) and any
// other kind leaves the word alone. A run kind's run jobs speak through
// RunWord, not here.
func LayerJob(word string, up int, runKind bool, j store.Job) string {
	if runKind && j.Kind == "run" { // service's kindRun
		return word
	}
	switch j.State {
	case job.Queued:
		return "queued"
	case job.Running:
		if j.Kind == "delete" {
			return "removing"
		}
		return "building"
	case job.Waiting:
		return "waiting"
	case job.Failed:
		switch {
		case up == 0:
			return "error"
		case rollout[j.Kind]:
			return worse(word, "degraded")
		}
	}
	return word
}

// onlyLocks says delete job j removes another tile and only holds this one:
// dropping a slice locks its instance for the backup before it.
func onlyLocks(j store.Job, tileID string) bool {
	return j.Kind == "delete" && !strings.Contains(j.Payload, tileID)
}

// Generations tells which containers of a tile are the outgoing and the
// incoming generation while a deploy of it runs and it holds more containers
// than it wants (the overlap, where both share labels). It returns the
// containers oldest first and a tag each: "old" for the oldest extras,
// "new" for the newest extras, "" for a real replica. No running job that
// replaces containers (a queued one has not started) or no extras: the containers as they came, no tags.
// ponytail: tells generations by creation time only; a deploy that
// replaces replicas one by one reads the same as an overlap.
func Generations(cs []docker.Container, want int, j store.Job, hasJob bool) ([]docker.Container, []string) {
	extra := len(cs) - max(want, 1)
	if !hasJob || !replaces[j.Kind] || j.State != job.Running || extra <= 0 {
		return cs, nil
	}
	cs = slices.Clone(cs)
	slices.SortStableFunc(cs, func(a, b docker.Container) int { return cmp.Compare(a.Created, b.Created) })
	tags := make([]string, len(cs))
	for i := range cs {
		switch {
		case i < extra:
			tags[i] = "old"
		case i >= len(cs)-extra:
			tags[i] = "new"
		}
	}
	return cs, tags
}

// rollout are the job kinds whose failure says the tile is unwell (service's
// kindDeploy, kindStart, kindRestart, and kindSeed, a dump that did not
// load). A backup or an image watch failing says nothing of the tile's
// health; a promote, env sync or PR job locks every tile of the env, so its
// failure would paint the neighbours too.
var rollout = map[string]bool{"deploy": true, "start": true, "restart": true, "seed": true}

// replaces are the job kinds that start new containers beside the old ones: a
// rollout, and the promote, env sync and PR jobs, which deploy every tile of
// the env (they lock them all, so the tile finds them as its last job).
var replaces = map[string]bool{"deploy": true, "start": true, "restart": true, "seed": true, "promote": true, "env-sync": true, "pr": true}

// ---- env -------------------------------------------------------------------

func (f *Flow) env(ctx context.Context, v *View, envID string, in In) error {
	e, err := f.Envs.Get(ctx, envID)
	if err != nil {
		return err
	}
	if _, v.Compare, err = f.ladder(ctx, e.StackID); err != nil {
		return err
	}
	ts, err := f.Tiles.List(ctx, envID)
	if err != nil {
		return err
	}
	bySlug, byID := map[string]store.Tile{}, map[string]store.Tile{}
	for _, t := range ts {
		bySlug[t.Slug], byID[t.ID] = t, t
	}
	vars, err := f.vars(ctx, envScope(e))
	if err != nil {
		return err
	}
	v.Nodes = append(v.Nodes, vars...)
	vs, err := f.Volumes.List(ctx, volume.Scope{Kind: "env", ID: envID})
	if err != nil {
		return err
	}
	vols := map[string]string{}
	for _, vol := range vs {
		vols[vol.Slug] = vol.ID
	}
	var noBackup map[string]bool // nil = unknown, reads as "has one"
	if f.NoBackup != nil {
		noBackup = f.NoBackup(ctx, vs)
	}

	mounted := map[string]bool{}
	proxied := false
	var ported []string
	for _, t := range ts {
		n, err := f.tileCard(ctx, t, vols, in.Status)
		if err != nil {
			return err
		}
		if len(n.Ports) > 0 {
			ported = append(ported, n.ID)
		}
		n.Sync = in.Sync[t.Slug]
		for _, sl := range n.Volumes {
			mounted[sl] = true
		}
		if len(n.Domains) > 0 {
			proxied = true
			v.Edges = append(v.Edges, Edge{EdgeIngress, KindProxy, n.ID})
		}
		v.Nodes = append(v.Nodes, n)
	}
	if in.Status && f.Stop != nil {
		if st, ok := f.Stop(ctx, envID); ok {
			f.stopped(v, st)
		}
	}
	// Sync ghosts: tiles the target lacks, drawn like unsaved cards. No edges.
	for _, t := range in.New {
		n, err := f.tileCard(ctx, t, vols, false)
		if err != nil {
			return err
		}
		n.ID, n.Static, n.Sync = "sync:"+t.Slug, true, "new"
		v.Nodes = append(v.Nodes, n)
	}

	// Refs (a slice's consumers too: a slice_access entry or a cred is a
	// ref), then startup edges where no ref already joins the pair.
	joined := map[[2]string]bool{}
	ref := func(from, to string) {
		if from != to && !joined[[2]string{from, to}] {
			v.Edges = append(v.Edges, Edge{EdgeRef, from, to})
			joined[[2]string{from, to}] = true
		}
	}
	for _, t := range ts {
		id := t.ID
		for _, r := range refs(t) {
			if r.Kind != params.KindTile {
				continue
			}
			if to, ok := bySlug[r.Slug]; ok {
				ref(id, to.ID)
			}
		}
		for _, a := range t.SliceAccess {
			if to, ok := bySlug[a.From]; ok && to.Kind == tile.Slice {
				ref(id, to.ID)
			}
		}
		bound, err := f.Operated.Bound(ctx, id)
		if err != nil {
			return err
		}
		for _, sliceID := range slices.Sorted(maps.Keys(bound)) {
			if _, ok := byID[sliceID]; ok {
				ref(id, sliceID)
			}
		}
		for _, c := range vars {
			if c.Name == t.Slug || reads([]store.Tile{t}, params.KindParam, c.Name) {
				v.Edges = append(v.Edges, Edge{EdgeShared, c.ID, id})
			}
		}
	}
	for i := range v.Nodes {
		// A sync ghost has no row to resolve a target from.
		if v.Nodes[i].Kind != KindSlice || v.Nodes[i].Sync == "new" {
			continue
		}
		if err := f.sliceCard(ctx, v, i, byID[v.Nodes[i].ID]); err != nil {
			return err
		}
	}
	for _, t := range ts {
		for _, l := range tile.Lines(t.DependsOn) {
			dep, _, err := tile.ParseDep(l)
			to, ok := bySlug[dep]
			if err != nil || !ok {
				continue
			}
			a, b := t.ID, to.ID
			if !joined[[2]string{a, b}] && !joined[[2]string{b, a}] {
				v.Edges = append(v.Edges, Edge{EdgeStartup, a, b})
			}
		}
	}

	// Detached volumes: declared here, mounted by nothing.
	for _, vol := range vs {
		if vol.InstanceID != nil || mounted[vol.Slug] {
			continue
		}
		n := card(vol.ID, KindVolume, vol.Slug)
		n.Slug, n.H, n.Detail = vol.Slug, VolH, "detached"
		n.NoBackup = noBackup[vol.ID]
		if vol.MaxSizeMB != nil {
			n.CapMB = *vol.MaxSizeMB
		}
		if f.LastBackup != nil {
			if at, ok := f.LastBackup(ctx, vol.ID); ok {
				n.LastBackup = &at
			}
		}
		switch {
		case vol.OrphanedAt == nil:
		case volume.OldCopy(vol): // a move's old copy, held or released: not a removal
			n.Detail, n.Orphan = "Old copy from a move", true
		default:
			n.Detail, n.Orphan = "Removed on "+vol.OrphanedAt.Format("02-01"), true
		}
		if !n.Orphan {
			if f.Volumes.OnDisk(ctx, vol) {
				n.Detail += " · node disk"
			} else {
				n.Detail += " · Docker storage"
			}
		}
		v.Nodes = append(v.Nodes, n)
	}
	for i := range v.Nodes {
		for j, s := range v.Nodes[i].Subs {
			if s.Kind == KindVolume {
				v.Nodes[i].Subs[j].NoBackup = noBackup[s.ID]
			}
		}
	}

	// The system column: the proxy when anything is proxied, the internet
	// when a tile ever reached it. The line and the box stay; the markers
	// (rates, pulses) come from the live lanes only.
	egress := map[string]bool{}
	reach := func(id string) {
		if t, ok := byID[id]; ok && !egress[t.Slug] {
			egress[t.Slug] = true
			v.Edges = append(v.Edges, Edge{EdgeEgress, t.ID, KindInternet})
		}
	}
	for _, o := range in.Outbound {
		reach(o.TileID)
	}
	flowing := false
	for _, l := range in.Traffic {
		if l.To == ltraffic.Internet {
			reach(l.From)
			flowing = flowing || l.BPS > 0
		}
	}
	if proxied {
		v.Nodes = append(v.Nodes, proxyCard())
		f.entries(ctx, v, envID, in.Status)
	}
	if len(egress) > 0 {
		n := card(KindInternet, KindInternet, "Internet")
		n.Detail, n.System = "outbound", true
		if flowing {
			n.Status = "live" // its egress edge shows live rates, so the box says so
		}
		v.Nodes = append(v.Nodes, n)
	}
	if len(ported) > 0 && f.Server != nil {
		if sv, ok := f.Server(ctx, envID); ok {
			n := card(KindServer, KindServer, sv.Name)
			n.Detail, n.Chip, n.Aside, n.System = sv.Addr, sv.Chip, sv.Aside, true
			if in.Status {
				n.Status = sv.Status
			}
			v.Nodes = append(v.Nodes, n)
			for _, id := range ported {
				v.Edges = append(v.Edges, Edge{EdgePort, KindServer, id})
			}
		}
	}
	return nil
}

// stopped marks the tiles of a failed promote: the one it stopped at failed,
// the ones after it were never deployed. A tile with a live job of its own
// keeps that word. Only container words (unhealthy, offline, degraded) beat
// these: the job layer makes every locked tile error or failed on a failed
// first promote.
func (f *Flow) stopped(v *View, st Stopped) {
	for i := range v.Nodes {
		n := &v.Nodes[i]
		switch n.Status {
		case "building", "queued", "removing", "waiting":
			continue
		}
		switch {
		case st.Tile != "" && n.Slug == st.Tile && n.Kind != KindVolume:
			if n.Status == "unhealthy" || n.Status == "offline" {
				continue // a container word says more than failed
			}
			n.Status = "failed"
			if n.Fail == "" {
				n.Fail = st.Error
			}
		case slices.Contains(st.Pending, n.Slug) && n.Kind != KindVolume:
			switch n.Status {
			case "unhealthy", "offline", "degraded":
				continue // a worse container word stays; the job layer's error/failed does not
			}
			n.Status, n.Stop, n.StopJob = "notdeployed", st.Tile, st.JobID
		}
	}
}

// sliceCard fills slice card v.Nodes[i] (slice tile s): what it is and what
// it is cut from, its consumers (the ref edges into it), and a shared edge
// to its instance, that instance's own card in this env or a ghost of it.
// A slice that resolves nowhere draws no shared edge; its drawer says why.
func (f *Flow) sliceCard(ctx context.Context, v *View, i int, s store.Tile) error {
	n := &v.Nodes[i]
	for _, e := range v.Edges {
		if e.Kind == EdgeRef && e.To == n.ID {
			n.Consumers++
		}
	}
	it, ok, err := f.sliceTarget(ctx, s)
	if err != nil || !ok {
		n.Detail = "unresolved" // the drawer says why: no such tile, no env pair, or not allowed
		return err
	}
	m, err := f.Operated.GetByTile(ctx, it.ID)
	if err != nil {
		return err
	}
	noun := ""
	if f.Noun != nil {
		noun = f.Noun(ctx, m, s)
	}
	// the instance's slugs, only as far as they differ from the slice's own
	path := it.Slug
	if it.EnvironmentID != s.EnvironmentID {
		e, err := f.Envs.Get(ctx, it.EnvironmentID)
		if err != nil {
			return err
		}
		path = e.Slug + ":" + path
	}
	if it.StackID != s.StackID {
		st, err := f.Stacks.Get(ctx, it.StackID)
		if err != nil {
			return err
		}
		path = st.Slug + ":" + path
	}
	n.Detail = noun + " on " + path
	to := it.ID
	if it.EnvironmentID != s.EnvironmentID {
		to = ghost(v, it.ID, path, f.label(m))
		n = &v.Nodes[i] // ghost may have grown v.Nodes
	}
	v.Edges = append(v.Edges, Edge{EdgeShared, n.ID, to})
	return nil
}

func (f *Flow) label(m store.OperatedInstance) string {
	if f.Label == nil {
		return m.Engine
	}
	return f.Label(m)
}

// sliceTarget is slice tile s's instance tile: the one it is provisioned
// on, else the one a deploy would resolve now; false when it resolves
// nowhere.
func (f *Flow) sliceTarget(ctx context.Context, s store.Tile) (store.Tile, bool, error) {
	p, ok, err := f.Operated.ProvisionOf(ctx, s.ID)
	if err != nil {
		return store.Tile{}, false, err
	}
	if ok {
		m, err := f.Operated.Get(ctx, p.InstanceID)
		if err != nil {
			return store.Tile{}, false, err
		}
		it, err := f.Tiles.Get(ctx, m.TileID)
		return it, err == nil, err
	}
	if f.Target == nil {
		return store.Tile{}, false, nil
	}
	it, err := f.Target(ctx, s)
	_, conflict := errs.IsConflict(err)
	_, unset := errs.IsUnset(err)
	_, invalid := errs.IsInvalid(err)
	if conflict || unset || invalid {
		return store.Tile{}, false, nil
	}
	return it, err == nil, err
}

// entries draws the entry cards, a plain line each to the proxy, and the
// chip on each tile that has an address through one.
func (f *Flow) entries(ctx context.Context, v *View, envID string, status bool) {
	if f.Entries == nil {
		return
	}
	for _, e := range f.Entries(ctx, envID) {
		n := card(e.ID, KindEntry, e.Name)
		n.Detail, n.System = e.Detail, true
		if status {
			n.Status = e.Status
		}
		v.Nodes = append(v.Nodes, n)
		v.Edges = append(v.Edges, Edge{EdgeEntry, e.ID, KindProxy})
		for i := range v.Nodes {
			t := &v.Nodes[i]
			if t.Via == "" && slices.ContainsFunc(t.Domains, func(h string) bool { return slices.Contains(e.Hosts, h) }) {
				t.Via = e.Name
			}
		}
	}
}

// proxyCard is the system card in front of whatever has a domain, the
// same card on the org, stack and env canvas (v0 proxyNode).
func proxyCard() Node {
	n := card(KindProxy, KindProxy, "Proxy")
	n.Detail, n.System = "Caddy", true
	n.Status = "running" // ponytail: as v0; this page came through it, a live Caddy probe if that ever lies
	return n
}

// hosts is every domain the tiles answer on, in tile order.
func (f *Flow) hosts(ctx context.Context, ts []store.Tile) ([]string, error) {
	var out []string
	for _, t := range ts {
		ds, err := f.Domains.ListByTile(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			out = append(out, d.Host)
		}
	}
	return out, nil
}

// ghost adds a ref card once and returns its id.
func ghost(v *View, id, name, detail string) string {
	if slices.ContainsFunc(v.Nodes, func(n Node) bool { return n.ID == id }) {
		return id
	}
	n := card(id, KindRef, name)
	n.Detail = detail
	v.Nodes = append(v.Nodes, n)
	return id
}

// tileCard is one tile's card; vols are the env's volumes by slug, so a
// mount's sub-tile carries the volume id (a mount of an undeclared slug
// keeps "volume:<slug>").
func (f *Flow) tileCard(ctx context.Context, t store.Tile, vols map[string]string, withStatus bool) (Node, error) {
	n := card(t.ID, t.Kind, t.Name)
	n.Slug, n.Replicas = t.Slug, max(t.Replicas, 1)
	n.Host = t.Privileged || strings.TrimSpace(t.Devices) != ""
	n.RestartPending = f.RestartPending != nil && f.RestartPending(t.ID)
	if f.Held != nil {
		n.Held = f.Held(t.ID)
	}
	switch {
	case t.Kind == tile.Cron:
		n.Detail = t.Schedule
	case t.Kind == tile.Function && t.Trigger == "on_deploy":
		n.Detail = "on deploy"
	case t.Kind == tile.Function:
		n.Detail = "manual"
	case t.Kind == tile.Operated:
		if in, err := f.Operated.GetByTile(ctx, t.ID); err == nil {
			n.Detail = f.label(in)
			if f.ExtUpdates != nil {
				n.ExtUpdates = f.ExtUpdates(ctx, in)
			}
		}
	case t.GitURL != "":
		n.Detail = strings.TrimSuffix(t.GitURL[strings.LastIndex(t.GitURL, "/")+1:], ".git")
	default:
		n.Detail = t.ImageRef
	}
	ds, err := f.Domains.ListByTile(ctx, t.ID)
	if err != nil {
		return n, err
	}
	for _, d := range ds {
		n.Domains = append(n.Domains, d.Host)
	}
	for _, l := range tile.Lines(t.Volumes) {
		m, err := tile.ParseMount(strings.TrimSpace(l))
		if err == nil && m.Kind == tile.MountShare {
			n.Subs = append(n.Subs, Sub{ID: t.ID + ":share:" + m.Share + ":" + m.Path, Kind: KindShare, Name: strings.TrimSuffix(m.Share+"/"+m.Sub, "/"), Detail: m.Path})
		}
		if err != nil || m.Kind != tile.MountVolume {
			continue // host: and share: lines are no env volume
		}
		sl, path := m.Volume, m.Path
		n.Volumes = append(n.Volumes, sl)
		id, ok := vols[sl]
		if !ok {
			id = "volume:" + sl
		}
		n.Subs = append(n.Subs, Sub{
			ID:     id,
			Kind:   KindVolume,
			Name:   sl,
			Detail: path,
		})
	}
	for _, l := range tile.Lines(t.PublishedPorts) {
		if h, cont, proto, err := tile.ParsePort(strings.TrimSpace(l)); err == nil {
			n.Ports = append(n.Ports, Port{strconv.Itoa(h) + "/" + proto, cont})
		}
	}
	if t.Kind == tile.Operated {
		if in, err := f.Operated.GetByTile(ctx, t.ID); err == nil {
			vs, err := f.Volumes.List(ctx, volume.Scope{Kind: "env", ID: t.EnvironmentID})
			if err != nil {
				return n, err
			}
			for _, vol := range vs {
				if vol.InstanceID != nil && *vol.InstanceID == in.ID {
					n.Subs = append(n.Subs, Sub{ID: vol.ID, Kind: KindVolume, Name: vol.Slug})
				}
			}
		}
	}
	if withStatus {
		st, err := f.status(ctx, t)
		if err != nil {
			return n, err
		}
		n.Status, n.LastRun, n.Waiting = st.word, st.lastRun, errs.AskShown(st.waiting)
		n.Under, n.Since, n.Phase, n.Fail, n.Job = st.under, st.since, st.phase, st.fail, st.job
		n.Running = 0
		for _, c := range st.state.Replicas {
			if c.State == "running" {
				n.Running++
			}
		}
		n.Subs = append(n.Subs, st.replicas...)
		if t.Kind == tile.Cron && !t.Paused {
			if at, err := lrun.Next(t.Schedule, time.Now()); err == nil {
				n.NextRun = &at
			}
		}
		if t.ImageRef != "" {
			i, err := f.Images.GetByRef(ctx, t.ImageRef)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return n, err
			}
			if tile.Pulls(t) {
				e, err := f.Envs.Get(ctx, t.EnvironmentID)
				if err != nil {
					return n, err
				}
				if i.Digest, err = f.Releases.Digest(ctx, e.ReleaseID, t.Slug); err != nil {
					return n, err
				}
			}
			n.NewVersion = i.Newer()
		}
	}
	return n, nil
}

// filter drops what the query params turned off.
func filter(v *View, s Show) {
	drop := map[string]bool{}
	if !s.System {
		for _, n := range v.Nodes {
			if n.System {
				drop[n.ID] = true
			}
		}
	}
	if !s.Operated {
		for _, n := range v.Nodes {
			if n.Kind == KindRef {
				drop[n.ID] = true
			}
		}
	}
	nodes := v.Nodes[:0]
	for _, n := range v.Nodes {
		if !drop[n.ID] {
			nodes = append(nodes, n)
		}
	}
	v.Nodes = nodes
	edges := v.Edges[:0]
	for _, e := range v.Edges {
		off := drop[e.From] || drop[e.To] || (!s.Refs && e.Kind == EdgeRef) ||
			(!s.Startup && e.Kind == EdgeStartup)
		if !off {
			edges = append(edges, e)
		}
	}
	v.Edges = edges
}

// Place saves one card's drop. The first drop on a canvas with unsaved
// cards saves every card where it stands, or the arranged neighbours would
// all jump next to the one that moved (graph-ref §6). A note moves its row.
func (f *Flow) Place(ctx context.Context, s canvas.Scope, in In, nodeID string, p canvas.Point) error {
	if id, ok := strings.CutPrefix(nodeID, "note:"); ok {
		return f.Canvas.Move(ctx, s, id, p)
	}
	in.Status = false
	v, err := f.Build(ctx, s, in)
	if err != nil {
		return err
	}
	var target *Node
	for i := range v.Nodes {
		if v.Nodes[i].ID == nodeID {
			target = &v.Nodes[i]
		}
	}
	if target == nil {
		return errs.ErrNotFound
	}
	if target.Static {
		return errs.Invalidf("node_id", "this card does not move")
	}
	for _, n := range v.Nodes {
		if !n.Saved && n.ID != nodeID {
			if err := f.Canvas.Save(ctx, s, n.ID, canvas.Point{X: n.X, Y: n.Y}); err != nil {
				return err
			}
		}
	}
	return f.Canvas.Save(ctx, s, nodeID, p)
}
