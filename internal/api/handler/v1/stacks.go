package v1

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

type (
	StackIn struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	ConfigRepoIn struct {
		ConnectorID string `json:"connector_id"`
		Repo        string `json:"repo"`
		Branch      string `json:"branch"`
		Path        string `json:"path"`
	}

	// SyncIn is the review's answer: the tiles to sync and its signature.
	SyncIn struct {
		Keep []string `json:"keep"`
		Sig  string   `json:"sig"`
	}

	// Blob is a settings rung, a JSON object the service checks.
	Blob       = json.RawMessage
	ReleaseOut struct {
		Release service.Release        `json:"release"`
		Pins    map[string]service.Pin `json:"pins"`
	}
	EnvIn struct {
		Name       string  `json:"name"`
		Type       string  `json:"type"` // static | ephemeral
		Base       *string `json:"base_env_id"`
		Color      string  `json:"color"`
		FromKind   string  `json:"from_kind"` // branch | promote
		FromBranch string  `json:"from_branch"`
		Auto       bool    `json:"auto"`
		Placement  string  `json:"placement"` // a placement's name; "" = the pins decide
	}
	FromIn struct {
		Kind   string `json:"kind"`
		Branch string `json:"branch"`
		Auto   bool   `json:"auto"`
	}
)

func stackID(c *echo.Context) string {
	return scope(c).Stack.ID
}

func envID(c *echo.Context) string {
	return scope(c).Env.ID
}

// ---- stacks ----

func (h *H) Stacks() Endpoint {
	return Get(func(c *echo.Context) ([]service.Stack, error) {
		return paged[service.Stack](c)(h.Orch.Stacks(rc(c), orgID(c)))
	}).Paged()
}

func (h *H) CreateStack() Endpoint {
	return JSON(201, func(c *echo.Context, in StackIn) (service.Stack, error) {
		return h.Orch.CreateStack(rc(c), orgID(c), in.Name, in.Description)
	})
}

func (h *H) GetStack() Endpoint {
	return Get(func(c *echo.Context) (service.Stack, error) { return *scope(c).Stack, nil })
}

// StackPatch is the fields of a stack that PATCH changes; a field left out stays.
type StackPatch struct {
	Name *string `json:"name,omitempty"`
}

func (h *H) UpdateStack() Endpoint {
	return JSON(200, func(c *echo.Context, in StackPatch) (service.Stack, error) {
		st := *scope(c).Stack
		if in.Name == nil {
			return st, nil
		}
		st, _, err := h.Orch.RenameStack(rc(c), stackID(c), *in.Name) // the panel shows stack file warnings
		return st, err
	})
}

func (h *H) SetConfigRepo() Endpoint {
	return JSON(200, func(c *echo.Context, in ConfigRepoIn) (service.Stack, error) {
		return h.Orch.SetConfigRepo(rc(c), stackID(c), in.ConnectorID, in.Repo, in.Branch, in.Path)
	})
}

func (h *H) SetStackSettings() Endpoint {
	return JSON(200, func(c *echo.Context, in Blob) (service.Stack, error) {
		return h.Orch.SetStackSettings(rc(c), stackID(c), string(in))
	}).Describe("A settings rung: a JSON object of knob names to values, checked by the service (GET /settings lists the knobs).")
}

func (h *H) DeleteStack() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.DeleteStack(rc(c), stackID(c)) }).Describe(
		"Deletes the stack row at once (204), refused with 409 while it has environments. " +
			"POST .../teardown removes the environments and tiles first, in a job.")
}

// TeardownIn names the stack being removed: Confirm is its slug.
type TeardownIn struct {
	Confirm string `json:"confirm"`
}

// TeardownStack queues one job that removes the stack's tiles, its envs and
// the stack.
func (h *H) TeardownStack() Endpoint {
	return Job(func(c *echo.Context, in TeardownIn) (service.Job, error) {
		return h.Orch.TeardownStack(rc(c), stackID(c), in.Confirm)
	})
}

func (h *H) CheckStackImages() Endpoint {
	return Job(func(c *echo.Context, _ None) (service.Job, error) { return h.Orch.CheckImages(rc(c), stackID(c), "") })
}

