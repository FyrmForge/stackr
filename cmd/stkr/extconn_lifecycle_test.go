package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const testLifecycleRun = `{"run_id":"r1","job_id":"j1","generation":3,"stage":"remove","status_text":"Needs attention.","can_retry":true}`

func lifecycleServer(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{}
	var mu sync.Mutex
	plan := `{"label":"DNS","version":"2.0.0","digest":"sha256:aa","settings_revision":"sr1",` +
		`"lifecycle":[{"stage":"install","declared":true,"public_internet":true,"steps":[{"name":"Prepare provider"}]}],` +
		`"permissions":[{"name":"lifecycle.install.public_internet"},{"name":"lifecycle.active.public_internet"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/remove-plan"):
			_, _ = io.WriteString(w, `{"revision":"review-1","accounts":2,"permissions":[{"name":"lifecycle.remove.public_internet"}],`+
				`"warnings":["Saved bindings will be kept."],"steps":[{"name":"Clean provider state","warnings":["Account data removed"]}]}`)
		case strings.HasSuffix(req.URL.Path, "/plan"), strings.HasSuffix(req.URL.Path, "/update-plan"):
			_, _ = io.WriteString(w, plan)
		case strings.Contains(req.URL.Path, "/lifecycle/"), strings.HasSuffix(req.URL.Path, "/remove"):
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, testLifecycleRun)
		default:
			_, _ = io.WriteString(w, `{"id":"i1","contract":2,"lifecycle":`+testLifecycleRun+`}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	return r
}

func TestConnectorLifecyclePublicApprovalCLI(t *testing.T) {
	r := lifecycleServer(t)
	install := []string{"org", "connectors", "install", "dns:2", "--yes"}
	code, out, errw := cli(t, install...)
	if code != 2 || len(r.reqs) != 1 || !strings.Contains(errw, "--approve-public-internet") || !strings.Contains(out, "Prepare provider") {
		t.Fatalf("install without stage approval = %d, %s %s, %q", code, out, errw, r.reqs)
	}
	r.reqs = nil
	code, _, errw = cli(t, append(install, "--approve-public-internet", "active")...)
	if code != 2 || len(r.reqs) != 1 || !strings.Contains(errw, `"install"`) {
		t.Fatalf("approve only active = %d, %s, %q", code, errw, r.reqs)
	}
	r.reqs = nil
	code, out, errw = cli(t, append(install, "--approve-public-internet", "install,active")...)
	if code != 0 || len(r.reqs) != 2 || !strings.Contains(r.reqs[1], `"approved":["lifecycle.install.public_internet","lifecycle.active.public_internet"]`) ||
		!strings.Contains(out, "run r1, generation 3, job j1") {
		t.Fatalf("approved install = %d, %s %s, %q", code, out, errw, r.reqs)
	}
	r.reqs = nil
	code, _, errw = cli(t, "server", "connectors", "update", "i1", "dns:2", "--yes", "--approve-public-internet", "install,active")
	if code != 0 || len(r.reqs) != 2 || !strings.Contains(r.reqs[1], `"settings_revision":"sr1"`) {
		t.Fatalf("approved update = %d, %s, %q", code, errw, r.reqs)
	}
}

func TestConnectorLifecycleRemovalCLI(t *testing.T) {
	r := lifecycleServer(t)
	for _, scope := range []struct{ name, path string }{
		{"org", "/api/v1/orgs/acme/connector-installs/i1"},
		{"server", "/api/v1/admin/connector-installs/i1"},
	} {
		t.Run(scope.name, func(t *testing.T) {
			args := []string{scope.name, "connectors", "uninstall", "i1"}
			r.reqs = nil
			code, out, errw := cli(t, append(args, "--plan", "--json")...)
			if code != 0 || len(r.reqs) != 1 || r.reqs[0] != "POST "+scope.path+"/remove-plan " ||
				!strings.Contains(out, "review-1") || !strings.Contains(out, "Account data removed") {
				t.Fatalf("review = %d, %s %s, %q", code, out, errw, r.reqs)
			}
			r.reqs = nil
			code, out, errw = cli(t, append(args, "--plan")...)
			if code != 0 || len(r.reqs) != 1 || !strings.Contains(out, "Saved bindings will be kept.") || !strings.Contains(out, "accounts affected: 2") {
				t.Fatalf("text review = %d, %s %s, %q", code, out, errw, r.reqs)
			}
			r.reqs = nil
			code, _, errw = cli(t, append(args, "--yes")...)
			if code != 2 || len(r.reqs) != 2 || !strings.Contains(errw, "--approve-public-internet remove") {
				t.Fatalf("remove without stage approval = %d, %s, %q", code, errw, r.reqs)
			}
			r.reqs = nil
			code, _, errw = cli(t, append(args, "--yes", "--review", "old", "--approve-public-internet", "remove")...)
			if code != 1 || len(r.reqs) != 2 || !strings.Contains(errw, "plan changed") {
				t.Fatalf("stale review = %d, %s, %q", code, errw, r.reqs)
			}
			r.reqs = nil
			code, out, errw = cli(t, append(args, "--yes", "--review", "review-1", "--approve-public-internet", "remove")...)
			if code != 0 || len(r.reqs) != 3 || r.reqs[2] != "POST "+scope.path+`/remove {"approved":["lifecycle.remove.public_internet"],"revision":"review-1"}` ||
				!strings.Contains(out, "run r1, generation 3, job j1") {
				t.Fatalf("reviewed remove = %d, %s %s, %q", code, out, errw, r.reqs)
			}
		})
	}
}

func TestConnectorLifecycleRecoveryCLI(t *testing.T) {
	r := lifecycleServer(t)
	for _, scope := range []struct{ name, path string }{
		{"org", "/api/v1/orgs/acme/connector-installs/i1"},
		{"server", "/api/v1/admin/connector-installs/i1"},
	} {
		for _, action := range []string{"retry", "confirm-step", "resume", "force-remove"} {
			t.Run(scope.name+"/"+action, func(t *testing.T) {
				r.reqs = nil
				args := []string{scope.name, "connectors", action, "i1", "--run", "r1", "--generation", "3", "--yes"}
				want := `{"generation":3,"run_id":"r1"}`
				if action != "retry" {
					for _, note := range []string{"", "checked\tconsole", strings.Repeat("界", 513)} {
						code, _, errw := cli(t, append(args, "--job", "j1", "--evidence", note)...)
						if code != 2 || !strings.Contains(errw, "--evidence") || len(r.reqs) != 0 {
							t.Fatalf("invalid evidence = %d, %s, %q", code, errw, r.reqs)
						}
					}
					args = append(args, "--job", "j1", "--evidence", "  Checked provider record  ")
					want = `{"evidence":"Checked provider record","generation":3,"job_id":"j1","run_id":"r1"}`
				}
				code, _, errw := cli(t, append(args, "--generation", "0")...)
				if code != 2 || !strings.Contains(errw, "--generation") || len(r.reqs) != 0 {
					t.Fatalf("invalid generation = %d, %s, %q", code, errw, r.reqs)
				}
				code, out, errw := cli(t, args...)
				if code != 0 || len(r.reqs) != 1 || r.reqs[0] != "POST "+scope.path+"/lifecycle/"+action+" "+want ||
					!strings.Contains(out, "run r1, generation 3, job j1") || strings.Contains(out+errw, "Checked provider record") {
					t.Fatalf("recovery = %d, %s %s, %q", code, out, errw, r.reqs)
				}
			})
		}
	}
}
