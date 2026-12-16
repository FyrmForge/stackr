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

// TierAsk is the 409 body of a tier change that needs a confirm: the env
// moves it would start and the addresses it would flip between public and
// private. Send the change again with confirm set to the tier's slug.
type TierAsk struct {
	Error  string           `json:"error"`
	Status int              `json:"status"`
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

// asks answers a *MoveNeeded or *IngressFlipNeeded of e as a 409 TierAsk.
func (h *H) asks(e Endpoint) Endpoint {
	inner := e.Handle
	e.Handle = func(c *echo.Context) error {
		err := inner(c)
		var mn *service.MoveNeeded
		var fl *service.IngressFlipNeeded
		switch {
		case errors.As(err, &mn):
			return c.JSON(http.StatusConflict, TierAsk{Error: err.Error(), Status: http.StatusConflict, Moves: movePlansOut(h.looked(c, mn.Plans...))})
		case errors.As(err, &fl):
			out := TierAsk{Error: err.Error(), Status: http.StatusConflict}
			for _, f := range fl.Flips {
				out.Flips = append(out.Flips, IngressFlipOut{Host: f.Host, From: f.From, To: f.To, ToPrivate: f.ToPrivate})
			}
			return c.JSON(http.StatusConflict, out)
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
		var t service.Tier
		var err error
		if in.Slug != nil {
			var jobs []service.Job
			if t, jobs, err = h.Orch.RenameTierMove(ctx, by, org, slug, *in.Slug, in.Confirm); err != nil {
				return out, err
			}
			out.Jobs = append(out.Jobs, jobs...)
			if in.Confirm == slug {
				in.Confirm = t.Slug
			}
			slug = t.Slug
		}
		if in.Locked != nil {
			if t, err = h.Orch.SetTierLock(ctx, org, slug, *in.Locked); err != nil {
				return out, err
			}
		}
		if in.TileIngress != nil {
			if t, err = h.Orch.SetTierIngress(ctx, org, slug, *in.TileIngress, in.Confirm); err != nil {
				return out, err
			}
		}
		if in.Pin != nil {
			jobs, err := h.Orch.SetTierPin(ctx, by, org, slug, *in.Pin, in.Confirm)
			if err != nil {
				return out, err
			}
			out.Jobs = append(out.Jobs, jobs...)
		}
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

func (h *H) DeleteTier() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.DeleteTier(rc(c), orgID(c), c.Param("tier")) })
}
