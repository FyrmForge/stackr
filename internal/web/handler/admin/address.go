package admin

import (
	"net/http"
	"slices"
	"strings"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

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
)

// mountAddress adds the address actions; m is node.manage, which the
// service checks again.
func (h *handler) mountAddress(g *echo.Group, m echo.MiddlewareFunc) {
	g.GET(nodesBase+"/:node/address-plan", h.addressPlan, m)
	g.POST(nodesBase+"/:node/keep-address", h.nodeAct("network", "Kept.", func(c *echo.Context) error {
		return h.orch.KeepTypedAddress(c.Request().Context(), middleware.Principal(c), c.Param("node"))
	}), m)
	page := func(note string, do func(*echo.Context) error) echo.HandlerFunc {
		return func(c *echo.Context) error {
			n := note
			err := do(c)
			if err != nil {
				n = ""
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

// POST <nodes>/:node/public-ip is Save on the form and "Switch to
// Automatic" on the plan. Leaving a typed address asks first: the plan is
// loaded by the drawer on its own, so a slow provider never holds it.
func (h *handler) nodePublicIP(c *echo.Context) error {
	ctx := c.Request().Context()
	ip := strings.TrimSpace(c.FormValue("public_ip"))
	switch c.FormValue("address_mode") {
	case "automatic":
		ip = ""
	case "fixed":
		if ip == "" {
			return h.addressRefused(c, errs.Invalidf("public_ip", "Enter a public IPv4 or IPv6 address."))
		}
	}
	if ip == "" && c.FormValue("confirm") == "" {
		if d, err := h.orch.NodeDetail(ctx, c.Param("node")); err == nil && d.PublicIP != "" {
			c.Set(planKey, true)
			return h.nodeAnswer(c, "network", "", nil)
		}
	}
	_, err := h.orch.SetNodePublicIP(ctx, middleware.Principal(c), c.Param("node"), ip)
	if bad, ok := errs.IsInvalid(err); ok && bad.Field == "public_ip" {
		return h.addressRefused(c, err)
	}
	note := "Saved."
	if err != nil {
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
	if p.Typed == "" {
		v.Refused = "This node is on Automatic already."
		return respond.HTML(c, http.StatusOK, ui.AddressPlan(v))
	}
	v.Typed, v.Found, v.Unread, v.Files = p.Typed, p.Found, p.Unread, p.Files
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

// nodeAddressView is the Public address block: what the node uses, what
// was found, and the problems open about it.
func (h *handler) nodeAddressView(c *echo.Context, d service.NodeDetail, base string) ui.NodeAddress {
	a := ui.NodeAddress{
		Fixed: d.PublicIP != "", Typed: d.PublicIP,
		Action: base + "/public-ip", Keep: base + "/keep-address", Refresh: base + "?tab=network",
	}
	switch {
	case d.PublicIP != "":
		a.Value = "Fixed, " + d.PublicIP
	case d.EffectiveIP == "":
		a.Value = "Automatic, not found yet"
	default:
		a.Value = "Automatic, " + d.EffectiveIP
		if d.FoundIP == d.EffectiveIP && d.FoundAt != nil {
			a.Note = "since " + d.FoundAt.Format("02-01")
		}
	}
	if f := refill(c, a.Action); f != nil {
		a.Open, a.Fixed, a.Typed = true, f.Get("address_mode") == "fixed", f.Get("public_ip")
	}
	a.Err, _ = c.Get(addrErrKey).(string)
	if ok, _ := c.Get(planKey).(bool); ok {
		a.PlanLoad = base + "/address-plan"
	}
	ps, err := h.orch.Problems(c.Request().Context())
	if err != nil {
		return a
	}
	for _, p := range ps {
		switch p.Key {
		case "address.typed." + d.ID:
			n := ui.AddressNote{Message: p.Message, Switch: true, Tone: "info"}
			n.Keep = true
			if p.Severity == service.SevCritical {
				n.Tone = "danger"
			}
			a.Notes = append(a.Notes, n)
		case "address.closed." + d.ID:
			a.Notes = append(a.Notes, ui.AddressNote{Message: p.Message, Tone: "warn"})
		}
	}
	return a
}

// addressChanges is the domains page's Address changes, newest first.
func (h *handler) addressChanges(c *echo.Context) (ui.AddressChangesView, error) {
	v := ui.AddressChangesView{Live: ui.Href("domains")}
	cs, err := h.orch.ListAddressChanges(c.Request().Context(), middleware.Principal(c))
	if err != nil {
		return v, err
	}
	slices.SortStableFunc(cs, func(a, b service.AddressChangeOut) int { return b.At.Compare(a.At) })
	for _, ch := range cs {
		if ch.Dismissed {
			continue
		}
		r := ui.AddressChangeRow{
			ID: ch.ID, Summary: ch.Summary, At: ch.At, New: ch.New, Pending: ch.Zones, Files: ch.Files,
			Dismiss: ui.Base + "/address/" + ch.ID + "/dismiss", Old: ch.Old,
		}
		switch {
		case ch.Hold == service.HoldOneSource:
			r.State, r.Held = "Waits for you", true
			r.Hint = "Only one source says the address changed."
			r.Move, r.Open = ui.Base+"/address/"+ch.ID+"/move", true
		case ch.Hold == service.HoldShared:
			r.State, r.Held, r.Open = "Waits for "+ch.HoldNode, true, true
			r.Hint = ch.HoldNode + " still uses the old address or already uses the new one."
		case ch.DoneAt != nil:
			r.State = "Done"
		default:
			r.State, r.Open = "Moving", true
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

// noticeAction is the button an info notice carries: Dismiss for a finished
// change, Keep for the typed address hint.
func noticeAction(p service.Problem) (action, label string) {
	if id, ok := strings.CutPrefix(p.Key, "address.changed."); ok {
		return ui.Base + "/address/" + id + "/dismiss?from=overview", "Dismiss"
	}
	if id, ok := strings.CutPrefix(p.Key, "address.typed."); ok {
		return ui.Base + "/address/keep/" + id + "?from=overview", "Keep"
	}
	return "", ""
}
