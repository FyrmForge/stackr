package render

import (
	"net/url"
	"strconv"

	"github.com/FyrmForge/stackr/internal/service"
)

// MoveProgressURL keeps a particular move selected across a full page reload.
func MoveProgressURL(page, envID, moveID string) string {
	q := url.Values{"drawer": {"env:" + envID}, "tab": {"moving"}}
	if moveID != "" {
		q.Set("move_id", moveID)
	}
	return page + "?" + q.Encode()
}

// MoveStatusURL is the progress fragment for one move or the latest move.
func MoveStatusURL(base, moveID string) string {
	path := base + "/move/status"
	if moveID != "" {
		path += "?" + url.Values{"move_id": {moveID}}.Encode()
	}
	return path
}

// ReleaseMoveEvents follows creation of an operation for one release review.
func ReleaseMoveEvents(base, releaseID, seen string) string {
	q := url.Values{"view": {"promotion"}, "release": {releaseID}, "seen": {seen}}
	return base + "/move/events?" + q.Encode()
}

// PlacementMoveEvents follows the placement summary and its open Runs on row.
func PlacementMoveEvents(base, placementID string, status *service.MoveStatus) string {
	q := url.Values{"view": {"placement"}, "seen": {PlacementMoveRevision(placementID, status)}}
	return base + "/move/events?" + q.Encode()
}

// PlacementMoveRevision changes when the visible move gets another step or
// the environment changes its placement.
func PlacementMoveRevision(placementID string, status *service.MoveStatus) string {
	if status == nil {
		return placementID
	}
	return placementID + "/" + status.Move.ID + "/" + status.Move.Phase + "/" + status.JobID +
		"/" + strconv.FormatBool(status.CanCancel) + "/" + strconv.FormatBool(status.NeedsAttention) +
		"/" + strconv.FormatBool(status.Recovering) + "/" + strconv.FormatBool(status.SourceRetained)
}
