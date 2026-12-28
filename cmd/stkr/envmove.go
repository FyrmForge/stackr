package main

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func (a *app) envMove() *cobra.Command {
	var destination, previousReview string
	var keepDNS, planOnly bool
	c := waits(leaf("move <placement>", "env.backup-move-plan,env.backup-move-start,env.backup-move-status", "Review and move an environment through verified backups", exact(1),
		a.at(atEnv, func(c *cobra.Command, p string, args []string) error {
			path := p + "/backup-move"
			in := map[string]any{"placement": args[0]}
			if destination != "" {
				in["destination_id"] = destination
			}
			if keepDNS {
				in["keep_dns"] = true
			}
			plan, err := a.call(POST, path+"/plan", in)
			if err != nil {
				return err
			}
			m := asMap(plan)
			review, _ := m["review"].(string)
			if review == "" {
				return errors.New("the panel did not return a move review fingerprint")
			}
			if previousReview != "" && previousReview != review {
				return errors.New("the move plan changed; review it again with --plan")
			}
			if planOnly && a.json {
				return a.show(plan)
			}
			a.sayEnvMovePlan(m)
			if planOnly {
				a.say("Review %s", review)
				return nil
			}
			if err := a.confirm(fmt.Sprintf("Move %s to %s? Its workloads stop while Stackr backs up and restores its volumes.", scopeName(p), args[0])); err != nil {
				return err
			}
			body := map[string]any{"placement": m["placement"], "review": review}
			if id, _ := m["destination_id"].(string); id != "" {
				body["destination_id"] = id
			}
			if m["keep_dns"] == true {
				body["keep_dns"] = true
			}
			out, err := a.call(POST, path, body)
			if err != nil {
				return err
			}
			moveID, _ := asMap(out)["move_id"].(string)
			if moveID == "" {
				return errors.New("the panel did not return a move ID; check with stkr env move-status")
			}
			if nw, _ := c.Flags().GetBool("no-wait"); nw {
				return a.show(out, "move_id", "job_id")
			}
			return a.followEnvBackupMove(path, moveID, "")
		})))
	c.Example = "  stkr env move eu-prod --stack shop --env prod --plan\n  stkr env move eu-prod --stack shop --env prod --yes"
	c.Flags().StringVar(&destination, "destination", "", "backup destination ID (default: the panel's local backup store)")
	c.Flags().BoolVar(&keepDNS, "keep-dns", false, "leave managed DNS records as they are")
	c.Flags().BoolVar(&planOnly, "plan", false, "review without starting the move")
	c.Flags().StringVar(&previousReview, "review", "", "require the fingerprint from an earlier review")
	return c
}

func (a *app) sayEnvMovePlan(m map[string]any) {
	a.say("Move to %s", cell(m["placement"]))
	if from, _ := m["from_placement"].(string); from != "" {
		a.say("Current placement %s", from)
	}
	if dest, _ := m["destination_label"].(string); dest != "" {
		a.say("Backup destination %s", dest)
	} else if dest, _ := m["destination_id"].(string); dest != "" {
		a.say("Backup destination %s", dest)
	}
	if volumes := strs(m["volumes"]); len(volumes) > 0 {
		a.say("Volumes to back up and restore: %s", strings.Join(volumes, ", "))
	}
	if stays := strs(m["stays"]); len(stays) > 0 {
		a.say("Kept volumes stay on %s: %s.", cell(m["from_placement"]), strings.Join(stays, ", "))
	}
	a.sayMoveDNS(m)
	if m["keep_dns"] == true {
		a.say("Managed DNS stays unchanged.")
	}
}

func envBackupMovePath(path, id string) string {
	if id == "" {
		return path
	}
	return path + "?move_id=" + url.QueryEscape(id)
}

func (a *app) envMoveStatus() *cobra.Command {
	return leaf("move-status [move-id]", "env.backup-move-status", "Show an environment move and its backup retention", upTo(1),
		a.at(atEnv, func(_ *cobra.Command, p string, args []string) error {
			v, err := a.call(GET, envBackupMovePath(p+"/backup-move", optionalArg(args)), nil)
			if err != nil {
				return err
			}
			if a.json {
				return a.show(v)
			}
			a.sayEnvMoveStatus(asMap(v))
			return nil
		}))
}

func (a *app) envMoveCancel() *cobra.Command {
	return leaf("move-cancel [move-id]", "env.backup-move-status,env.backup-move-cancel", "Cancel an environment move before it touches the source", upTo(1),
		a.at(atEnv, func(_ *cobra.Command, p string, args []string) error {
			path := p + "/backup-move"
			v, err := a.call(GET, envBackupMovePath(path, optionalArg(args)), nil)
			if err != nil {
				return err
			}
			m := asMap(v)
			if m["can_cancel"] != true {
				return errors.New("this move cannot be safely cancelled; check with stkr env move-status")
			}
			id, _ := m["move_id"].(string)
			jobID, _ := m["job_id"].(string)
			if id == "" || jobID == "" || (len(args) == 1 && id != args[0]) {
				return errors.New("the panel did not return the expected move and job IDs")
			}
			if err := a.confirm(fmt.Sprintf("Cancel move %s and release this environment's pause?", id)); err != nil {
				return err
			}
			if _, err := a.call(POST, path+"/cancel", map[string]string{"move_id": id, "job_id": jobID}); err != nil {
				return err
			}
			if a.json {
				return a.show(map[string]string{"move_id": id, "phase": "rolled_back"})
			}
			a.say("Cancelled move %s", id)
			return nil
		}))
}

