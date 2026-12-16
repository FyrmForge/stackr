package connpanel

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// The Tailscale connection's own lines in its dialog: device, update, and the
// panel over Tailscale switch (the same panel_tailscale setting and checks as
// the Domains tab), kept current by one stream.

// MountTailscale adds them under prefix: the reads and the update behind gate,
// the switch behind switchGate (the gate of the setting's own save).
func (p Panel) MountTailscale(g *echo.Group, prefix string, gate, switchGate echo.MiddlewareFunc) {
	g.GET(prefix+"/:connector/tailscale", p.tsLines, gate, p.Alive)
	g.GET(prefix+"/:connector/tailscale/live", p.tsLive, gate)
	g.POST(prefix+"/:connector/tailscale/update", p.tsUpdate, gate, p.Alive)
	g.POST(prefix+"/:connector/tailscale/retry", p.tsRetry, gate, p.Alive)
	g.POST(prefix+"/:connector/tailscale/force", p.tsForce, gate, p.Alive)
	g.POST(prefix+"/:connector/tailscale/panel", p.tsPanel, switchGate, p.Alive)
	g.POST(prefix+"/:connector/tailscale/applied", p.tsApplied, gate, p.Alive)
}

// tsView is connection id's lines; msg is a refusal to show on top.
func (p Panel) tsView(ctx context.Context, c *echo.Context, id, msg string) (connectors.TailscaleView, error) {
	if p.Org(c) != nil {
		return connectors.TailscaleView{}, errs.ErrNotFound
	}
	m, err := p.Orch.TailscaleModal(ctx, id)
	if err != nil {
		return connectors.TailscaleView{}, err
	}
	base := p.Base(c) + "/" + id + "/tailscale"
	var status, tone string
	if k, err := p.Orch.ConnectorKnown(ctx, nil, id); err == nil {
		status, tone = statusChip(k, m.Chip)
	}
	return connectors.TailscaleView{
		Status: status, Tone: tone,
		ID: id, Name: m.Name, Device: m.Device, Update: m.Update.Available && !m.Update.Updating && !m.Update.Blocked, Updating: m.Update.Updating, PanelOn: m.PanelOn, Held: m.PanelOn && (m.Held || m.PausedNote != ""), Switch: m.Connected,
		Joining: m.Joining, Saved: m.Saved,
		HeldNote: cmp.Or(m.PausedNote, service.PanelHeldNote), Hint: service.PanelTailscaleHint, Error: cmp.Or(msg, m.JoinError, m.Update.Err),
		Section: base, Live: base + "/live", UpdateURL: base + "/update", PanelURL: base + "/panel",
		Headscale: m.Headscale, Records: m.Records, Hash: m.Hash, Check: m.Check, Applied: m.Applied, NoRecords: m.NoRecords, AppliedURL: base + "/applied",
	}, nil
}

// tsAnswer is the lines again, with the refusal of the action that was asked.
func (p Panel) tsAnswer(c *echo.Context, actErr error) error {
	msg, status := "", http.StatusOK
	if actErr != nil {
		var ok bool
		if msg, ok = render.Refusal(actErr); !ok {
			return middleware.HTTPError(actErr)
		}
		status = http.StatusUnprocessableEntity
	}
	v, err := p.tsView(c.Request().Context(), c, c.Param("connector"), msg)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, status, connectors.TailscaleAnswer(v))
}

// GET <base>/:connector/tailscale: the lines.
func (p Panel) tsLines(c *echo.Context) error { return p.tsAnswer(c, nil) }

// POST <base>/:connector/tailscale/update: the bundled connector version, no review.
func (p Panel) tsUpdate(c *echo.Context) error {
	ctx := applyCtx(c)
	if _, err := p.tsView(ctx, c, c.Param("connector"), ""); err != nil {
		return middleware.HTTPError(err)
	}
	err := p.Orch.StartUpdateTailscale(ctx, middleware.Principal(c)) // answers at once: the row shows Updating
	if c.FormValue("row") != "" {
		return p.rowAnswer(c, err)
	}
	return p.tsAnswer(c, err)
}

// POST <base>/:connector/tailscale/retry: the cleanup of a removal asked again
// and waited for; the row again, or nothing once the removal is done.
func (p Panel) tsRetry(c *echo.Context) error {
	ctx := applyCtx(c)
	if _, err := p.tsView(ctx, c, c.Param("connector"), ""); err != nil {
		return middleware.HTTPError(err)
	}
	_, err := p.Orch.RetryTailscaleCleanup(ctx, middleware.Principal(c))
	return p.rowAnswer(c, err)
}

