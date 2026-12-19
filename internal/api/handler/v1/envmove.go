package v1

import (
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

type EnvMovePlanIn struct {
	Placement     string `json:"placement"`
	DestinationID string `json:"destination_id,omitempty"`
	KeepDNS       bool   `json:"keep_dns,omitempty"`
}

func (in EnvMovePlanIn) review(c *echo.Context) service.BackupEnvMoveReview {
	return service.BackupEnvMoveReview{
		EnvID: envID(c), Placement: in.Placement, DestinationID: in.DestinationID, KeepDNS: in.KeepDNS,
	}
}

type EnvMoveStartIn struct {
	EnvMovePlanIn
	Review string `json:"review"`
}

type EnvMoveStartOut struct {
	MoveID string `json:"move_id"`
	JobID  string `json:"job_id"`
}

type EnvMoveCancelIn struct {
	MoveID string `json:"move_id"`
	JobID  string `json:"job_id"`
}

type EnvBackupMoveOut struct {
	MoveID         string                           `json:"move_id"`
	JobID          string                           `json:"job_id"`
	Path           string                           `json:"path"`
	Phase          string                           `json:"phase"`
	FromPlacement  string                           `json:"from_placement"`
	ToPlacement    string                           `json:"to_placement"`
	FromNode       string                           `json:"from_node,omitempty"`
	ToNode         string                           `json:"to_node,omitempty"`
	Active         bool                             `json:"active"`
	NeedsAttention bool                             `json:"needs_attention"`
	SourceTouched  bool                             `json:"source_touched"`
	TargetMayWrite bool                             `json:"target_may_write"`
	CanCancel      bool                             `json:"can_cancel"`
	Step           string                           `json:"step"`
	Recovering     bool                             `json:"recovering"`
	Repairing      bool                             `json:"repairing"`
	SourceRetained bool                             `json:"source_retained"`
	RecoveryAction service.BackupMoveRecoveryAction `json:"recovery_action,omitempty"`
	RecoveryReason string                           `json:"recovery_reason,omitempty"`
	Promotion      *service.MovePromotionStatus     `json:"promotion,omitempty"`
	Error          string                           `json:"error,omitempty"`
	Steps          []MoveStepOut                    `json:"steps"`
	Cleanup        []service.MoveCleanupStatus      `json:"cleanup"`
	Archive        *service.MoveArchiveStatus       `json:"archive,omitempty"`
	ArchiveHistory []service.MoveArchiveStatus      `json:"archive_history,omitempty"`
}

func (h *H) PlanBackupEnvMove() Endpoint {
	return JSON(http.StatusOK, func(c *echo.Context, in EnvMovePlanIn) (service.BackupEnvMovePlan, error) {
		p, err := h.Orch.PlanBackupEnvMove(rc(c), middleware.Principal(c), in.review(c))
		if err == nil {
			p.DNS = h.Orch.CheckDNS(rc(c), p.DNS)
		}
		return p, err
	}).Describe("Reviews the target placement, backup destination, volumes and DNS for one environment. Send the returned placement, destination, DNS choice and review fingerprint to start this plan.")
}

func (h *H) StartBackupEnvMove() Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in EnvMoveStartIn) (EnvMoveStartOut, error) {
		review := in.EnvMovePlanIn.review(c)
		review.Review = in.Review
		j, err := h.Orch.StartBackupEnvMove(rc(c), middleware.Principal(c), review)
		return EnvMoveStartOut{MoveID: j.OperationID, JobID: j.ID}, err
	}).Idempotent().Describe("Starts an environment move from its approved plan. If the plan changed, review it again. Follow the returned move ID for progress across jobs.")
}

func (h *H) BackupEnvMoveStatus() Endpoint {
	return Get(func(c *echo.Context) (EnvBackupMoveOut, error) {
		s, err := h.Orch.BackupEnvMoveStatus(rc(c), envID(c), c.QueryParam("move_id"))
		if err != nil {
			return EnvBackupMoveOut{}, err
		}
		if s == nil {
			return EnvBackupMoveOut{}, errs.ErrNotFound
		}
		viewer := middleware.Principal(c).Access
		canRecover := authz.Can(viewer, "env.move.recover", authz.Resource{}) == nil
		out := envBackupMoveOut(s, viewer.Admin)
		if canRecover {
			out.RecoveryAction = s.RecoveryAction
			out.RecoveryReason = s.RecoveryReason
			out.Archive, out.ArchiveHistory = s.Archive, s.ArchiveHistory
		}
		return out, nil
	}).Q("move_id").Describe("Shows the latest backup move or the specified move in this environment. Only server administrators see node names.")
}

