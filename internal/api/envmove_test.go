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

func TestReviewedEnvMoveAPI(t *testing.T) {
	router := service.NewRouter(nil)
	w := newWorld(t, service.WithDocker(router))
	const stack = "/orgs/acme/stacks/shop"
	const env = stack + "/envs/reviewed"
	const path = env + "/backup-move"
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
	start := v1.EnvMoveStartIn{EnvMovePlanIn: v1.EnvMovePlanIn{Placement: plan.Placement, DestinationID: plan.DestinationID}, Review: plan.Review}
	stale := start
	stale.KeepDNS = true
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := w.do(t, w.owner, "POST", path, string(data)); code != 409 {
		t.Fatalf("changed DNS choice = %d %s", code, body)
	}
	data, err = json.Marshal(start)
	if err != nil {
		t.Fatal(err)
	}
	code, body = w.do(t, w.owner, "POST", path, string(data))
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
	wrongJob, err := json.Marshal(v1.EnvMoveCancelIn{MoveID: queued.MoveID, JobID: "stale-job"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := w.do(t, w.owner, "POST", path+"/cancel", string(wrongJob)); code != 409 {
		t.Fatalf("cancellation accepted a stale step = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "POST", stack+"/envs/dev/backup-move/cancel", string(wrongJob)); code != 404 {
		t.Fatalf("cancellation escaped its environment = %d %s", code, body)
	}
	recovery, err := json.Marshal(service.BackupMoveRecovery{
		MoveID: queued.MoveID, JobID: queued.JobID, Step: "stop-source", Action: service.BackupMoveResume, Confirmed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := w.do(t, w.owner, "POST", path+"/recover", string(recovery)); code != 403 {
		t.Fatalf("owner recovered an environment move = %d %s", code, body)
	}
	if code, body := w.do(t, w.admin, "POST", stack+"/envs/dev/backup-move/recover", string(recovery)); code != 404 {
		t.Fatalf("recovery escaped its environment = %d %s", code, body)
	}
	if code, body := w.do(t, w.admin, "POST", path+"/recover", string(recovery)); code != 409 {
		t.Fatalf("recovery accepted an untouched, queued or completed step = %d %s", code, body)
	}
}