// POST <base>/:connector/tailscale/force: the removal without the cleanup.
func (p Panel) tsForce(c *echo.Context) error {
	ctx := applyCtx(c)
	if _, err := p.tsView(ctx, c, c.Param("connector"), ""); err != nil {
		return middleware.HTTPError(err)
	}
	_, err := p.Orch.RemoveTailscale(ctx, middleware.Principal(c), true)
	return p.rowAnswer(c, err)
}

// rowAnswer is the connector's list row again, with the refusal of its action;
// a row that is gone after an action that worked answers with nothing, which
// removes it.
func (p Panel) rowAnswer(c *echo.Context, actErr error) error {
	msg, status := "", http.StatusOK
	if actErr != nil {
		var ok bool
		if msg, ok = render.Refusal(actErr); !ok {
			return middleware.HTTPError(actErr)
		}
		status = http.StatusUnprocessableEntity
	}
	rows, err := p.Rows(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	for _, r := range rows {
		if r.ID == c.Param("connector") {
			r.UpdateErr = msg
			return respond.HTML(c, status, connectors.RowItem(r))
		}
	}
	if actErr == nil {
		return respond.HTML(c, status, templ.NopComponent)
	}
	return middleware.HTTPError(errs.ErrNotFound)
}

// POST <base>/:connector/tailscale/panel (panel_tailscale): the switch; an
// unticked box posts nothing, which is off.
func (p Panel) tsPanel(c *echo.Context) error {
	ctx := c.Request().Context()
	if _, err := p.tsView(ctx, c, c.Param("connector"), ""); err != nil {
		return middleware.HTTPError(err)
	}
	err := p.Orch.SetSetting(ctx, "panel_tailscale", strconv.FormatBool(c.FormValue("panel_tailscale") != ""))
	return p.tsAnswer(c, err)
}

// POST <base>/:connector/tailscale/applied (hash): the owner put the Headscale
// records file in place; the lines again, the banner clears with it.
func (p Panel) tsApplied(c *echo.Context) error {
	ctx := c.Request().Context()
	if _, err := p.tsView(ctx, c, c.Param("connector"), ""); err != nil {
		return middleware.HTTPError(err)
	}
	err := p.Orch.ApplyHeadscaleRecords(ctx, middleware.Principal(c), strings.TrimSpace(c.FormValue("hash")))
	return p.tsAnswer(c, err)
}

// tsEvery is how often the stream re-reads the lines.
var tsEvery = 2 * time.Second

// GET <base>/:connector/tailscale/live: sends "tsmodal" when the lines change
// (an update lands, the device joins or its address moves, the setting or the
// hold flips). Not sent at connect.
func (p Panel) tsLive(c *echo.Context) error {
	if p.Org(c) != nil {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	id := c.Param("connector")
	return stream.Watch(c, modalFlips(func(ctx context.Context) (service.TailscaleModalView, error) {
		return p.Orch.TailscaleModal(ctx, id)
	}))
}

func modalFlips(read func(context.Context) (service.TailscaleModalView, error)) func(context.Context) ([]stream.Msg, error) {
	var last time.Time
	var was service.TailscaleModalView
	var seen bool
	return func(ctx context.Context) ([]stream.Msg, error) {
		if time.Since(last) < tsEvery {
			return nil, nil
		}
		last = time.Now()
		now, err := read(ctx)
		if err != nil { // a failed read keeps the last state; the next poll tries again
			return nil, nil
		}
		flipped := seen && now != was
		was, seen = now, true
		if !flipped {
			return nil, nil
		}
		return []stream.Msg{{Name: "tsmodal", Body: stream.HTML("changed")}}, nil
	}
}

// Alive answers a request for a connection that is gone (removed in another
// tab) with a short dialog that says so, and the list drawn again without its row.
func (p Panel) Alive(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if _, err := p.Orch.ConnectorKnown(c.Request().Context(), p.Org(c), c.Param("connector")); errors.Is(err, errs.ErrNotFound) {
			c.Response().Header().Set("HX-Retarget", "#"+connectors.SlotID)
			c.Response().Header().Set("HX-Reswap", "innerHTML")
			return respond.HTML(c, http.StatusOK, connectors.Modal("Connector", p.Refresh(c), connectors.Gone(p.Refresh(c))))
		}
		return next(c)
	}
}
