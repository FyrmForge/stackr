package placement

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	ui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/FyrmForge/stackr/internal/web/render"
)

func backupMoveForm(c *echo.Context) service.BackupEnvMoveReview {
	return service.BackupEnvMoveReview{
		EnvID: middleware.ScopeOf(c).Env.ID, Placement: c.FormValue("placement"),
		DestinationID: c.FormValue("destination_id"), KeepDNS: c.FormValue("keep_dns") == "true",
		Review: c.FormValue("review"),
	}
}

// POST <base>/move/review reads the plan for the chosen options without moving.
func (h *handler) ReviewBackupMove(c *echo.Context) error {
	return h.reviewBackupMove(c, backupMoveForm(c))
}

func (h *handler) backupMoveRefusal(c *echo.Context, err error) error {
	msg, ok := render.Refusal(err)
	if !ok {
		return middleware.HTTPError(err)
	}
	v, err := h.build(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v.Error, v.Selection = msg, c.FormValue("placement")
	return respond.HTML(c, http.StatusUnprocessableEntity, ui.Placement(v))
}

func (h *handler) reviewBackupMove(c *echo.Context, req service.BackupEnvMoveReview) error {
	plan, err := h.orch.PlanBackupEnvMove(c.Request().Context(), middleware.Principal(c), req)
	if err != nil {
		return h.backupMoveRefusal(c, err)
	}
	vals := map[string]string{
		"placement": plan.Placement, "destination_id": plan.DestinationID,
		"keep_dns": strconv.FormatBool(plan.KeepDNS), "review": plan.Review,
	}
	w := ui.BackupMoveReview{
		Env: middleware.ScopeOf(c).Env.Name, From: plan.FromPlacement, To: plan.ToPlacement,
		Destination: plan.DestinationLabel, Volumes: plan.Volumes, Action: base(c) + "/move/start",
		Vals: confirmVals(vals, ui.DNSView{}),
	}
	// The choice itself is part of the review. Switching it reads and shows a
	// fresh plan before the confirmation can be submitted.
	dns := h.dnsView(c, plan.DNS)
	dns.CheckAction, dns.FixedManaged = "", true
	if len(dns.Managed) > 0 {
		w.ChangeDNS = base(c) + "/move/review"
		vals["keep_dns"] = strconv.FormatBool(!plan.KeepDNS)
		delete(vals, "review")
		w.DNSVals = confirmVals(vals, ui.DNSView{})
		w.DNSChoice = "Review without changing managed DNS"
		if plan.KeepDNS {
			w.DNSChoice = "Review with managed DNS updated"
			for _, host := range dns.Managed {
				dns.Held = append(dns.Held, ui.DNSHost{Host: host.Host, Note: "Stackr will leave this record unchanged."})
			}
			dns.Managed = nil
		}
	}
	w.DNS = dns
	v, err := h.build(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v.Move = ui.ReviewBackupMove(w)
	return respond.HTML(c, http.StatusOK, ui.Placement(v))
}

// POST <base>/move/start queues the move bound to the reviewed plan.
func (h *handler) StartBackupMove(c *echo.Context) error {
	req := backupMoveForm(c)
	if _, err := h.orch.StartBackupEnvMove(c.Request().Context(), middleware.Principal(c), req); err != nil {
		return h.backupMoveRefusal(c, err)
	}
	s := middleware.ScopeOf(c)
	q := url.Values{"drawer": {"env:" + s.Env.ID}, "tab": {"moving"}}
	return respond.Redirect(c, envURL(s)+"?"+q.Encode())
}

// POST <base>/move/cancel releases the queue only if the source is untouched.
func (h *handler) CancelBackupMove(c *echo.Context) error {
	s := middleware.ScopeOf(c)
	err := h.orch.CancelBackupEnvMove(c.Request().Context(), middleware.Principal(c), s.Env.ID, c.FormValue("move_id"), c.FormValue("job_id"))
	if err != nil {
		if msg, ok := render.Refusal(err); ok {
			return h.showProgress(c, http.StatusUnprocessableEntity, msg)
		}
		return middleware.HTTPError(err)
	}
	return h.showProgress(c, http.StatusOK, "")
}

// POST <base>/move/recover queues the admin's confirmed recovery.
func (h *handler) RecoverBackupMove(c *echo.Context) error {
	s := middleware.ScopeOf(c)
	in := service.BackupMoveRecovery{
		MoveID: c.FormValue("move_id"), JobID: c.FormValue("job_id"), Step: c.FormValue("step"),
		Action: service.BackupMoveRecoveryAction(c.FormValue("action")), Confirmed: c.FormValue("confirmed") == "true", Review: c.FormValue("review"),
	}
	if _, err := h.orch.RecoverBackupEnvMove(c.Request().Context(), middleware.Principal(c), s.Env.ID, in); err != nil {
		if msg, ok := render.Refusal(err); ok {
			return h.showProgress(c, http.StatusUnprocessableEntity, msg)
		}
		return middleware.HTTPError(err)
	}
	return h.showProgress(c, http.StatusOK, "")
}

// GET <base>/move/repair-review reviews the missing replicas of the approved release.
func (h *handler) ReviewBackupMoveRepair(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	moveID := c.QueryParam("move_id")
	plan, err := h.orch.PlanBackupMoveRepair(c.Request().Context(), middleware.Principal(c), middleware.ScopeOf(c).Env.ID, moveID)
	if err != nil {
		if msg, ok := render.Refusal(err); ok {
			return respond.HTML(c, http.StatusUnprocessableEntity, ui.MoveRepairReview(ui.MoveRepairView{
				Refusal: msg, ProgressURL: render.MoveStatusURL(base(c), moveID),
			}))
		}
		return middleware.HTTPError(err)
	}
	release := plan.ReleaseID
	if plan.ReleaseNumber > 0 {
		release = strconv.Itoa(plan.ReleaseNumber)
	}
	v := ui.MoveRepairView{
		Action: base(c) + "/move/recover", Target: plan.Target, Release: release,
		ReviewURL: moveRepairURL(c, plan.MoveID),
		Values: confirmVals(map[string]string{
			"move_id": plan.MoveID, "job_id": plan.JobID, "step": plan.Step, "review": plan.Review,
			"action": string(service.BackupMoveRepair), "confirmed": "true",
		}, ui.DNSView{}),
	}
	for _, slot := range plan.Slots {
		var ordinals []string
		for _, ordinal := range slot.Ordinals {
			ordinals = append(ordinals, strconv.Itoa(ordinal))
		}
		v.Tiles = append(v.Tiles, ui.MoveRepairTile{Tile: slot.Tile, Replicas: strings.Join(ordinals, ", ")})
	}
	return respond.HTML(c, http.StatusOK, ui.MoveRepairReview(v))
}

// GET <base>/move/archive-release reviews the exact recovery archives.
func (h *handler) ReviewMoveArchiveRelease(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	s := middleware.ScopeOf(c)
	plan, err := h.orch.PlanMoveArchiveRelease(c.Request().Context(), middleware.Principal(c), s.Env.ID, c.QueryParam("move_id"))
	if err != nil {
		if msg, ok := render.Refusal(err); ok {
			return respond.HTML(c, http.StatusUnprocessableEntity, ui.ArchiveReleaseReview(ui.ArchiveReleaseView{Refusal: msg}))
		}
		return middleware.HTTPError(err)
	}
	v := ui.ArchiveReleaseView{Action: base(c) + "/move/archive-release", MoveID: plan.MoveID,
		Review: plan.Review, ViewMoveID: c.QueryParam("view_move_id")}
	for _, row := range plan.Archives {
		v.Archives = append(v.Archives, ui.ArchiveReleaseLine{RunID: row.RunID, Volume: row.Volume, Destination: row.Destination})
	}
	return respond.HTML(c, http.StatusOK, ui.ArchiveReleaseReview(v))
}

// POST <base>/move/archive-release releases archive protection after confirmation.
func (h *handler) ReleaseMoveArchives(c *echo.Context) error {
	s := middleware.ScopeOf(c)
	in := service.ConfirmMoveArchiveRelease{
		MoveID: c.FormValue("move_id"), Review: c.FormValue("review"), Confirmed: c.FormValue("confirmed") == "true",
	}
	viewMoveID := c.FormValue("view_move_id")
	if err := h.orch.ReleaseMoveArchives(c.Request().Context(), middleware.Principal(c), s.Env.ID, in); err != nil {
		if msg, ok := render.Refusal(err); ok {
			return h.showMoveProgress(c, http.StatusUnprocessableEntity, msg, viewMoveID)
		}
		return middleware.HTTPError(err)
	}
	return h.showMoveProgress(c, http.StatusOK, "", viewMoveID)
}

func moveRepairURL(c *echo.Context, moveID string) string {
	return base(c) + "/move/repair-review?" + url.Values{"move_id": {moveID}}.Encode()
}

func (h *handler) showProgress(c *echo.Context, status int, refusal string) error {
	id := c.QueryParam("move_id")
	if id == "" && c.Request().Method == http.MethodPost {
		id = c.FormValue("move_id")
	}
	return h.showMoveProgress(c, status, refusal, id)
}

func (h *handler) showMoveProgress(c *echo.Context, status int, refusal, id string) error {
	ms, err := h.moveStatus(c.Request().Context(), middleware.ScopeOf(c).Env.ID, id)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if ms == nil {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	v := moveProgress(c, ms, middleware.Principal(c), id)
	v.Stream, v.Refusal = base(c)+"/move/events?"+url.Values{"view": {"progress"}, "move_id": {id}}.Encode(), refusal
	return respond.HTML(c, status, ui.Progress(v))
}

func (h *handler) moveStatus(ctx context.Context, envID, moveID string) (*service.MoveStatus, error) {
	if moveID != "" {
		return h.orch.BackupEnvMoveStatus(ctx, envID, moveID)
	}
	return h.orch.EnvMoveStatus(ctx, envID)
}

func moveProgress(c *echo.Context, ms *service.MoveStatus, viewer *service.Principal, viewMoveID string) ui.ProgressView {
	if ms == nil {
		return ui.ProgressView{}
	}
	s := middleware.ScopeOf(c)
	r := authz.Resource{OrgID: s.Org.ID, StackID: s.Stack.ID}
	v := ui.ProgressView{
		Env: s.Env.Name, Started: ms.Move.StartedAt,
		State: ms.Move.Phase, Error: ms.Move.Error, Active: ms.Active, BackupMove: ms.BackupMove,
		From: ms.FromPlacement, To: ms.ToPlacement, TargetMayWrite: ms.TargetMayWrite, SourceTouched: ms.SourceTouched,
		Recovering: ms.Recovering, Repairing: ms.Repairing, SourceRetained: ms.SourceRetained,
		Cancelled: ms.Cancelled,
	}
	if ms.BackupMove {
		v.Error = ms.FailureReason
	}
	if !ms.BackupMove && viewer.Access.Admin {
		v.From, v.To = ms.From, ms.To
	}
	if ms.NeedsAttention {
		v.State = "needs_attention"
	}
	canReadJobs := authz.Can(viewer.Access, "deployment.read", r) == nil
	jobBase := render.EnvURL(c) + "/-/jobs/"
	if ms.JobID != "" && canReadJobs {
		v.JobURL = jobBase + ms.JobID
	}
	if p := ms.Promotion; p != nil {
		v.Promotion = true
		label := "The approved release"
		if p.Number != 0 {
			label = "Release " + strconv.Itoa(p.Number)
		}
		switch p.State {
		case "running":
			v.PromotionStatus = "Promoting " + strings.ToLower(label) + "."
		case "applied":
			v.PromotionStatus = label + " was promoted."
		case "needs_attention":
			v.PromotionStatus = label + " needs attention."
		case "not_applied":
			v.PromotionStatus = label + " was not promoted."
		default:
			v.PromotionStatus = label + " will promote after the move."
		}
		if p.JobID != "" && p.JobID != ms.JobID && canReadJobs {
			v.PromotionJobURL = jobBase + p.JobID
		}
	}
	if ms.CanCancel && authz.Can(viewer.Access, write, r) == nil {
		v.Cancel = base(c) + "/move/cancel"
		v.MoveID, v.JobID = ms.Move.ID, ms.JobID
		v.CancelLabel = "Cancel move"
		if v.Promotion {
			v.CancelLabel = "Cancel move and promote"
		}
	}
	canRecover := authz.Can(viewer.Access, "env.move.recover", r) == nil
	if canRecover {
		v.RecoveryReason = ms.RecoveryReason
		for _, row := range ms.ArchiveHistory {
			v.Archives = append(v.Archives, moveArchiveLine(c, row, viewMoveID))
		}
		if ms.Archive != nil && !slices.ContainsFunc(ms.ArchiveHistory, func(row service.MoveArchiveStatus) bool {
			return row.MoveID == ms.Archive.MoveID
		}) {
			v.Archives = append([]ui.MoveArchiveLine{moveArchiveLine(c, *ms.Archive, viewMoveID)}, v.Archives...)
		}
	}
	if ms.RecoveryAction == service.BackupMoveRepair && canRecover {
		v.Repair = moveRepairURL(c, ms.Move.ID)
	} else if ms.RecoveryAction != "" && canRecover {
		v.Recover = base(c) + "/move/recover"
		v.MoveID, v.JobID, v.MoveStep = ms.Move.ID, ms.JobID, ms.MoveStep
		v.RecoveryAction = string(ms.RecoveryAction)
		if ms.RecoveryAction == service.BackupMoveKeepTarget {
			v.RecoveryLabel = "Verify and keep the destination"
		} else {
			v.RecoveryLabel = "Verify and continue the move"
		}
	}
	for _, st := range ms.Steps {
		if !viewer.Access.Admin && !ms.BackupMove && strings.HasPrefix(st.Label, "Start on ") {
			st.Label = "Start on the destination"
		}
		if ms.BackupMove && st.State == "failed" {
			st.Detail = ""
		}
		v.Steps = append(v.Steps, ui.StepView{Label: st.Label, State: st.State, Detail: st.Detail})
		if v.CurrentStep == "" && ms.Active && st.State != "done" {
			v.CurrentStep = st.Label
		}
	}
	for _, item := range ms.Cleanup {
		v.Cleanup = append(v.Cleanup, ui.MoveCleanupLine{Kind: item.Kind, Name: item.Name, Status: item.Status})
	}
	return v
}

func moveArchiveLine(c *echo.Context, row service.MoveArchiveStatus, viewMoveID string) ui.MoveArchiveLine {
	v := ui.MoveArchiveLine{MoveID: row.MoveID, Started: row.StartedAt, Protection: "Protected"}
	if row.ReleasedAt != nil {
		v.Protection = "Protection released"
	}
	if row.CanReview {
		query := url.Values{"move_id": {row.MoveID}}
		if viewMoveID != "" {
			query.Set("view_move_id", viewMoveID)
		}
		v.ReviewURL = base(c) + "/move/archive-release?" + query.Encode()
	}
	return v
}

// GET <base>/move/events follows the environment's current move.
func (h *handler) MoveEvents(c *echo.Context) error {
	s := middleware.ScopeOf(c)
	p := middleware.Principal(c)
	resource := authz.Resource{OrgID: s.Org.ID, StackID: s.Stack.ID}
	cookie, _ := c.Cookie(h.orch.Sessions().CookieName())
	mode, seen := c.QueryParam("view"), c.QueryParam("seen")
	moveID, releaseID := c.QueryParam("move_id"), c.QueryParam("release")
	pinAccess, logAccess := authz.Can(p.Access, write, resource) == nil, authz.Can(p.Access, "deployment.read", resource) == nil
	var previous stream.HTML
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if cookie != nil {
			session, err := h.orch.Sessions().ValidateSession(ctx, cookie.Value)
			if err != nil || session == nil {
				return nil, stream.ErrEnd
			}
		}
		viewer, err := h.orch.SessionPrincipal(ctx, p.User.ID)
		if err != nil || authz.Can(viewer.Access, "org.read", resource) != nil {
			return nil, stream.ErrEnd
		}
		if mode == "promotion" {
			ms, err := h.orch.ReleaseMoveStatus(ctx, s.Env.ID, releaseID)
			if err != nil || ms == nil || ms.Move.ID == seen {
				return nil, err
			}
			seen = ms.Move.ID
			return []stream.Msg{{Name: "promotion", Body: "changed"}}, nil
		}
		ms, err := h.moveStatus(ctx, s.Env.ID, moveID)
		if err != nil {
			return nil, err
		}
		if mode == "placement" {
			current, err := h.orch.Resolve(ctx, s.Org.Slug, s.Stack.Slug, s.Env.Slug, "")
			if err != nil || current.Env == nil || current.Env.ID != s.Env.ID {
				return nil, stream.ErrEnd
			}
			revision := render.PlacementMoveRevision(current.Env.PlacementID, ms)
			pin := authz.Can(viewer.Access, write, resource) == nil
			log := authz.Can(viewer.Access, "deployment.read", resource) == nil
			if revision == seen && pin == pinAccess && log == logAccess {
				return nil, nil
			}
			seen, pinAccess, logAccess = revision, pin, log
			return []stream.Msg{{Name: "placement", Body: "changed"}}, nil
		}
		if ms == nil {
			return nil, stream.ErrEnd
		}
		v := moveProgress(c, ms, viewer, moveID)
		body, err := render.Event(ctx, ui.ProgressBody(v))
		if body == previous || err != nil {
			return nil, err
		}
		previous = body
		return []stream.Msg{{Name: "move", Body: body}}, nil
	})
}
