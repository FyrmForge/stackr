package main

import (
	"errors"
	"fmt"
	"net/url"
	"slices"

	"github.com/spf13/cobra"
)

type promoteMoveOptions struct {
	planOnly, keepDNS   bool
	destination, review string
	remove              []string
}

func (a *app) moveAndPromote(c *cobra.Command, envPath, release string, opt promoteMoveOptions) error {
	id, err := a.release(c, release)
	if err != nil {
		return err
	}
	path := envPath + "/promote/" + url.PathEscape(id)
	query := url.Values{}
	if opt.destination != "" {
		query.Set("destination_id", opt.destination)
	}
	if opt.keepDNS {
		query.Set("keep_dns", "true")
	}
	reviewPath := path + "/move-plan"
	if len(query) > 0 {
		reviewPath += "?" + query.Encode()
	}
	out, err := a.call(GET, reviewPath, nil)
	if err != nil {
		return err
	}
	p := asMap(out)
	movePlan, releasePlan := asMap(p["move"]), asMap(p["release"])
	fingerprint, _ := p["review"].(string)
	if p["release_id"] != id || fingerprint == "" || len(movePlan) == 0 || len(releasePlan) == 0 {
		return errors.New("the panel did not return the reviewed move and requested release")
	}
	if opt.review != "" && opt.review != fingerprint {
		return errors.New("the move and release plan changed; review it again with --dry-run")
	}
	for _, k := range opt.remove {
		if keys := removalKeys(releasePlan); !slices.Contains(keys, k) {
			return usage("--remove %s is no removal row of this plan (rows: %s)", k, cmpJoin(keys))
		}
	}
	if opt.planOnly && a.json {
		return a.show(out)
	}
	if !a.json {
		a.sayEnvMovePlan(movePlan)
		a.changes(releasePlan, "warnings", "blockers")
		a.review(releasePlan)
	}
	if opt.planOnly {
		a.say("Review %s", fingerprint)
		return nil
	}
	if err := a.confirm(fmt.Sprintf("Move %s to %s and promote release %s?", scopeName(envPath), cell(movePlan["placement"]), release)); err != nil {
		return err
	}
	body := map[string]any{"review": fingerprint}
	if dest, _ := p["destination_id"].(string); dest != "" {
		body["destination_id"] = dest
	}
	if p["keep_dns"] == true {
		body["keep_dns"] = true
	}
	if len(opt.remove) > 0 {
		body["ticked"] = opt.remove
	}
	result, err := a.call(POST, path+"/move", body)
	if err != nil {
		return err
	}
	moveID, _ := asMap(result)["move_id"].(string)
	if moveID == "" {
		return errors.New("the panel did not return a move ID; check with stkr env move-status")
	}
	if detached, _ := c.Flags().GetBool("no-wait"); detached {
		return a.show(result, "move_id", "job_id")
	}
	return a.followEnvBackupMove(envPath+"/backup-move", moveID, id)
}
