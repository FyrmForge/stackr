package v1

import (
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// RetryEnvMove (owner) takes a move that did not finish up again.
func (h *H) RetryEnvMove() Endpoint {
	return Job(func(c *echo.Context, _ None) (service.Job, error) {
		return h.Orch.RetryEnvMove(rc(c), middleware.Principal(c), envID(c))
	})
}

// StartOldCopyIn confirms with the env's slug and the id of the copy back the
// caller saw (EnvCopyBack's back_id).
type StartOldCopyIn struct {
	Confirm string `json:"confirm"`
	BackID  string `json:"back_id"`
}

// StartOldCopy (owner) starts the env from the old node's data when a copy back
// cannot finish; what the new node wrote since is lost.
func (h *H) StartOldCopy() Endpoint {
	return Job(func(c *echo.Context, in StartOldCopyIn) (service.Job, error) {
		return h.Orch.StartOldCopy(rc(c), middleware.Principal(c), envID(c), in.Confirm, in.BackID)
	})
}

// CopyBackOut is what a failed move's copy back says: since when the new
// node's changes are lost if the old copy starts. Reasons are in placement words.
type CopyBackOut struct {
	Held    bool      `json:"held"`
	BackID  string    `json:"back_id,omitempty"`
	Phase   string    `json:"phase,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Problem string    `json:"problem,omitempty"`
	Since   time.Time `json:"since,omitempty"`
	Partial bool      `json:"partial,omitempty"`
	Running bool      `json:"running,omitempty"`
}

// EnvCopyBack is the env's copy back, held:false when there is none.
func (h *H) EnvCopyBack() Endpoint {
	return Get(func(c *echo.Context) (CopyBackOut, error) {
		cb, err := h.Orch.EnvCopyBack(rc(c), envID(c))
		if err != nil || cb == nil {
			return CopyBackOut{}, err
		}
		return CopyBackOut{
			Held: true, BackID: cb.MoveID, Phase: cb.Phase, Reason: h.Orch.PlacementWording(rc(c), cb.Reason),
			Problem: h.Orch.PlacementWording(rc(c), cb.Problem), Since: cb.Since, Partial: cb.Partial, Running: cb.Running,
		}, nil
	})
}

// PromoteMoveStatus is the newest Move and promote of the env and release.
func (h *H) PromoteMoveStatus() Endpoint {
	return Get(func(c *echo.Context) (service.PromoteMoveStatus, error) {
		s, err := h.Orch.PromoteMoveStatus(rc(c), envID(c), c.Param("release"))
		if err == nil && s == nil {
			err = errs.ErrNotFound
		}
		if s == nil {
			return service.PromoteMoveStatus{}, err
		}
		return *s, err
	})
}
