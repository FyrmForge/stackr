package api_test

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/handler/v1"
	"github.com/FyrmForge/stackr/internal/service"
)

func reviewedMoveWorld(t *testing.T) (*world, string) {
	t.Helper()
	router := service.NewRouter(nil)
	w := newWorld(t, service.WithDocker(router))
	const stack = "/orgs/acme/stacks/shop"
	controller, err := w.env.Store.Nodes.GetByRole(context.Background(), "controller")
	if err != nil {
		t.Fatal(err)
	}
	router.Set(controller.ID, w.env.Docker)
	router.Set(w.env.Worker(t, "move-worker", "iss"), w.env.Docker)
	// Boot holds writes until the initial controller probe sees no upgrader.
	deadline := time.Now().Add(5 * time.Second)
	for w.env.Orch.UpgradeHeld() {
		if time.Now().After(deadline) {
			t.Fatal("the fake controller did not clear the upgrade hold")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, body := w.do(t, w.admin, "POST", "/admin/placements", `{"name":"far","node":"move-worker","orgs":["acme"]}`); code != 201 {
		t.Fatalf("create placement = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "POST", stack+"/envs", `{"name":"reviewed","type":"static"}`); code != 201 {
		t.Fatalf("create environment = %d %s", code, body)
	}
	org, err := w.env.Store.Orgs.GetBySlug(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	st, err := w.env.Store.Stacks.GetBySlug(t.Context(), org.ID, "shop")
	if err != nil {
		t.Fatal(err)
	}
	deployed, err := w.env.Store.Environments.GetBySlug(t.Context(), st.ID, "reviewed")
	if err != nil {
		t.Fatal(err)
	}
	release := w.env.Release(t, st.ID, 1)
	deployed.ReleaseID = &release
	if err := w.env.Store.Environments.Update(t.Context(), deployed); err != nil {
		t.Fatal(err)
	}
	return w, deployed.ID
}

func moveJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestReviewedPinBatchAPI(t *testing.T) {
	w, _ := reviewedMoveWorld(t)
	const stack = "/orgs/acme/stacks/shop"
	code, body := w.do(t, w.owner, "GET", stack+"/pin-plan?to=far", "")
	var plans []v1.MovePlanOut
	if code != 200 || json.Unmarshal([]byte(body), &plans) != nil || len(plans) == 0 || plans[0].Review == "" {
		t.Fatalf("plan = %d %s", code, body)
	}
	code, body = w.do(t, w.owner, "PUT", stack+"/pin", moveJSON(t, v1.PinIn{Placement: "far", Confirm: "shop", Review: plans[0].Review}))
	var queued v1.PinSetOut
	if code != 200 || json.Unmarshal([]byte(body), &queued) != nil || queued.MoveID == "" || len(queued.Jobs) == 0 || queued.MoveID == queued.Jobs[0].ID {
		t.Fatalf("pin = %d %s", code, body)
	}
	query := "/pin?move_id=" + url.QueryEscape(queued.MoveID)
	if code, body = w.do(t, w.owner, "GET", "/orgs/acme"+query, ""); code != 404 {
		t.Fatalf("wrong scope = %d %s", code, body)
	}
	code, body = w.do(t, w.owner, "GET", stack+query, "")
	var status service.PinOut
	if code != 200 || json.Unmarshal([]byte(body), &status) != nil || status.MoveID != queued.MoveID || (status.State != "running" && status.State != "done") {
		t.Fatalf("status = %d %s", code, body)
	}
}

// An env pin reviewed through the API moves the env and saves the pin. The
// DNS choice is part of the review: the pin must send the one it reviewed.
func TestReviewedEnvPinAPI(t *testing.T) {
	w, envID := reviewedMoveWorld(t)
	const env = "/orgs/acme/stacks/shop/envs/reviewed"
	code, body := w.do(t, w.owner, "GET", env+"/pin-plan?to=far&keep_dns=true", "")
	var plan v1.MovePlanOut
	if code != 200 || json.Unmarshal([]byte(body), &plan) != nil || plan.Review == "" {
		t.Fatalf("plan = %d %s", code, body)
	}
	in := v1.EnvPinIn{Placement: "far", Confirm: "reviewed", Review: plan.Review}
	if code, body = w.do(t, w.owner, "PUT", env+"/pin", moveJSON(t, in)); code != 409 {
		t.Fatalf("pin with another DNS choice = %d %s", code, body)
	}
	in.KeepDNS = true
	code, body = w.do(t, w.owner, "PUT", env+"/pin", moveJSON(t, in))
	var out v1.EnvPinOut
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.MoveID == "" {
		t.Fatalf("pin = %d %s", code, body)
	}
	w.env.WaitForEnvPin(t, envID, "far")
}

func TestReviewedEnvMoveAPI(t *testing.T) {
	w, _ := reviewedMoveWorld(t)
	const stack = "/orgs/acme/stacks/shop"
	const env = stack + "/envs/reviewed"
	const path = env + "/backup-move"
	if code, body := w.do(t, w.owner, "PUT", env+"/pin", `{"placement":"default"}`); code != 200 {
		t.Fatalf("same-node pin = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "PUT", env+"/pin", `{"placement":"far","confirm":"reviewed"}`); code != 409 {
		t.Fatalf("legacy confirmed pin bypass = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "GET", path, ""); code != 404 {
		t.Fatalf("status before start = %d %s", code, body)
	}
	code, body := w.do(t, w.owner, "POST", path+"/plan", `{"placement":"far"}`)
	var plan service.BackupEnvMovePlan
	if code != 200 || json.Unmarshal([]byte(body), &plan) != nil || plan.Review == "" || plan.Placement != "far" {
		t.Fatalf("review = %d %s", code, body)
	}
	if strings.Contains(body, "move-worker") || strings.Contains(body, "node_id") {
		t.Fatalf("owner review disclosed the worker: %s", body)
	}
	if code, body := w.do(t, w.owner, "POST", path, `{"placement":"far"}`); code != 409 {
		t.Fatalf("missing fingerprint = %d %s", code, body)
	}
	code, body = w.do(t, w.owner, "GET", env+"/pin-plan?to=far", "")
	var pin v1.MovePlanOut
	// A pin also saves the placement, so its review is not a plain move's.
	if code != 200 || json.Unmarshal([]byte(body), &pin) != nil || pin.Review == "" || pin.Review == plan.Review {
		t.Fatalf("pin and move share a review: %d %s", code, body)
	}
	if code, body = w.do(t, w.owner, "PUT", env+"/pin", `{"placement":"far","confirm":"reviewed","review":"stale"}`); code != 409 {
		t.Fatalf("stale pin = %d %s", code, body)
	}
	swapPin := v1.EnvPinIn{Placement: "far", Confirm: "reviewed", Review: plan.Review}
	if code, body = w.do(t, w.owner, "PUT", env+"/pin", moveJSON(t, swapPin)); code != 409 {
		t.Fatalf("a plain move's review pinned the env = %d %s", code, body)
	}
	start := v1.EnvMoveStartIn{EnvMovePlanIn: v1.EnvMovePlanIn{Placement: plan.Placement, DestinationID: plan.DestinationID}, Review: pin.Review}
	if code, body = w.do(t, w.owner, "POST", path, moveJSON(t, start)); code != 409 {
		t.Fatalf("a pin's review started a plain move = %d %s", code, body)
	}
	start.Review = plan.Review
	stale := start
	stale.KeepDNS = true
	if code, body := w.do(t, w.owner, "POST", path, moveJSON(t, stale)); code != 409 {
		t.Fatalf("changed DNS choice = %d %s", code, body)
	}
	code, body = w.do(t, w.owner, "POST", path, moveJSON(t, start))
	var queued v1.EnvMoveStartOut
	if code != 202 || json.Unmarshal([]byte(body), &queued) != nil || queued.MoveID == "" || queued.JobID == "" {
		t.Fatalf("start = %d %s", code, body)
	}
	q := "?move_id=" + url.QueryEscape(queued.MoveID)
	code, body = w.do(t, w.owner, "GET", path+q, "")
	var status v1.EnvBackupMoveOut
	if code != 200 || json.Unmarshal([]byte(body), &status) != nil || status.MoveID != queued.MoveID || status.ToPlacement != "far" || len(status.Steps) == 0 {
		t.Fatalf("status = %d %s", code, body)
	}
	if status.FromNode != "" || status.ToNode != "" {
		t.Fatalf("owner status disclosed nodes: %s", body)
	}
	if code, body := w.do(t, w.admin, "GET", path+q, ""); code != 200 || !strings.Contains(body, `"to_node":"move-worker"`) {
		t.Fatalf("admin status = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "GET", stack+"/envs/dev/backup-move"+q, ""); code != 404 {
		t.Fatalf("status escaped its environment = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "GET", path+"/repair-plan"+q, ""); code != 403 {
		t.Fatalf("owner could review a release repair = %d %s", code, body)
	}
	if code, body := w.do(t, w.admin, "GET", stack+"/envs/dev/backup-move/repair-plan"+q, ""); code != 404 {
		t.Fatalf("repair review escaped its environment = %d %s", code, body)
	}
	wrongJob := moveJSON(t, v1.EnvMoveCancelIn{MoveID: queued.MoveID, JobID: "stale-job"})
	if code, body := w.do(t, w.owner, "POST", path+"/cancel", wrongJob); code != 409 {
		t.Fatalf("cancellation accepted a stale step = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "POST", stack+"/envs/dev/backup-move/cancel", wrongJob); code != 404 {
		t.Fatalf("cancellation escaped its environment = %d %s", code, body)
	}
	recovery := moveJSON(t, service.BackupMoveRecovery{
		MoveID: queued.MoveID, JobID: queued.JobID, Step: "stop-source", Action: service.BackupMoveResume, Confirmed: true,
	})
	if code, body := w.do(t, w.owner, "POST", path+"/recover", recovery); code != 403 {
		t.Fatalf("owner recovered an environment move = %d %s", code, body)
	}
	if code, body := w.do(t, w.admin, "POST", stack+"/envs/dev/backup-move/recover", recovery); code != 404 {
		t.Fatalf("recovery escaped its environment = %d %s", code, body)
	}
	if code, body := w.do(t, w.admin, "POST", path+"/recover", recovery); code != 409 {
		t.Fatalf("recovery accepted an untouched, queued or completed step = %d %s", code, body)
	}
}