// ---- releases and promote ----

// ReleaseRow is a release with what the Releases screen shows beside it.
type ReleaseRow struct {
	service.Release
	Source string `json:"source"`  // push, image-watch, user, ...
	State  string `json:"state"`   // waiting, running, failed, superseded, ...
	RunsIn string `json:"runs_in"` // env names, comma separated
}

// Releases lists the stack's releases, newest first, with each one's state
// and source. ?env=<slug> reads them as that env sees them.
func (h *H) Releases() Endpoint {
	return Get(func(c *echo.Context) ([]ReleaseRow, error) {
		ctx, stack := rc(c), stackID(c)
		rs, err := h.Orch.Releases(ctx, stack)
		if err != nil {
			return nil, err
		}
		envID := ""
		if slug := c.QueryParam("env"); slug != "" {
			es, err := h.Orch.Ladder(ctx, stack)
			if err != nil {
				return nil, err
			}
			i := slices.IndexFunc(es, func(e service.Environment) bool { return e.Slug == slug })
			if i < 0 {
				return nil, errs.Invalidf("env", "no environment %q in this stack", slug)
			}
			envID = es[i].ID
		}
		w, err := h.Orch.ReleaseHistory(ctx, stack, envID)
		if err != nil {
			return nil, err
		}
		names := map[string]string{}
		for _, e := range w.Envs {
			names[e.ID] = e.Name
		}
		byID := map[string]service.WindowRow{}
		for _, r := range w.Rows {
			if r.Kind == service.RowRelease {
				byID[r.ID] = r
			}
		}
		out := make([]ReleaseRow, len(rs))
		for i, r := range rs {
			row := byID[r.ID]
			var runs []string
			for _, id := range row.Runs {
				runs = append(runs, names[id])
			}
			out[i] = ReleaseRow{Release: r, Source: service.SourceKey(r.CreatedBy), State: row.State, RunsIn: strings.Join(runs, ", ")}
		}
		return paged[ReleaseRow](c)(out, nil)
	}).Paged()
}

func (h *H) Release() Endpoint {
	return Get(func(c *echo.Context) (ReleaseOut, error) {
		r, pins, err := h.Orch.Release(rc(c), c.Param("release"))
		return ReleaseOut{r, pins}, err
	})
}

// PlanPromote is the dry run; its blockers are the ones Promote and
// Rollback refuse with (B2, B20).
func (h *H) PlanPromote() Endpoint {
	return Get(func(c *echo.Context) (service.PromotePlan, error) {
		return h.Orch.PlanPromote(rc(c), middleware.Principal(c), envID(c), c.Param("release"))
	})
}

// PromoteIn is a promote's optional body: the plan's secret removal rows
// (Change.Key) to apply; unticked ones stay.
type PromoteIn struct {
	Ticked []string `json:"ticked"`
	// Confirm is the opens_code of the plan, when it turns private sites public.
	Confirm string `json:"confirm,omitempty"`
}

func (PromoteIn) BodyOptional() {}

func (h *H) Promote() Endpoint {
	return h.asks(Job(func(c *echo.Context, in PromoteIn) (service.Job, error) {
		return h.Orch.PromoteTicked(rc(c), middleware.Principal(c), envID(c), c.Param("release"), in.Ticked, in.Confirm)
	}))
}

func (h *H) PlanPromoteMove() Endpoint {
	return Get(func(c *echo.Context) (service.PromoteMovePlan, error) {
		return h.Orch.PlanPromoteMove(rc(c), middleware.Principal(c), service.PromoteMoveReview{
			EnvID: envID(c), ReleaseID: c.Param("release"),
			DestinationID: c.QueryParam("destination_id"), KeepDNS: c.QueryParam("keep_dns") == "true",
		})
	}).Q("destination_id", "keep_dns").Describe("Reviews one environment's placement move and pinned release. The same confirmation covers its volumes, backup destination, DNS choice and release changes.")
}

type PromoteMoveIn struct {
	DestinationID string   `json:"destination_id,omitempty"`
	KeepDNS       bool     `json:"keep_dns,omitempty"`
	Review        string   `json:"review"`
	Ticked        []string `json:"ticked,omitempty"`
}

