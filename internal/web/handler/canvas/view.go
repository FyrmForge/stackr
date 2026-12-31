package canvas

import (
	"slices"
	"strconv"
	"strings"

	"github.com/a-h/templ"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/access"
	ui "github.com/FyrmForge/stackr/internal/ui/graph"
	"github.com/FyrmForge/stackr/internal/ui/graph/cards"
)

// drawerPath is where a card's drawer lives, relative to the canvas it
// sits on (see drawer.go); "" = none here (the env kinds bring their own).
func drawerPath(n service.GraphNode) string {
	switch n.Kind {
	case "org", "stack", "env":
		return "/" + n.Slug + "/-/drawer"
	case "connector":
		return "/-/connectors/" + n.Slug
	case "vars":
		return "/-/vars"
	case "xinstall": // no slug = the viewer may see the card and not open it
		if n.Slug != "" {
			return "/-/xconnectors/" + n.Slug
		}
	}
	return ""
}

// mapView is the service's view as the templ reads it: links, drawer
// routes and the stream URL added.
func mapView(gv service.GraphView, l level, sh service.GraphShow, focus string, g service.HostGrant) ui.View {
	v := ui.View{
		Base:    l.base,
		Toggles: l.scope.Kind == service.CanvasEnv,
		Focus:   focus,
		Walled:  gv.Walled,
		Divider: gv.Divider,
		Show: ui.Show{
			System:   sh.System,
			Refs:     sh.Refs,
			Startup:  sh.Startup,
			Traffic:  sh.Traffic,
			Operated: sh.Operated,
		},
	}
	v.Query = v.Show.Query()
	for _, n := range gv.Nodes {
		if n.Kind == "xinstall" && l.scope.Kind == service.CanvasOrg && !l.installs {
			continue
		}
		u := ui.Node{
			ID:     n.ID,
			Kind:   n.Kind,
			Name:   n.Name,
			Slug:   n.Slug,
			Detail: n.Detail,
			Status: n.Status,
			Fail:   n.Fail,
			Wait:   n.Wait,
			X:      n.X,
			Y:      n.Y,
			W:      n.W,
			H:      n.H,
			System: n.System,
			Static: n.Static,
			Color:  n.Color,
			Deck:   n.Deck,

			Pending: n.RestartPending,
		}
		if n.FailJob != "" {
			u.FailHref = l.base + "/-/jobs/" + n.FailJob
		}
		if n.Note != "" {
			u.Note, u.NoteAt = n.Note, n.NoteAt
			switch {
			case n.NoteJob != "":
				u.NoteHref, u.NoteLink = l.base+"/-/jobs/"+n.NoteJob, "Job log"
			case n.NoteSet != "":
				u.NoteHref, u.NoteLink = n.NoteSet, "Set it"
			}
		}
		switch n.Kind {
		case "org":
			u.Href = "/" + n.Slug
		case "stack", "env":
			u.Href = l.base + "/" + n.Slug
		}
		if p := drawerPath(n); p != "" {
			u.Drawer, u.Push = l.base+p, "?drawer="+n.ID
		}
		for _, s := range n.Subs {
			u.Subs = append(u.Subs, ui.Sub{
				ID:     s.ID,
				Kind:   s.Kind,
				Name:   s.Name,
				Status: s.Status,
			})
		}
		if l.scope.Kind == service.CanvasEnv {
			envCard(&u, n, l.base, g)
		} else if len(n.Domains) > 0 {
			f := exposed(n, l.scope.Kind, u.FailHref)
			f.Note, f.NoteLink, f.NoteHref, f.NoteAt = u.Note, u.NoteLink, u.NoteHref, u.NoteAt
			u.Footer = cards.Footer(n.ID, f)
		}
		v.Nodes = append(v.Nodes, u)
	}
	for _, e := range gv.Edges {
		v.Edges = append(v.Edges, ui.Edge{Kind: e.Kind, From: e.From, To: e.To})
	}
	for _, a := range gv.Notes {
		v.Notes = append(v.Notes, ui.Note{
			ID:   a.ID,
			Kind: a.Kind,
			Text: a.Text,
			X:    a.X,
			Y:    a.Y,
			W:    a.W,
			H:    a.H,
		})
	}
	if l.scope.Kind == service.CanvasEnv && sh.Traffic {
		v.Lanes = []cards.Lane{} // non-nil: draw the lanes layer; build fills it
	}
	if !slices.ContainsFunc(v.Nodes, content(l.scope.Kind)) {
		v.Empty = l.empty
	}
	sep := "?"
	if v.Query != "" {
		sep = "&"
	}
	v.Events = v.Route("events") + sep + "n=" + Sig(v)
	return v
}