func (h *H) PlanBackupMoveRepair() Endpoint {
	return Get(func(c *echo.Context) (service.BackupMoveRepairPlan, error) {
		c.Response().Header().Set("Cache-Control", "no-store")
		return h.Orch.PlanBackupMoveRepair(rc(c), middleware.Principal(c), envID(c), c.QueryParam("move_id"))
	}).Q("move_id").Describe("Reviews the exact missing replicas of the approved release on the destination. Only a server administrator can review this repair.")
}

func (h *H) CancelBackupEnvMove() Endpoint {
	return JSON(http.StatusNoContent, func(c *echo.Context, in EnvMoveCancelIn) (None, error) {
		return None{}, h.Orch.CancelBackupEnvMove(rc(c), middleware.Principal(c), envID(c), in.MoveID, in.JobID)
	}).Idempotent().Describe("Cancels a move whose source is still untouched. Send both IDs from the move's current status. A changed or unsafe move is refused.")
}

func (h *H) RecoverBackupEnvMove() Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in service.BackupMoveRecovery) (EnvMoveStartOut, error) {
		j, err := h.Orch.RecoverBackupEnvMove(rc(c), middleware.Principal(c), envID(c), in)
		return EnvMoveStartOut{MoveID: j.OperationID, JobID: j.ID}, err
	}).Idempotent().Describe("Server administrators can confirm the recovery action from move status after inspecting both nodes and the last job. Provide the current move ID, job ID, step and action. A promotion repair also requires the current repair review fingerprint. Recovery keeps the remaining source data and backups.")
}

func (h *H) PlanMoveArchiveRelease() Endpoint {
	return Get(func(c *echo.Context) (service.MoveArchiveReleasePlan, error) {
		c.Response().Header().Set("Cache-Control", "no-store")
		return h.Orch.PlanMoveArchiveRelease(rc(c), middleware.Principal(c), envID(c), c.QueryParam("move_id"))
	}).Q("move_id").Describe("Reviews the exact recovery archives of one verified move whose source cleanup is complete.")
}

func (h *H) ReleaseMoveArchives() Endpoint {
	return Done(func(c *echo.Context, in service.ConfirmMoveArchiveRelease) error {
		return h.Orch.ReleaseMoveArchives(rc(c), middleware.Principal(c), envID(c), in)
	}).Describe("Releases protection for only the reviewed archives. It does not delete them or schedule deletion. Later destination cleanup can delete them, and changing the destination or its archive key can make them inaccessible.")
}

func envBackupMoveOut(s *service.MoveStatus, admin bool) EnvBackupMoveOut {
	out := EnvBackupMoveOut{
		MoveID: s.Move.ID, JobID: s.JobID, Path: s.Path, Phase: s.Move.Phase,
		FromPlacement: s.FromPlacement, ToPlacement: s.ToPlacement,
		Active: s.Active, NeedsAttention: s.NeedsAttention, SourceTouched: s.SourceTouched,
		TargetMayWrite: s.TargetMayWrite, CanCancel: s.CanCancel,
		Step: s.MoveStep, Recovering: s.Recovering, Repairing: s.Repairing, SourceRetained: s.SourceRetained, Promotion: s.Promotion,
		Error: s.FailureReason, Steps: make([]MoveStepOut, 0, len(s.Steps)),
		Cleanup: append([]service.MoveCleanupStatus{}, s.Cleanup...),
	}
	if admin {
		out.FromNode, out.ToNode = s.From, s.To
	}
	for _, st := range s.Steps {
		out.Steps = append(out.Steps, MoveStepOut{Label: st.Label, State: st.State, Detail: st.Detail})
	}
	return out
}