func (a *app) envMoveRecover() *cobra.Command {
	var planOnly bool
	var review string
	c := waits(leaf("move-recover [move-id]", "env.backup-move-status,env.backup-move-repair-plan,env.backup-move-recover", "Recover a paused environment move as a server administrator", upTo(1),
		a.at(atEnv, func(c *cobra.Command, p string, args []string) error {
			path := p + "/backup-move"
			v, err := a.call(GET, envBackupMovePath(path, optionalArg(args)), nil)
			if err != nil {
				return err
			}
			m := asMap(v)
			action, _ := m["recovery_action"].(string)
			if action != "resume" && action != "keep-target" && action != "repair-promotion" {
				if reason, _ := m["recovery_reason"].(string); reason != "" {
					return errors.New(reason)
				}
				return errors.New("the panel did not provide a recovery action for this move")
			}
			id, _ := m["move_id"].(string)
			jobID, _ := m["job_id"].(string)
			step, _ := m["step"].(string)
			if id == "" || jobID == "" || step == "" || (len(args) == 1 && id != args[0]) {
				return errors.New("the panel did not return the expected move, job and step")
			}
			body := map[string]any{"move_id": id, "job_id": jobID, "step": step, "action": action, "confirmed": true}
			label := "verify both nodes and continue the move"
			switch action {
			case "keep-target":
				label = "verify and keep the destination"
			case "repair-promotion":
				if a.yes && review == "" && !planOnly {
					return usage("release repair with --yes requires the fingerprint from --plan, supplied as --review")
				}
				p, err := a.call(GET, envBackupMovePath(path+"/repair-plan", id), nil)
				if err != nil {
					return err
				}
				repair := asMap(p)
				fingerprint, _ := repair["review"].(string)
				if repair["move_id"] != id || repair["job_id"] != jobID || repair["step"] != step || fingerprint == "" || len(asList(repair["slots"])) == 0 {
					return errors.New("the repair plan changed; review the current move again")
				}
				if review != "" && review != fingerprint {
					return errors.New("the repair plan changed since the supplied review")
				}
				if planOnly && a.json {
					return a.show(p)
				}
				a.sayMoveRepair(repair)
				if planOnly {
					return nil
				}
				body["review"] = fingerprint
				label = "start only the reviewed missing replicas and verify the release"
			}
			if action != "repair-promotion" && (planOnly || review != "") {
				return usage("--plan and --review apply only to a release repair")
			}
			if !a.json {
				a.sayEnvMoveStatus(m)
			}
			if err := a.confirm(fmt.Sprintf("Have you inspected both nodes and job %s and want Stackr to %s? Recovery preserves any remaining source data and backups.", jobID, label)); err != nil {
				return err
			}
			out, err := a.call(POST, path+"/recover", body)
			if err != nil {
				return err
			}
			if nw, _ := c.Flags().GetBool("no-wait"); nw {
				return a.show(out, "move_id", "job_id")
			}
			return a.followEnvBackupMove(path, id, "")
		})))
	c.Flags().BoolVar(&planOnly, "plan", false, "show the release repair review without starting it")
	c.Flags().StringVar(&review, "review", "", "fingerprint from --plan (required with --yes for a release repair)")
	return c
}

func (a *app) sayMoveRepair(repair map[string]any) {
	release := repair["release_number"]
	if release == nil || cell(release) == "0" {
		release = repair["release_id"]
	}
	a.say("Repair release %s on %s", cell(release), cell(repair["target"]))
	for _, v := range asList(repair["slots"]) {
		slot := asMap(v)
		var ordinals []string
		for _, ordinal := range asList(slot["ordinals"]) {
			ordinals = append(ordinals, cell(ordinal))
		}
		a.say("  %s · replicas %s", cell(slot["tile"]), strings.Join(ordinals, ", "))
	}
	a.say("Review %s", cell(repair["review"]))
}

func optionalArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func (a *app) sayEnvMoveStatus(m map[string]any) {
	a.say("%s  %s  %s", cell(m["move_id"]), cell(m["phase"]), cell(m["to_placement"]))
	for _, row := range asList(m["steps"]) {
		s := asMap(row)
		if detail, _ := s["detail"].(string); detail != "" {
			a.say("  %s  %s · %s", cell(s["state"]), cell(s["label"]), detail)
		} else {
			a.say("  %s  %s", cell(s["state"]), cell(s["label"]))
		}
	}
	for _, row := range asList(m["cleanup"]) {
		s := asMap(row)
		a.say("  %s  %s %s", cell(s["status"]), cell(s["kind"]), cell(s["name"]))
	}
	if m["needs_attention"] == true {
		a.say("The move needs attention. The environment remains paused.")
	}
	if m["repairing"] == true {
		a.say("Repairing the approved release. Deployment jobs remain paused.")
	} else if m["recovering"] == true {
		a.say("Checking recovery on both nodes. The environment remains paused.")
	}
	if reason, _ := m["recovery_reason"].(string); reason != "" {
		a.say("%s", reason)
	}
	archives := asList(m["archive_history"])
	if archive := asMap(m["archive"]); len(archive) != 0 && !slices.ContainsFunc(archives, func(row any) bool {
		return cell(asMap(row)["move_id"]) == cell(archive["move_id"])
	}) {
		archives = append([]any{archive}, archives...)
	}
	for _, row := range archives {
		status := asMap(row)
		id := cell(status["move_id"])
		state, _ := status["state"].(string)
		switch {
		case status["deleted_at"] != nil && (state == "" || state == "deleted"):
			a.say("Move %s: move backups deleted at %s", id, cell(status["deleted_at"]))
		case state == "expiring":
			a.say("Move %s: backup deletion in progress", id)
		case status["delete_after"] != nil && (state == "" || state == "completed"):
			a.say("Move %s: move backups eligible for automatic deletion after %s", id, cell(status["delete_after"]))
		case status["released_at"] != nil && (state == "" || state == "completed"):
			a.say("Move %s: legacy archive protection released at %s", id, cell(status["released_at"]))
		case state == "completed":
			a.say("Move %s: backup uploads completed", id)
		case state == "partial":
			a.say("Move %s: partial backup history", id)
		case state == "pending":
			a.say("Move %s: backup upload pending", id)
		case state == "failed":
			a.say("Move %s: backup upload failed", id)
		default:
			a.say("Move %s: backup status unknown", id)
		}
		failed := cell(status["failed"])
		if state == "partial" || state == "unknown" || status["failed"] != nil && failed != "0" && state != "failed" {
			var counts []string
			for _, field := range []struct{ key, label string }{{"saved", "uploaded"}, {"pending", "pending"}, {"failed", "failed"},
				{"expiring", "expiring"}, {"deleted", "deleted"}, {"unknown", "unknown"}} {
				if n := cell(status[field.key]); n != "0" && status[field.key] != nil {
					counts = append(counts, n+" "+field.label)
				}
			}
			if len(counts) > 0 {
				a.say("  %s", strings.Join(counts, " · "))
			}
		}
	}
	if m["source_retained"] == true {
		a.say("The remaining source data was kept.")
	}
	if m["target_may_write"] == true && m["active"] == true {
		a.say("The destination may have accepted writes.")
	}
	if msg, _ := m["error"].(string); msg != "" {
		a.say("%s", msg)
	}
	if id, _ := m["job_id"].(string); id != "" {
		a.say("Current job %s", id)
	}
	if p := asMap(m["promotion"]); len(p) > 0 {
		release := p["release_number"]
		if release == nil {
			release = p["release_id"]
		}
		a.say("Release %s · %s", cell(release), cell(p["state"]))
		if id, _ := p["job_id"].(string); id != "" && id != m["job_id"] {
			a.say("Release job %s", id)
		}
	}
}

func (a *app) followEnvBackupMove(path, moveID, releaseID string) error {
	var seen string
	for {
		v, err := a.call(GET, envBackupMovePath(path, moveID), nil)
		if err != nil {
			return err
		}
		m := asMap(v)
		if m["move_id"] != moveID {
			return fmt.Errorf("the panel did not return move %s", moveID)
		}
		p := asMap(m["promotion"])
		if releaseID != "" && p["release_id"] != releaseID {
			return fmt.Errorf("the panel did not return release %s for move %s", releaseID, moveID)
		}
		state := cell(m["phase"]) + cell(m["job_id"])
		ended := m["active"] != true || m["needs_attention"] == true
		if !a.json && (state != seen || ended) {
			a.sayEnvMoveStatus(m)
			seen = state
		}
		if ended {
			if a.json {
				if err := a.show(v); err != nil {
					return err
				}
			}
			if m["phase"] == "done" {
				if len(p) > 0 && p["state"] != "applied" {
					return fmt.Errorf("move %s finished but the approved release was not promoted", moveID)
				}
				return nil
			}
			return fmt.Errorf("move %s ended in phase %s", moveID, cell(m["phase"]))
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-a.ctx.Done():
			timer.Stop()
			a.say("Stopped watching move %s. Check with stkr env move-status %s.", moveID, moveID)
			return a.ctx.Err()
		case <-timer.C:
		}
	}
}

func (a *app) sayMoveDNS(m map[string]any) {
	dns := asMap(m["dns"])
	for _, row := range asList(dns["hand"]) {
		a.say("Manual DNS for %s", cell(asMap(row)["host"]))
	}
	for _, row := range asList(dns["managed"]) {
		a.say("Managed DNS for %s", cell(asMap(row)["host"]))
	}
}