// exposed is a drill-down card's footer with its domains: an env card on
// the stack canvas names its first, a stack card on the org canvas counts
// them (v0: the hosts belong to the level below).
func exposed(n service.GraphNode, level, failHref string) cards.FooterView {
	f := cards.FooterView{
		Kind:     n.Kind,
		Status:   n.Status,
		Fail:     n.Fail,
		Wait:     n.Wait,
		Nav:      true,
		FailHref: failHref,
	}
	if level == service.CanvasOrg {
		f.Domains = len(n.Domains)
		return f
	}
	f.Domain, f.More = n.Domains[0], len(n.Domains)-1
	return f
}

// content says a card is what the level holds, not its furniture (the
// system column, the vars card, connectors): without one the canvas says
// it is empty (v0 isEmpty).
func content(k string) func(ui.Node) bool {
	return func(n ui.Node) bool {
		switch k {
		case service.CanvasHome:
			return n.Kind == "org"
		case service.CanvasOrg:
			return n.Kind == "stack"
		case service.CanvasStack:
			return n.Kind == "env"
		}
		return !n.System && n.Kind != "vars" && n.Kind != "secrets"
	}
}

// envDrawer is where an env card's (or sub-tile's) drawer lives and the tab
// it opens on; "" = none (ghost refs, an undeclared volume). A share strip
// opens the org drawer on its Shares row.
func envDrawer(base, kind, id, slug string) (url, tab string) {
	switch kind {
	case "service", "image", "cron", "function":
		return base + "/-/tiles/" + slug, "status"
	case "operated":
		return base + "/-/instances/" + slug, "slices"
	case "slice":
		return base + "/-/slices/" + slug, "overview"
	case "volume":
		if strings.HasPrefix(id, "volume:") { // mounted, never declared
			return "", ""
		}
		return base + "/-/volumes/" + id, "backups"
	case "share":
		org, _, _ := strings.Cut(strings.TrimPrefix(base, "/"), "/")
		return "/" + org + "/-/drawer", "storage&open=shares"
	case "proxy":
		return base + "/-/proxy", "routes"
	case "internet":
		return base + "/-/internet", "outbound"
	case "vars":
		return base + "/-/vars", "editor"
	}
	return "", ""
}