func (h *H) StartPromoteMove() Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in PromoteMoveIn) (EnvMoveStartOut, error) {
		j, err := h.Orch.StartPromoteMove(rc(c), middleware.Principal(c), service.PromoteMoveReview{
			EnvID: envID(c), ReleaseID: c.Param("release"), DestinationID: in.DestinationID,
			KeepDNS: in.KeepDNS, Review: in.Review, Ticked: in.Ticked,
		})
		return EnvMoveStartOut{MoveID: j.OperationID, JobID: j.ID}, err
	}).Idempotent().Describe("Starts one reviewed move and promote. Follow move_id through the environment's backup-move status, including the release job and its result.")
}

func (h *H) Rollback() Endpoint {
	return h.asks(Job(func(c *echo.Context, in PromoteIn) (service.Job, error) {
		return h.Orch.PromoteTicked(rc(c), middleware.Principal(c), envID(c), c.Param("release"), nil, in.Confirm) // Rollback is Promote
	}))
}

// PlanEnvSync is the dry run of syncing the env from :from (a slug in the
// stack); drop is a comma list of tagged slugs left out.
func (h *H) PlanEnvSync() Endpoint {
	return Get(func(c *echo.Context) (service.EnvSyncPlan, error) {
		var drop []string
		for _, s := range strings.Split(c.QueryParam("drop"), ",") {
			if s = strings.TrimSpace(s); s != "" {
				drop = append(drop, s)
			}
		}
		return h.Orch.PlanEnvSync(rc(c), envID(c), c.Param("from"), drop)
	}).Q("drop")
}

func (h *H) EnvSync() Endpoint {
	return Job(func(c *echo.Context, in SyncIn) (service.Job, error) {
		return h.Orch.EnvSync(rc(c), envID(c), c.Param("from"), in.Keep, in.Sig)
	})
}

func (h *H) EnvNetwork() Endpoint {
	return Get(func(c *echo.Context) (service.NetworkUpgrade, error) {
		return h.Orch.EnvNetwork(rc(c), envID(c))
	})
}

func (h *H) UpgradeEnvNetwork() Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, _ None) ([]service.Redeploy, error) {
		return h.Orch.UpgradeEnvNetworks(rc(c), middleware.Principal(c), envID(c))
	})
}

// ---- envs ----

// EnvOut is an env as the API shows it: its placement by name, and no node
// (D3: where a placement runs is for admins, on the node routes).
type EnvOut struct {
	service.Environment
	NodeID    string `json:"node_id,omitempty"` // shadows the row's; never set
	Placement string `json:"placement"`         // "" = none yet
}

// envOut wraps a service answer: h.envOut(c)(h.Orch.X(...)).
func (h *H) envOut(c *echo.Context) func(service.Environment, error) (EnvOut, error) {
	return func(e service.Environment, err error) (EnvOut, error) {
		return EnvOut{Environment: e, Placement: h.Orch.PlacementName(rc(c), e.PlacementID)}, err
	}
}

func (h *H) envOuts(c *echo.Context, es []service.Environment, err error) ([]EnvOut, error) {
	out := make([]EnvOut, 0, len(es))
	for _, e := range es {
		o, _ := h.envOut(c)(e, nil)
		out = append(out, o)
	}
	return out, err
}

func (h *H) Envs() Endpoint {
	return Get(func(c *echo.Context) ([]EnvOut, error) {
		es, err := h.Orch.Envs(rc(c), stackID(c))
		return h.envOuts(c, es, err)
	})
}

func (h *H) Ladder() Endpoint {
	return Get(func(c *echo.Context) ([]EnvOut, error) {
		es, err := h.Orch.Ladder(rc(c), stackID(c))
		return h.envOuts(c, es, err)
	})
}

