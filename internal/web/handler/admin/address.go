package admin

import (
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// The screens of "follow the public address": the node drawer's Public
// address block, the domains page's Address changes and the Overview
// notices. Every decision is the service's; this only asks and draws.

const (
	planKey    = "admin_address_plan"
	addrErrKey = "admin_address_err"
	goneKey    = "admin_address_gone"
)

// mountAddress adds the address actions; m is node.manage, which the
// service checks again.
func (h *handler) mountAddress(g *echo.Group, m echo.MiddlewareFunc) {
	g.GET(nodesBase+"/:node/address-plan", h.addressPlan, m)
	g.GET(nodesBase+"/:node/address/events", h.addressEvents, m)
	g.GET(ui.Base+"/address/events", h.addressRegionEvents, m)
	g.POST(nodesBase+"/:node/keep-address", h.nodeAct("network", "Kept.", func(c *echo.Context) error {
		return h.orch.KeepTypedAddress(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	page := func(note string, do func(*echo.Context) error) echo.HandlerFunc {
		return func(c *echo.Context) error {
			n := note
			err := do(c)
			cf, conflict := errs.IsConflict(err)
			if conflict || errors.Is(err, errs.ErrNotFound) {
				// replaced or finished under the open question, or pressed in two tabs: the service says which
				n, err = "This change is no longer waiting.", nil
				if conflict {
					n = cf.Msg
				}
				if noticeSection(c) == "domains" { // said at the top of the list, where the press was
					c.Set(goneKey, n)
					n = ""
				}
			} else if err != nil || noticeSection(c) == "domains" {
				n = "" // the row says it; a note at the page's end would scroll away from it
			}
			return h.answer(c, noticeSection(c), n, extra{}, err)
		}
	}
	g.POST(ui.Base+"/address/keep/:node", page("Kept.", func(c *echo.Context) error {
		return h.orch.KeepTypedAddress(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	g.POST(ui.Base+"/address/:change/move", page("Moving the records.", func(c *echo.Context) error {
		return h.orch.MoveAddressNow(c.Request().Context(), middleware.Principal(c), c.Param("change"))
	}), m)
	g.POST(ui.Base+"/address/:change/dismiss", page("Dismissed.", func(c *echo.Context) error {
		return h.orch.DismissAddressChange(c.Request().Context(), middleware.Principal(c), c.Param("change"))
	}), m)
}

// noticeSection is the section a notice's button was pressed in: the
// Overview lists them, the domains page the changes behind them.
func noticeSection(c *echo.Context) string {
	if c.QueryParam("from") == "overview" {
		return "overview"
	}
	return "domains"
}

// sigOf names what a region draws: the page tells its stream what it drew
// (n), so the stream only says what moved.
func sigOf(body string) string {
	f := fnv.New64a()
	_, _ = f.Write([]byte(body))
	return strconv.FormatUint(f.Sum64(), 36)
}

// POST <nodes>/:node/public-ip is Save on the form and "Switch to
// Automatic" on the plan. The service says when the plan must come first:
// the drawer loads it on its own, so a slow provider never holds it.
func (h *handler) nodePublicIP(c *echo.Context) error {
	save, err := h.orch.SaveNodeAddress(c.Request().Context(), middleware.Principal(c), c.Param("node"),
		c.FormValue("address_mode"), c.FormValue("public_ip"), c.FormValue("confirm") != "")
	if bad, ok := errs.IsInvalid(err); ok && bad.Field == "public_ip" {
		return h.addressRefused(c, err)
	}
	if err == nil && save.NeedsPlan {
		c.Set(planKey, true)
		return h.nodeAnswer(c, "network", "", nil)
	}
	note := "Saved."
	if err != nil || save.Records != "" { // the block says what happens to the records
		note = ""
	}
	return h.nodeAnswer(c, "network", note, err)
}

// addressRefused answers a refused address at the address field: no banner.
func (h *handler) addressRefused(c *echo.Context, err error) error {
	msg, _ := render.Refused(err)
	c.Set(addrErrKey, msg)
	c.Set(refusedKey, true)
	return h.nodeAnswer(c, "network", "", nil)
}

// GET <nodes>/:node/address-plan answers the plan in place of the loading
// state.
func (h *handler) addressPlan(c *echo.Context) error {
	base := nodesBase + "/" + c.Param("node")
	v := ui.AddressPlanView{Confirm: base + "/public-ip", Cancel: base + "?tab=network"}
	p, err := h.orch.PlanAutomaticAddress(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	if err != nil {
		msg, ok := render.Refused(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		v.Refused = msg
		return respond.HTML(c, http.StatusOK, ui.AddressPlan(v)) // 200: htmx does not swap a 422 into the loading state
	}
	if p.Typed == "" && p.Watched && !p.Off {
		v.Refused = "This node is on Automatic already."
		return respond.HTML(c, http.StatusOK, ui.AddressPlan(v))
	}
	v.Typed, v.Found, v.Unread, v.Files, v.Others = p.Typed, p.Found, p.Unread, p.Files, p.Others
	for _, z := range p.Zones {
		v.Zones = append(v.Zones, ui.AddressZone{Zone: z.Zone, Records: records(z.Records)})
	}
	v.Left = records(p.Left)
	return respond.HTML(c, http.StatusOK, ui.AddressPlan(v))
}

func records(rs []service.AddressPlanRecord) []ui.AddressRecord {
	out := make([]ui.AddressRecord, 0, len(rs))
	for _, r := range rs {
		out = append(out, ui.AddressRecord{Host: r.Host, Foreign: r.Foreign})
	}
	return out
}

// addressView is the Public address block at rest, as the service's facts
// say it: the words, never a decision.
func addressView(d service.NodeDetail, base string) ui.NodeAddress {
	a := ui.NodeAddress{
		Mode: d.AddressMode, Typed: d.PublicIP, Busy: d.AddressBusy, Failed: d.AddressFailed,
		Action: base + "/public-ip", Keep: base + "/keep-address",
	}
	switch {
	case d.AddressMode == service.AddressOff:
		a.Value, a.Records = heldWords("Off", "no public address", d)
		a.Line, a.Switch = "stackr does not follow this node's address.", true
	case d.PublicIP != "":
		a.Value = "Fixed, " + d.PublicIP
		if !d.AddressWatched {
			a.Line, a.Switch = "stackr does not watch this address.", true
		}
	default:
		a.Value, a.Records = heldWords("Automatic", "not found yet", d)
		held := len(d.RecordsAt) > 0
		// a found address that waits for the admin has its own note
		waiting := slices.ContainsFunc(d.AddressNotes, func(n service.AddressNote) bool { return n.Link != "" })
		switch {
		case d.AddressNoIPv4 && held:
			a.Line = "No new IPv4 address found yet."
		case d.AddressNoIPv4:
			a.Line = "No IPv4 address found yet."
		case held && d.EffectiveIP == "" && !waiting:
			a.Line = "No new IPv4 address found yet."
		}
		if len(d.RecordsAt) == 1 && d.AddressSince != nil && d.RecordsAt[0] == d.FoundIP {
			a.Note = "since " + d.AddressSince.Format("02-01")
		}
	}
	for _, n := range d.AddressNotes {
		a.Notes = append(a.Notes, ui.AddressNote{Message: n.Message, Tone: tone(n.Severity), Switch: n.CanSwitch, Keep: n.CanKeep, Link: n.Link, LinkText: n.LinkText})
	}
	return a
}

// heldWords is the value and the line under it for a node whose records
// stackr follows or leaves: what the records hold, else what new ones get.
func heldWords(mode, none string, d service.NodeDetail) (value, line string) {
	switch at := d.RecordsAt; {
	case len(at) == 1:
		return mode + ", " + at[0], ""
	case len(at) > 1:
		return mode + ", records differ", "Records point at " + joinWords(at) + "."
	case d.EffectiveIP != "":
		return mode + ", no records yet", "New records get " + d.EffectiveIP + "."
	}
	return mode + ", " + none, ""
}

// joinWords is "A", "A and B" or "A, B and C".
func joinWords(xs []string) string {
	if len(xs) < 2 {
		return strings.Join(xs, "")
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}

// tone is a severity's colour; info is the quiet one.
func tone(sev string) string {
	switch sev {
	case service.SevCritical:
		return "danger"
	case service.SevWarning:
		return "warn"
	}
	return "info"
}

// nodeAddressView is the block on the drawer: addressView plus what a
// refused save or a plan under way adds, and its stream.
func (h *handler) nodeAddressView(c *echo.Context, d service.NodeDetail, base string) ui.NodeAddress {
	a := addressView(d, base)
	if body, err := render.Event(c.Request().Context(), ui.NodeAddressInner(a)); err == nil {
		a.Events = base + "/address/events?n=" + sigOf(string(body))
		a.Refetch = base + "?tab=network"
	}
	if f := refill(c, a.Action); f != nil {
		a.Open, a.Mode, a.Typed = true, f.Get("address_mode"), f.Get("public_ip")
	}
	a.Err, _ = c.Get(addrErrKey).(string)
	if ok, _ := c.Get(planKey).(bool); ok {
		a.PlanLoad = base + "/address-plan"
	}
	return a
}

// GET <nodes>/:node/address/events?n=<sig>: the block's stream, "address"
// whenever what it draws moves away from what the page drew.
func (h *handler) addressEvents(c *echo.Context) error {
	id, drawn := c.Param("node"), c.QueryParam("n")
	base := nodesBase + "/" + id
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		d, err := h.orch.NodeDetail(ctx, id)
		if err != nil {
			return nil, err
		}
		a := addressView(d, base)
		a.Events, a.Refetch = "x", "x"
		body, err := render.Event(ctx, ui.NodeAddressInner(a))
		if err != nil {
			return nil, err
		}
		if sig := sigOf(string(body)); sig != drawn {
			drawn = sig
			return []stream.Msg{{Name: "address", Body: body}}, nil
		}
		return nil, nil
	})
}

// GET /-/admin/address/events?view=changes|notices&n=<sig>: the domains
// page's Address changes, or the Overview's Notices, as they move.
func (h *handler) addressRegionEvents(c *echo.Context) error {
	by, view, drawn := middleware.Principal(c), c.QueryParam("view"), c.QueryParam("n")
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		body, err := h.regionBody(ctx, by, view)
		if err != nil {
			return nil, err
		}
		if sig := sigOf(string(body)); sig != drawn {
			drawn = sig
			return []stream.Msg{{Name: view, Body: body}}, nil
		}
		return nil, nil
	})
}

// regionBody is a region's inner markup; view is "changes" or "notices".
func (h *handler) regionBody(ctx context.Context, by *service.Principal, view string) (stream.HTML, error) {
	if view == "notices" {
		ps, err := h.orch.Problems(ctx)
		if err != nil {
			return "", err
		}
		_, notices := problemRows(ps)
		return render.Event(ctx, ui.OverviewNoticesInner(ui.OverviewView{Notices: notices}))
	}
	v, err := h.changesView(ctx, by, "")
	if err != nil {
		return "", err
	}
	return render.Event(ctx, ui.AddressChangesInner(v))
}

// addressChanges is the domains page's Address changes with its stream.
func (h *handler) addressChanges(c *echo.Context) (ui.AddressChangesView, error) {
	ctx, by := c.Request().Context(), middleware.Principal(c)
	v, err := h.changesView(ctx, by, c.QueryParam("change"))
	if err != nil {
		return v, err
	}
	v.Gone, _ = c.Get(goneKey).(string)
	if body, err := h.regionBody(ctx, by, "changes"); err == nil {
		v.Events = ui.Base + "/address/events?view=changes&n=" + sigOf(string(body))
		v.Refetch = ui.Href("domains")
	}
	return v, nil
}

// noticesLive gives the Overview its notices' stream.
func (h *handler) noticesLive(ctx context.Context, v *ui.OverviewView) {
	body, err := render.Event(ctx, ui.OverviewNoticesInner(*v))
	if err != nil {
		return
	}
	v.NoticesEvents = ui.Base + "/address/events?view=notices&n=" + sigOf(string(body))
	v.NoticesRefetch = ui.Href("overview")
}

var stateLabel = map[string]string{"moving": "Moving", "partly": "Partly moved", "failed": "Failed", "waits_you": "Waits for you", "done": "Done"}

// changesView is the changes newest first, as the service says them; ask is
// the change whose Move now opens its question on arrival (the mail's link).
func (h *handler) changesView(ctx context.Context, by *service.Principal, ask string) (ui.AddressChangesView, error) {
	var v ui.AddressChangesView
	cs, err := h.orch.ListAddressChanges(ctx, by)
	if err != nil {
		return v, err
	}
	slices.SortStableFunc(cs, func(a, b service.AddressChangeOut) int { return b.At.Compare(a.At) })
	for _, ch := range cs {
		if ch.Dismissed {
			continue
		}
		r := ui.AddressChangeRow{
			ID: ch.ID, Summary: ch.Summary, At: ch.At, Pending: ch.Zones, Files: ch.Files, Old: ch.Old,
			State: stateLabel[ch.State], Why: ch.Why, Error: ch.Error, MoveWarn: ch.MoveWarn,
			Busy: ch.State == "moving", Open: ch.Abandons,
		}
		if ch.State == "waits_node" {
			r.State = "Waits for " + ch.HoldNode
		}
		switch ch.State {
		case "waits_you", "waits_node":
			r.Tone = "warn"
		case "failed":
			r.Tone = "danger"
		case "partly":
			r.Tone = "warn"
		}
		if ch.CanMove {
			r.Move, r.MoveOpen = ui.Base+"/address/"+ch.ID+"/move", ch.ID == ask
		}
		if ch.CanDismiss {
			r.Dismiss = ui.Base + "/address/" + ch.ID + "/dismiss"
		}
		for _, z := range ch.Done {
			if len(z.Moved) > 0 {
				r.Zones = append(r.Zones, ui.AddressZone{Zone: z.Zone, Records: records(z.Moved)})
			}
			if len(z.Left) > 0 {
				r.Left = append(r.Left, ui.AddressZone{Zone: z.Zone, Records: records(z.Left)})
			}
		}
		v.Rows = append(v.Rows, r)
	}
	return v, nil
}

// problemRows splits the open problems into the red and amber ones and the
// notices; a notice carries what the service says can be done about it.
func problemRows(ps []service.Problem) (problems, notices []ui.ProblemRow) {
	for _, p := range ps {
		r := ui.ProblemRow{Message: p.Message, Href: p.Link, LinkText: p.LinkText, Critical: p.Severity == service.SevCritical, Since: p.Since}
		if it, ok := ui.Find(problemSection(p)); ok {
			r.Area = it.Label
		}
		if !p.Info() {
			problems = append(problems, r)
			continue
		}
		switch p.Do {
		case "dismiss":
			r.Action, r.ActionLabel, r.ActionBusy = ui.Base+"/address/"+p.On+"/dismiss?from=overview", "Dismiss", "Dismissing"
		case "keep":
			r.Action, r.ActionLabel, r.ActionBusy = ui.Base+"/address/keep/"+p.On+"?from=overview", "Keep", "Keeping"
		}
		notices = append(notices, r)
	}
	return problems, notices
}
