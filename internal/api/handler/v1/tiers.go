package v1

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

type (
	SlugIn struct {
		Slug string `json:"slug"`
	}
	SlugsIn struct {
		Slugs []string `json:"slugs"`
	} // bottom rung first
)

// ---- tiers ----

// TierOut is a tier with its pin by placement name. Jobs are the env moves a
// pin or a rename started.
type TierOut struct {
	service.TierView
	Jobs []service.Job `json:"jobs,omitempty"`
}

// TierAsk is the 409 body of a change that needs a confirm: the env moves it
// would start and the addresses it would flip between public and private,
// private to public first. Send the change again with confirm set to Code.
type TierAsk struct {
	Error  string           `json:"error"`
	Status int              `json:"status"`
	Code   string           `json:"code"`
	Moves  []MovePlanOut    `json:"moves,omitempty"`
	Flips  []IngressFlipOut `json:"flips,omitempty"`
}

// IngressFlipOut is an address that would move between public and private.
type IngressFlipOut struct {
	Host      string `json:"host"`
	From      string `json:"from"`
	To        string `json:"to"`
	ToPrivate bool   `json:"to_private"`
}

// asks answers a *ConfirmNeeded or *MoveNeeded of e as a 409 TierAsk.
func (h *H) asks(e Endpoint) Endpoint {
	inner := e.Handle
	e.Handle = func(c *echo.Context) error {
		err := inner(c)
		var cn *service.ConfirmNeeded
		var mn *service.MoveNeeded
		switch {
		case errors.As(err, &cn):
			out := TierAsk{Error: err.Error(), Status: http.StatusConflict, Code: cn.Code, Moves: movePlansOut(h.looked(c, cn.Moves...))}
			for _, f := range cn.Flips {
				out.Flips = append(out.Flips, IngressFlipOut{Host: f.Host, From: f.From, To: f.To, ToPrivate: f.ToPrivate})
			}
			return c.JSON(http.StatusConflict, out)
		case errors.As(err, &mn):
			return c.JSON(http.StatusConflict, TierAsk{Error: err.Error(), Status: http.StatusConflict, Moves: movePlansOut(h.looked(c, mn.Plans...))})
		}
		return err
	}
	return e
}

func (h *H) Tiers() Endpoint {
	return Get(func(c *echo.Context) ([]service.TierView, error) {
		ts, err := h.Orch.Tiers(rc(c), orgID(c))
		out := make([]service.TierView, 0, len(ts))
		for _, t := range ts {
			if err != nil {
				break
			}
			var v service.TierView
			v, err = h.Orch.TierViewOf(rc(c), t)
			out = append(out, v)
		}
		return out, err
	})
}

func (h *H) CreateTier() Endpoint {
	return JSON(201, func(c *echo.Context, in SlugIn) (service.TierView, error) {
		t, err := h.Orch.CreateTier(rc(c), orgID(c), in.Slug)
		if err != nil {
			return service.TierView{}, err
		}
		return h.Orch.TierViewOf(rc(c), t)
	})
}

// TierPatch is the fields of a tier that PATCH changes; a field left out
// stays. They apply in this order: rename, lock, tile_ingress, pin. A change
// that moves envs or flips addresses between public and private answers 409
// (a TierAsk) until confirm is the tier's slug. Pin is a placement name ("" =
// no pin); tile_ingress is "" for none.
type TierPatch struct {
	Slug        *string `json:"slug,omitempty"`
	Locked      *bool   `json:"locked,omitempty"`
	TileIngress *string `json:"tile_ingress,omitempty"`
	Pin         *string `json:"pin,omitempty"`
	Confirm     string  `json:"confirm,omitempty"`
}

func (h *H) UpdateTier() Endpoint {
	return h.asks(JSON(200, func(c *echo.Context, in TierPatch) (TierOut, error) {
		ctx, org, by, slug := rc(c), orgID(c), middleware.Principal(c), c.Param("tier")
		if in.Slug == nil && in.Locked == nil && in.TileIngress == nil && in.Pin == nil {
			return TierOut{}, errs.Invalidf("", "send slug, locked, tile_ingress, pin or a mix")
		}
		var out TierOut
		t, jobs, err := h.Orch.PatchTier(ctx, by, org, slug, service.TierEdit{
			Slug: in.Slug, Locked: in.Locked, TileIngress: in.TileIngress, Pin: in.Pin, Confirm: in.Confirm,
		})
		out.Jobs = jobs
		if err != nil {
			return out, err
		}
		slug = t.Slug
		if t, err = h.Orch.TierBySlug(ctx, org, slug); err != nil {
			return out, err
		}
		out.TierView, err = h.Orch.TierViewOf(ctx, t)
		return out, err
	}))
}

// PRIngressIn is the PR default: the tile ingress the org's PR envs start
// on ("" = none). Confirm is "pr" when it flips addresses between public and
// private.
type PRIngressIn struct {
	TileIngress string `json:"tile_ingress"`
	Confirm     string `json:"confirm,omitempty"`
}

func (h *H) SetPRIngress() Endpoint {
	return h.asks(JSON(200, func(c *echo.Context, in PRIngressIn) (PRIngressIn, error) {
		err := h.Orch.SetPRIngress(rc(c), orgID(c), in.TileIngress, in.Confirm)
		in.Confirm = ""
		return in, err
	}))
}

func (h *H) ReorderTiers() Endpoint {
	return Done(func(c *echo.Context, in SlugsIn) error { return h.Orch.ReorderTiers(rc(c), orgID(c), in.Slugs) })
}

// TierDeleteIn is the optional body of a tier delete: Confirm is the code of
// the 409 that listed what the delete flips or moves.
type TierDeleteIn struct {
	Confirm string `json:"confirm,omitempty"`
}

func (TierDeleteIn) BodyOptional() {}

func (h *H) DeleteTier() Endpoint {
	return h.asks(Done(func(c *echo.Context, in TierDeleteIn) error {
		_, err := h.Orch.DeleteTierMove(rc(c), middleware.Principal(c), orgID(c), c.Param("tier"), in.Confirm)
		return err
	}))
}