func (h *H) CreateEnv() Endpoint {
	return JSON(201, func(c *echo.Context, in EnvIn) (EnvOut, error) {
		if in.Type != "ephemeral" {
			if err := h.Orch.JoinsLockedTier(rc(c), middleware.Principal(c), stackID(c), in.Name, ""); err != nil {
				return EnvOut{}, err
			}
		}
		placementID := ""
		if in.Placement != "" {
			var err error
			if placementID, err = h.Orch.PlacementForNewEnv(rc(c), middleware.Principal(c), stackID(c), in.Placement); err != nil {
				return EnvOut{}, err
			}
		}
		return h.envOut(c)(h.Orch.CreateEnv(rc(c), stackID(c), in.Name, service.EnvSpec{
			PlacementID: placementID,
			Type:        in.Type,
			Base:        in.Base,
			Color:       in.Color,
			FromKind:    in.FromKind,
			FromBranch:  in.FromBranch,
			Auto:        in.Auto,
		}))
	})
}

func (h *H) ReorderEnvs() Endpoint {
	return Done(func(c *echo.Context, in SlugsIn) error {
		envs, err := h.Orch.Envs(rc(c), stackID(c))
		if err != nil {
			return err
		}
		byslug := make(map[string]string, len(envs))
		for _, e := range envs {
			byslug[e.Slug] = e.ID
		}
		ids := make([]string, 0, len(in.Slugs))
		for _, s := range in.Slugs {
			id, ok := byslug[s]
			if !ok {
				return errs.Invalidf("slugs", "no environment %s", s)
			}
			ids = append(ids, id)
		}
		return h.Orch.ReorderEnvs(rc(c), stackID(c), ids)
	})
}

func (h *H) GetEnv() Endpoint {
	return Get(func(c *echo.Context) (EnvOut, error) { return h.envOut(c)(*scope(c).Env, nil) })
}

// Traffic is the env's tile-to-tile lanes at the last sample.
func (h *H) Traffic() Endpoint {
	return Get(func(c *echo.Context) ([]service.Edge, error) { return list(h.Orch.Traffic(rc(c), envID(c))) })
}

// EnvPatch is the fields of an env that PATCH changes; a field left out
// stays. They apply in order: name, colour, lock.
type EnvPatch struct {
	Name   *string `json:"name,omitempty"`
	Color  *string `json:"color,omitempty"`
	Locked *bool   `json:"locked,omitempty"`
	// Confirm is the code of the 409 that listed what a rename flips or moves.
	Confirm string `json:"confirm,omitempty"`
}

func (h *H) UpdateEnv() Endpoint {
	return h.asks(JSON(200, func(c *echo.Context, in EnvPatch) (EnvOut, error) {
		e := *scope(c).Env
		var err error
		if in.Name != nil {
			if e.Type == "static" {
				if err := h.Orch.JoinsLockedTier(rc(c), middleware.Principal(c), e.StackID, *in.Name, e.Slug); err != nil {
					return h.envOut(c)(e, err)
				}
			}
			if e, _, _, err = h.Orch.RenameEnvMove(rc(c), middleware.Principal(c), envID(c), *in.Name, in.Confirm); err != nil { // the panel shows stack file warnings
				return h.envOut(c)(e, err)
			}
		}
		if in.Color != nil {
			if e, err = h.Orch.SetEnvColor(rc(c), envID(c), *in.Color); err != nil {
				return h.envOut(c)(e, err)
			}
		}
		if in.Locked != nil {
			e, err = h.Orch.SetEnvLock(rc(c), envID(c), *in.Locked)
		}
		return h.envOut(c)(e, err)
	}))
}

func (h *H) SetEnvFrom() Endpoint {
	return JSON(200, func(c *echo.Context, in FromIn) (EnvOut, error) {
		return h.envOut(c)(h.Orch.SetEnvFrom(rc(c), envID(c), in.Kind, in.Branch, in.Auto))
	})
}

func (h *H) SetEnvSettings() Endpoint {
	return JSON(200, func(c *echo.Context, in Blob) (EnvOut, error) {
		return h.envOut(c)(h.Orch.SetEnvSettings(rc(c), envID(c), string(in)))
	}).Describe("A settings rung: a JSON object of knob names to values, checked by the service (GET /settings lists the knobs).")
}

func (h *H) DeleteEnv() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.DeleteEnv(rc(c), envID(c)) }).Describe(
		"Deletes the environment row at once (204), refused with 409 while it has tiles; a tile is removed by DELETE on the tile, which queues a job (202).")
}
