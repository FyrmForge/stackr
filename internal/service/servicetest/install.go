package servicetest

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// InstallSpec seeds an installed outside connector: the example manifest with
// Label (and Version, when set) swapped in. Nothing runs; its container is
// whatever the fake daemon holds. Org nil = server level; Node "" = the
// controller; Age "" leaves it created long ago.
type InstallSpec struct {
	Org     *string
	Label   string
	Version string
	Node    string
	Perms   []string
	Source  string
	Created time.Time
}

// Install seeds the install row and its grants and returns its id.
func (e *Env) Install(t *testing.T, s InstallSpec) string {
	t.Helper()
	ctx := context.Background()
	m := string(service.ExampleConnectorManifest())
	if s.Org != nil {
		i, j := strings.Index(m, "jobs:\n"), strings.Index(m, "permissions:\n")
		m = m[:i] + "jobs:\n  - panel_ui\n" + m[j:]
	}
	if s.Label != "" {
		m = strings.Replace(m, "label: Example DNS", "label: "+s.Label, 1)
	}
	if s.Version != "" {
		m = strings.Replace(m, "version: 1.0.0", "version: "+s.Version, 1)
	}
	if s.Node == "" {
		ns, err := e.Store.Nodes.List(ctx)
		must(t, err)
		for _, n := range ns {
			if n.Role == "controller" {
				s.Node = n.ID
			}
		}
	}
	if s.Created.IsZero() {
		s.Created = time.Now().Add(-24 * time.Hour)
	}
	l := extconn.New(e.Store.ConnectorInstalls, e.Store.ConnectorGrants, e.Store.ConnectorKV)
	row, err := l.Create(ctx, store.ConnectorInstall{
		OrgID: s.Org, Name: "example-dns", Label: s.Label, Image: "localhost:5000/stackr.system/example:1",
		Digest: "sha256:" + strings.Repeat("a", 64), Source: s.Source, Manifest: m, NodeID: s.Node, Subnet: "10.220." + strconv.Itoa(len(s.Label)%200) + ".0/24", Port: 8080, MemoryMB: 64, CPULimit: 0.25,
		CreatedAt: s.Created,
	})
	must(t, err)
	var gs []store.ConnectorGrant
	for _, p := range s.Perms {
		gs = append(gs, store.ConnectorGrant{InstallID: row.ID, Permission: p, Reason: "Because of " + p + "."})
	}
	must(t, l.SetGrants(ctx, row.ID, gs))
	return row.ID
}

// RefusedConnectorCall seeds the security log row of a call of an outside
// connector that was turned away: no user behind it.
func (e *Env) RefusedConnectorCall(t *testing.T, installID, why string) {
	t.Helper()
	must(t, securitylog.New(e.Store.SecurityEvents).Append(context.Background(), securitylog.Event{
		Action: securitylog.ConnectorRefused, ActorID: service.ConnectorActorID(installID), TargetKind: "connector_install", TargetID: installID, IP: "203.0.113.5", Detail: why,
	}))
}

// SharedConnection seeds a server level connection of an install's kind
// shared with org (or every org when org is "").
func (e *Env) SharedConnection(t *testing.T, installID, org string) string {
	t.Helper()
	ctx := context.Background()
	id := e.ServerConnector(t, "conn-"+installID[:8], "sec")
	c, err := e.Store.Connectors.Get(ctx, id)
	must(t, err)
	c.Kind = "x-" + installID
	must(t, e.Store.Connectors.Update(ctx, c))
	if org == "" {
		must(t, e.Store.Connectors.SetShareAll(ctx, id, true))
	} else {
		must(t, e.Store.Connectors.SetShares(ctx, id, []string{org}))
	}
	return id
}

// RunInstall puts a running container for the install in the fake daemon,
// started at started; logs are what the fake streams.
func (e *Env) RunInstall(id string, started time.Time, logs ...string) {
	e.Docker.Edit(func() {
		e.Docker.Containers = append(e.Docker.Containers, docker.Container{
			ID: "xc-" + id, Name: "stackr-xconn-" + id, State: "running",
			Labels: map[string]string{"stackr.role": "connector", "stackr.connector": id},
		})
		if e.Docker.Details == nil {
			e.Docker.Details = map[string]docker.Detail{}
		}
		e.Docker.Details["xc-"+id] = docker.Detail{Running: true, State: "running", Started: started.UTC().Format(time.RFC3339Nano)}
		e.Docker.StreamOut = logs
	})
}

// InstallProblem opens a warning of an install, as a connector's call to the
// warnings API does.
func (e *Env) InstallProblem(t *testing.T, id, name, message string, since time.Time) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"severity": "warn", "message": message, "since": since.UTC()})
	must(t, err)
	must(t, e.Store.Settings.Set(context.Background(), "problem.xconn."+id+"."+name, string(b)))
}

// SeedUpgradeRun records an upgrade's view state without starting jobs.
func (e *Env) SeedUpgradeRun(t *testing.T, installID, id, status, source, target, detail string, finishedAt *time.Time) {
	t.Helper()
	ctx := context.Background()
	in, err := e.Store.ConnectorInstalls.Get(ctx, installID)
	must(t, err)
	now := time.Now().UTC()
	must(t, e.Store.ConnectorLifecycleRuns.Create(ctx, store.ConnectorLifecycleRun{
		ID: id, InstallID: installID, Stage: "upgrade", Status: status, Version: 1, Generation: 1,
		Image: in.Image, ImageDigest: in.Digest, Manifest: in.Manifest, SourceVersion: source, TargetVersion: target,
		Error: detail, CreatedAt: now, UpdatedAt: now, FinishedAt: finishedAt,
	}))
}