// envCard gives an env node session C's card (internal/ui/graph/cards):
// body, chips, sub-tiles and the live footer the stream re-sends.
func envCard(u *ui.Node, n service.GraphNode, base string, g service.HostGrant) {
	cv := cards.CardView{
		ID:     n.ID,
		Kind:   n.Kind,
		Name:   n.Name,
		Detail: n.Detail,
		Host:   n.Host,

		NoBackup: n.NoBackup,
		CapMB:    n.CapMB,
		Faded:    n.Orphan,
	}
	if n.LastBackup != nil {
		cv.LastBackup = *n.LastBackup
	}
	// a published port (text on the tile) or share mount (a row under it) is never a red chip;
	// the image-and-command line only binds the approval and grants nothing
	lines := slices.DeleteFunc(slices.Clone(g.Lines), func(l string) bool {
		p := access.Parse(l)
		return p.Tile == n.Slug && (p.Kind == access.KindPort || p.Kind == access.KindShare || p.Kind == access.KindSource)
	})
	if p, ok := access.Strongest(lines, n.Slug); ok {
		cv.Access.Chip, cv.Access.Title = p.Chip, p.Hint()
	}
	cv.Access.Waiting = access.Waits(g.Pending, n.Slug)
	// a sync ghost is a tile the env does not have yet: no drawer to open
	cv.Sync, cv.Ghost = n.Sync, strings.HasPrefix(n.ID, "sync:")
	cv.RestartPending = n.RestartPending
	if url, tab := envDrawer(base, n.Kind, n.ID, n.Slug); url != "" && !cv.Ghost {
		cv.Drawer, cv.Tab = url+"?tab="+tab, tab
	}
	f := cards.FooterView{
		Kind:    n.Kind,
		Status:  n.Status,
		Waiting: n.Waiting,
		Under:   n.Under,
		Job:     n.Job,
		Since:   n.Since,
		Phase:   n.Phase,
		Fail:    n.Fail,
		Up:      n.Running,
		Want:    n.Replicas,
	}
	if n.Stop != "" {
		f.StoppedAt, f.StopHref = n.Stop, base+"/-/jobs/"+n.StopJob
	}
	if n.Status == "none" && (n.Kind == "cron" || n.Kind == "function" || n.Kind == "slice") { // no runs or provision yet: idle, as their drawers say
		f.Status = ""
	}
	if n.Kind == "function" {
		f.Trigger = n.Detail
	}
	switch r := n.LastRun; {
	case r != nil && r.Status == "running":
		f.LastRun, f.LastAt, f.LastFmt = "running · since ", r.CreatedAt, "15:04"
	case r != nil:
		f.LastRun, f.LastAt, f.LastFmt = r.Status+" · ", r.CreatedAt, "02-01 15:04"
	case n.Kind == "cron" || n.Kind == "function":
		f.LastRun = "never run"
	}
	if n.NextRun != nil {
		f.NextRun = *n.NextRun
	}
	if len(n.Domains) > 0 {
		f.Domain, f.More = n.Domains[0], len(n.Domains)-1
	}
	f.Consumers = n.Consumers
	f.ExtUpdates = n.ExtUpdates
	f.NewVersion = n.NewVersion
	f.Held = n.Held
	cv.Footer = f
	cv.Aside.Text, cv.Aside.Title = n.PortsText()
	if n.Kind == "server" {
		cv.Aside = cards.Aside{Chip: n.Chip, Text: n.Aside}
	}
	u.Subs = u.Subs[:0]
	cv.Via = n.Via
	u.Facts = "via=" + n.Via + " aside=" + cv.Aside.Chip + "|" + cv.Aside.Text + "|" + cv.Aside.Title + " nb=" + strconv.FormatBool(n.NoBackup) + " cap=" + strconv.FormatInt(n.CapMB, 10)
	if n.LastBackup != nil {
		u.Facts += " lb=" + n.LastBackup.Format("02-01")
	}
	for _, s := range n.Subs {
		sv := cards.SubView{
			ID:     s.ID,
			Kind:   s.Kind,
			Label:  s.Name,
			Detail: s.Detail,
			Status: s.Status,

			NoBackup: s.NoBackup,
		}
		var url, tab string
		switch s.Kind {
		case "replica": // its tile's drawer
			url, tab = envDrawer(base, n.Kind, n.ID, n.Slug)
		default:
			url, tab = envDrawer(base, s.Kind, s.ID, "")
		}
		if url != "" && !cv.Ghost {
			sv.Drawer, sv.Tab = url+"?tab="+tab, tab
		}
		u.Facts += " [" + s.ID + "|" + s.Kind + "|" + s.Name + "|" + s.Detail + "|" + s.Status + "|" + strconv.FormatBool(s.NoBackup) + "]"
		cv.Subs = append(cv.Subs, sv)
		u.Subs = append(u.Subs, ui.Sub{
			ID:     s.ID,
			Kind:   s.Kind,
			Name:   s.Name,
			Status: s.Status,
			Drawer: sv.Drawer,
		})
	}
	u.Drawer, u.Push = cv.Drawer, "?drawer="+n.ID
	u.Card = templ.Join(cards.Card(cv), cards.Subs(cv))
	u.Footer = cards.Footer(cv.ID, cv.Footer)
}
