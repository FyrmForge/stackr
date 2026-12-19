package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func lifecycleRemoval(perms ...string) *extmanifest.Manifest {
	return &extmanifest.Manifest{
		Contract: extmanifest.LifecycleContract,
		Lifecycle: &extmanifest.Lifecycle{Remove: &extmanifest.LifecycleStage{
			Permissions: perms,
			Steps: []extmanifest.LifecycleStep{{
				ID: "cleanup", Command: []string{"connector", "cleanup", "two words", "${LITERAL}"},
				TimeoutSeconds: 1,
			}},
		}},
	}
}

func TestConnectorLifecycleCommand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		code     int
		waitErr  error
		deadline bool
		want     string
	}{
		{name: "success", want: "succeeded"},
		{name: "skip", code: 3, want: "skipped"},
		{name: "failure", code: 2, want: "failed"},
		{name: "signal", code: 137, want: "unknown"},
		{name: "lost exit", waitErr: errors.New("credential text"), want: "unknown"},
		{name: "timeout", deadline: true, want: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := newConnWorld(t)
			in := w.install(t, "lifecycle", w.edge.NodeID)
			in.Digest = "sha256:" + strings.Repeat("a", 64)
			f := w.wFake
			f.ExitCode, f.WaitBlock = tt.code, tt.deadline
			if tt.waitErr != nil {
				f.Err = map[string]error{"Wait": tt.waitErr}
			}
			start := time.Now()
			got := w.orch.runConnectorLifecycleStep(context.Background(), in, lifecycleRemoval(), "remove", "cleanup")
			if got.Status != tt.want || strings.Contains(got.Reason, in.Token) || strings.Contains(got.Reason, "credential text") {
				t.Fatalf("result = %+v, want %s without secrets", got, tt.want)
			}
			if tt.deadline && time.Since(start) < time.Second {
				t.Error("step returned before its timeout")
			}
			if len(f.Specs) != 1 {
				t.Fatalf("container specs = %d, want 1", len(f.Specs))
			}
			s := f.Specs[0]
			if s.Image != "localhost:5000/acme/ghcr.io/x/lifecycle@"+in.Digest ||
				!slices.Equal(s.Entrypoint, []string{"connector"}) ||
				!slices.Equal(s.Cmd, []string{"cleanup", "two words", "${LITERAL}"}) {
				t.Fatalf("command or image = %q %q %q", s.Image, s.Entrypoint, s.Cmd)
			}
			if !s.DisableNetwork || !s.DisableHealthcheck || !s.ReadOnlyRoot || !s.NoNewPrivileges ||
				s.Restart != "no" || len(s.Ports)+len(s.Networks)+len(s.Mounts) != 0 ||
				s.Labels[installspec.LabelRole] == worker.ConnectorRole ||
				slices.Contains(s.Env, "STACKR_TOKEN="+in.Token) {
				t.Errorf("unexpected lifecycle grants: %+v", s)
			}
			if !sawCall(f, "StopRemove(c1") {
				t.Fatalf("step container was not removed: %v", f.Calls())
			}
		})
	}
}

func TestConnectorLifecycleStorage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in := w.install(t, "lifecycle", w.ctl.ID)
	in.Digest = "sha256:" + strings.Repeat("a", 64)
	token, revoke, err := w.orch.grantConnectorStep(ctx, in.ID, true, nil)
	must(t, err)
	defer revoke()
	call := func(node, network, path string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req = req.WithContext(WithConnectorNetwork(WithConnectorNode(req.Context(), node), network))
		out := httptest.NewRecorder()
		w.orch.ConnectorAPI().ServeHTTP(out, req)
		return out.Code
	}
	if code := call(in.NodeID, in.ID, "/v1/storage/keys"); code != http.StatusOK {
		t.Errorf("own storage: got %d, want 200", code)
	}
	for _, path := range []string{"/v1/addresses", "/v1/refresh"} {
		if code := call(in.NodeID, in.ID, path); code != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403", path, code)
		}
	}
	if code := call(w.edge.NodeID, in.ID, "/v1/storage/keys"); code != http.StatusUnauthorized {
		t.Errorf("wrong node: got %d, want 401", code)
	}
	if code := call(in.NodeID, "another", "/v1/storage/keys"); code != http.StatusUnauthorized {
		t.Errorf("wrong network: got %d, want 401", code)
	}
	revoke()
	if code := call(in.NodeID, in.ID, "/v1/storage/keys"); code != http.StatusUnauthorized {
		t.Errorf("revoked grant: got %d, want 401", code)
	}
	got := w.orch.runConnectorLifecycleStep(ctx, in, lifecycleRemoval(extmanifest.LifecycleStorage), "remove", "cleanup")
	if got.Status != "succeeded" || len(w.ctlFake.Specs) != 1 {
		t.Fatalf("storage step: %+v, specs %d", got, len(w.ctlFake.Specs))
	}
	spec := w.ctlFake.Specs[0]
	if spec.DisableNetwork || len(spec.Networks) != 1 || spec.Networks[0].Name != worker.ConnectorNetwork(in.ID) ||
		!slices.Equal(spec.DNS, []string{closedDNS}) {
		t.Errorf("storage network = %+v, DNS = %v", spec.Networks, spec.DNS)
	}
	token = ""
	for _, env := range spec.Env {
		if key, issued, _ := strings.Cut(env, "="); key == "STACKR_TOKEN" {
			token = issued
		}
	}
	if !strings.HasPrefix(token, connectorStepTokenPrefix) || call(in.NodeID, in.ID, "/v1/storage/keys") != http.StatusUnauthorized {
		t.Error("the storage step did not revoke its own credential")
	}
	if !sawCall(w.ctlFake, "RemoveNetwork("+worker.ConnectorNetwork(in.ID)) {
		t.Error("the storage step did not remove the restricted network")
	}
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	if !slices.ContainsFunc(*w.ctlRS, func(rules string) bool {
		return strings.Contains(rules, "-A STACKR-FWD -s "+row.Subnet+" -j DROP")
	}) {
		t.Error("the storage step started without an installed forwarding fence")
	}
}

func TestConnectorLifecyclePublicInternetRequiresStageApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t, WithHostInterfaces(func() []worker.Iface {
		return []worker.Iface{{
			Prefixes: []string{"45.55.18.8/24"},
			Routes:   []string{"45.54.0.0/16", "0.0.0.0/0"},
		}}
	}))
	in := w.install(t, "lifecycle", w.ctl.ID)
	in.Digest = "sha256:" + strings.Repeat("a", 64)
	m := lifecycleRemoval(extmanifest.LifecyclePublicInternet)
	must(t, w.orch.extconn.SetGrants(ctx, in.ID, []store.ConnectorGrant{{Permission: connectorPublicApproval("active")}}))
	got := w.orch.runConnectorLifecycleStep(ctx, in, m, "remove", "cleanup")
	if got.Status != "failed" || len(w.ctlFake.Specs) != 0 {
		t.Fatalf("unapproved public internet step: %+v, specs %d", got, len(w.ctlFake.Specs))
	}
	must(t, w.orch.extconn.SetGrants(ctx, in.ID, grantsOf(in.ID, m)))
	got = w.orch.runConnectorLifecycleStep(ctx, in, m, "remove", "cleanup")
	if got.Status != "succeeded" || len(w.ctlFake.Specs) != 1 {
		t.Fatalf("approved public internet step: %+v, specs %d", got, len(w.ctlFake.Specs))
	}
	spec := w.ctlFake.Specs[0]
	if spec.DisableNetwork || len(spec.Networks) != 1 || spec.Networks[0].Name != worker.ConnectorNetwork(in.ID) ||
		!slices.Equal(spec.DNS, connectorLifecycleDNS(true)) || !slices.Contains(spec.Env, "STACKR_TOKEN=") {
		t.Fatalf("public stage spec: %+v", spec)
	}
	row, err := w.orch.extconn.Get(ctx, in.ID)
	must(t, err)
	if !slices.ContainsFunc(*w.ctlRS, func(rules string) bool {
		return strings.Contains(rules, "-A STACKR-FWD -s "+row.Subnet+" -g STACKR-CONN-PUBLIC") &&
			strings.Contains(rules, "-A STACKR-CONN-PUBLIC -d 45.55.18.0/24 -j DROP") &&
			strings.Contains(rules, "-A STACKR-CONN-PUBLIC -d 45.54.0.0/16 -j DROP") &&
			!strings.Contains(rules, "-A STACKR-CONN-PUBLIC -d 0.0.0.0/0 -j DROP")
	}) {
		t.Error("public stage started without a firewall fence for the node's local routes")
	}
}

func TestConnectorLifecyclePublicInternetReview(t *testing.T) {
	m := lifecycleRemoval(extmanifest.LifecyclePublicInternet)
	m.Lifecycle.Active.Permissions = []string{extmanifest.LifecyclePublicInternet}
	perms := permissionsOf(m)
	want := []string{"lifecycle.active.public_internet", "lifecycle.remove.public_internet"}
	for _, approved := range [][]string{nil, {"api.example.com"}, want[:1]} {
		if err := approvedCovers(m, approved); err == nil {
			t.Errorf("review accepted approvals %v", approved)
		}
	}
	if err := approvedCovers(m, want); err != nil {
		t.Fatal(err)
	}
	if len(perms) != len(want) {
		t.Fatalf("permissions = %+v", perms)
	}
	for i, p := range perms {
		if p.Name != want[i] || !p.Dangerous || !strings.Contains(p.Words, "any public internet destination") {
			t.Errorf("permission = %+v", p)
		}
	}
}
