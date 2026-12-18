package tile_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

type vipStub struct {
	set map[string][]string
}

func (v *vipStub) Set(_ context.Context, ip string, rs, _ []string) error {
	v.set[ip] = rs
	return nil
}

func (v *vipStub) Remove(_ context.Context, ip string) error {
	delete(v.set, ip)
	return nil
}

// seed makes an org, stack and env and returns the env's ids.
func seed(t *testing.T, st *store.Store) (stackID, envID string) {
	t.Helper()
	org, stackID, envID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now()
	must(t, st.Orgs.Create(ctx, store.Org{
		ID:        org,
		Name:      org,
		Slug:      org[:8],
		EnvColors: "{}",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Stacks.Create(ctx, store.Stack{
		ID:        stackID,
		OrgID:     org,
		Name:      "s",
		Slug:      "s",
		Settings:  "{}",
		CreatedAt: now,
	}))
	must(t, st.Environments.Create(ctx, store.Environment{
		ID:         envID,
		StackID:    stackID,
		Name:       "dev",
		Slug:       "dev",
		Type:       "static",
		Settings:   "{}",
		Network:    "n",
		FromKind:   "branch",
		FromBranch: "main",
		CreatedAt:  now,
	}))
	return stackID, envID
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*tile.Leaf, *dockerfake.Fake, *vipStub, store.Tile) {
	st := servicetest.Store(t)
	fake, v := dockerfake.New(), &vipStub{set: map[string][]string{}}
	l := tile.New(st.Tiles, fake, v)
	l.Gate = tile.Gate{Poll: time.Millisecond, Grace: 20 * time.Millisecond, Deadline: 60 * time.Millisecond}
	s, e := seed(t, st)
	return l, fake, v, store.Tile{StackID: s, EnvironmentID: e}
}

func svc(base store.Tile, name string) store.Tile {
	base.Name, base.Kind, base.GitURL = name, tile.Service, "https://github.com/acme/api"
	return base
}

func TestCreateRename(t *testing.T) {
	l, _, _, base := setup(t)
	api, err := l.Create(ctx, svc(base, "API Server"))
	if err != nil || api.Slug != "api-server" || api.GitBranch != "main" || api.Replicas != 1 ||
		api.RestartPolicy != "always" || api.UpdatePolicy != "manual" || api.EnvJSON != "{}" {
		t.Fatalf("create = %+v, %v", api, err)
	}
	if _, err := l.Create(ctx, svc(base, "api server")); !isInvalid(err, "name") {
		t.Errorf("same slug in the env = %v, want a name refusal", err)
	}
	for _, name := range []string{"", "Params", "!!"} {
		if _, err := l.Create(ctx, svc(base, name)); err == nil {
			t.Errorf("create %q accepted", name)
		}
	}
	db, _ := l.Create(ctx, svc(base, "db"))
	if _, err := l.Rename(ctx, db, "API server"); !isInvalid(err, "name") {
		t.Errorf("rename onto a taken slug = %v", err)
	}
	if _, err := l.Rename(ctx, db, ""); err == nil {
		t.Error("rename to empty accepted")
	}
	if db, err = l.Rename(ctx, db, "Orders DB"); err != nil || db.Slug != "orders-db" {
		t.Errorf("rename = %+v, %v", db, err)
	}
}

func isConflict(err error) bool {
	_, ok := errs.IsConflict(err)
	return ok
}

func field(err error) string {
	v, _ := errs.IsInvalid(err)
	return v.Field
}

// B26: one whitelist of what each kind may carry.
func TestKindWhitelist(t *testing.T) {
	for _, c := range []struct {
		name  string
		edit  func(*store.Tile)
		field string
	}{
		{"service ok", func(*store.Tile) {}, ""},
		{"service without git", func(t *store.Tile) { t.GitURL = "" }, "git_url"},
		{"service on another host", func(t *store.Tile) { t.GitURL = "https://gitlab.com/a/b" }, ""},
		{"service with no repository path", func(t *store.Tile) { t.GitURL = "https://gitlab.com/a" }, "git_url"},
		{"service with an image", func(t *store.Tile) { t.ImageRef = "nginx:1" }, "image"},
		{"service on auto update", func(t *store.Tile) { t.UpdatePolicy = "auto" }, "update_policy"},
		{"image ok", func(t *store.Tile) {
			t.Kind = tile.Image
			t.GitURL = ""
			t.ImageRef = "nginx:1"
			t.UpdatePolicy = "auto"
		}, ""},
		{"image without an image", func(t *store.Tile) { t.Kind, t.GitURL = tile.Image, "" }, "image"},
		{"image with a dockerfile", func(t *store.Tile) {
			t.Kind = tile.Image
			t.GitURL = ""
			t.ImageRef = "nginx:1"
			t.DockerfilePath = "D"
		}, "dockerfile"},
		{"operated ok", func(t *store.Tile) { t.Kind, t.GitURL, t.MemLimitMB = tile.Operated, "", 512 }, ""},
		{"operated with a port", func(t *store.Tile) {
			t.Kind, t.GitURL, t.ContainerPort = tile.Operated, "", 5432
		}, "port"},
		{"operated with replicas", func(t *store.Tile) {
			t.Kind, t.GitURL, t.Replicas = tile.Operated, "", 2
		}, "replicas"},
		{"unknown kind", func(t *store.Tile) { t.Kind = "batch" }, "kind"},
		{"bad env key", func(t *store.Tile) { t.EnvJSON = `{"1BAD":"x"}` }, "env"},
		{"bad restart", func(t *store.Tile) { t.RestartPolicy = "sometimes" }, "restart"},
		{"negative cpu", func(t *store.Tile) { t.CPULimit = -1 }, "limits.cpu"},
		{"bad device", func(t *store.Tile) { t.Devices = "dev/x" }, "devices"},
		{"bad dep", func(t *store.Tile) { t.DependsOn = "db:ready" }, "depends_on"},
		{"file outside the repo", func(t *store.Tile) { t.Files = "../x:/etc/x" }, "files"},
		{"replicas with a mount", func(t *store.Tile) { t.Volumes, t.Replicas = "data:/data", 2 }, "replicas"},
		{"replicas without a mount", func(t *store.Tile) { t.Replicas = 3 }, ""},
		{"two mounts on one path", func(t *store.Tile) { t.Volumes = "a:/data\nhost:/srv/x:/data/" }, "volumes"},
		{"mounts on their own paths", func(t *store.Tile) { t.Volumes = "a:/data\nb:/data2" }, ""},
		{"lan ok", func(t *store.Tile) { t.Lan = "192.168.1.10:8123\n10.0.0.0/24\n0.0.0.0/0" }, ""},
		{"bad lan", func(t *store.Tile) { t.Lan = "router" }, "lan"},
		{"lan port out of range", func(t *store.Tile) { t.Lan = "10.0.0.1:70000" }, "lan"},
		{"host network ok", func(t *store.Tile) { t.HostNetwork = true }, ""},
		{"host network with replicas", func(t *store.Tile) { t.HostNetwork, t.Replicas = true, 2 }, "replicas"},
		{"host network with ports", func(t *store.Tile) { t.HostNetwork, t.PublishedPorts = true, "80:80" }, "published_ports"},
		{"replicas with a server port", func(t *store.Tile) { t.Replicas, t.PublishedPorts = 2, "8080:80" }, "replicas"},
		{"allow ok", func(t *store.Tile) {
			t.PublishedPorts, t.PublishedAllow = "5432:5432", "203.0.113.0/24\n198.51.100.7\n${{ params.net.office }}"
		}, ""},
		{"allow anyone", func(t *store.Tile) { t.PublishedPorts, t.PublishedAllow = "5432:5432", "anyone" }, ""},
		{"allow anyone mixed", func(t *store.Tile) { t.PublishedPorts, t.PublishedAllow = "5432:5432", "anyone\n10.0.0.1" }, "published_allow"},
		{"allow bad entry", func(t *store.Tile) { t.PublishedPorts, t.PublishedAllow = "5432:5432", "office" }, "published_allow"},
		{"allow half a ref", func(t *store.Tile) { t.PublishedPorts, t.PublishedAllow = "5432:5432", "10.${{ params.a.b }}" }, "published_allow"},
		{"allow ipv6", func(t *store.Tile) { t.PublishedPorts, t.PublishedAllow = "5432:5432", "2001:db8::/32" }, "published_allow"},
		{"allow without server ports", func(t *store.Tile) { t.PublishedAllow = "10.0.0.1" }, "published_allow"},
		{"allow with host network", func(t *store.Tile) { t.HostNetwork, t.PublishedAllow = true, "10.0.0.1" }, "published_allow"},
		{"allow on a cron", func(t *store.Tile) {
			t.Kind, t.GitURL, t.Schedule, t.PublishedAllow = tile.Cron, "https://github.com/a/b", "* * * * *", "10.0.0.1"
		}, "published_allow"},
		{"host network with lan", func(t *store.Tile) { t.HostNetwork, t.Lan = true, "10.0.0.0/8" }, "lan"},
		{"operated with host network", func(t *store.Tile) { t.Kind, t.GitURL, t.HostNetwork = tile.Operated, "", true }, "host_network"},
	} {
		row := store.Tile{Name: "x", Kind: tile.Service, GitURL: "https://github.com/a/b"}
		c.edit(&row)
		err := tile.Validate(&row)
		if got := field(err); got != c.field || (c.field == "" && err != nil) {
			t.Errorf("%s: err = %v (field %q), want field %q", c.name, err, got, c.field)
		}
	}
}

func TestParseMount(t *testing.T) {
	for _, c := range []struct {
		line string
		want tile.Mount
		ok   bool
	}{
		{"data:/var/lib/data", tile.Mount{Kind: tile.MountVolume, Volume: "data", Path: "/var/lib/data"}, true},
		{"data:/d:ro", tile.Mount{Kind: tile.MountVolume, Volume: "data", Path: "/d", RO: true}, true},
		{"host:/d", tile.Mount{Kind: tile.MountVolume, Volume: "host", Path: "/d"}, true},
		{"host:/srv/x:/data", tile.Mount{Kind: tile.MountHost, Host: "/srv/x", Path: "/data"}, true},
		{"host:/srv/x:/data:ro", tile.Mount{Kind: tile.MountHost, Host: "/srv/x", Path: "/data", RO: true}, true},
		{"host:/srv/../etc:/data", tile.Mount{}, false},
		{"host:/srv/x:/data, host:/:/h", tile.Mount{}, false},
		{"host:/srv/a,b:/data", tile.Mount{}, false},
		{"host:/srv/x:/data:rw", tile.Mount{}, false},
		{"share:media/a/b:/data", tile.Mount{Kind: tile.MountShare, Share: "media", Sub: "a/b", Path: "/data"}, true},
		{"share:media:/data:ro", tile.Mount{Kind: tile.MountShare, Share: "media", Path: "/data", RO: true}, true},
		{"share:media/../x:/data", tile.Mount{}, false},
		{"share:Bad Slug/a:/data", tile.Mount{}, false},
		{"data:/", tile.Mount{}, false},
		{"data:/x/..", tile.Mount{}, false},
		{"share:media:/", tile.Mount{}, false},
		{"data:rel", tile.Mount{}, false},
		{"data", tile.Mount{}, false},
	} {
		got, err := tile.ParseMount(c.line)
		if (err == nil) != c.ok || (c.ok && got != c.want) {
			t.Errorf("ParseMount(%q) = %+v, %v; want %+v ok=%v", c.line, got, err, c.want, c.ok)
		}
	}
}

func TestParseDeviceRefusesComma(t *testing.T) {
	if _, err := tile.ParseDevice("/dev/null, privileged"); err == nil {
		t.Error("a device line with a comma was accepted")
	}
	if _, err := tile.ParseDevice("/dev/null:/dev/x:rw"); err != nil {
		t.Errorf("a plain device line: %v", err)
	}
}

func TestParseLAN(t *testing.T) {
	for _, c := range []struct {
		line string
		want tile.LANRule
		ok   bool
	}{
		{"all", tile.LANRule{}, false},
		{"0.0.0.0/0", tile.LANRule{Net: netip.MustParsePrefix("0.0.0.0/0")}, true},
		{"192.168.1.5/24", tile.LANRule{Net: netip.MustParsePrefix("192.168.1.0/24")}, true},
		{"192.168.1.5/24:80", tile.LANRule{Net: netip.MustParsePrefix("192.168.1.0/24"), Port: 80}, true},
		{"192.168.1.10", tile.LANRule{Net: netip.MustParsePrefix("192.168.1.10/32")}, true},
		{"192.168.1.10:8123", tile.LANRule{Net: netip.MustParsePrefix("192.168.1.10/32"), Port: 8123}, true},
		{"10.0.0.0/24", tile.LANRule{Net: netip.MustParsePrefix("10.0.0.0/24")}, true},
		{"10.0.0.0/24:53", tile.LANRule{Net: netip.MustParsePrefix("10.0.0.0/24"), Port: 53}, true},
		{"10.0.0.0/24:0", tile.LANRule{}, false},
		{"10.0.0.1:x", tile.LANRule{}, false},
		{"router.lan", tile.LANRule{}, false},
		{"fd00::1", tile.LANRule{}, false},
		{"2001:db8::/32", tile.LANRule{}, false},
		{"", tile.LANRule{}, false},
	} {
		got, err := tile.ParseLAN(c.line)
		if (err == nil) != c.ok || (c.ok && got != c.want) {
			t.Errorf("ParseLAN(%q) = %+v %v", c.line, got, err)
		}
	}
}

func TestParsePort(t *testing.T) {
	for _, c := range []struct {
		line       string
		host, cont int
		proto      string
		ok         bool
	}{
		{"8080:80", 8080, 80, "tcp", true},
		{"53:53/udp", 53, 53, "udp", true},
		{"53:53/tcp", 53, 53, "tcp", true},
		{"53:53/sctp", 0, 0, "", false},
		{"0:80", 0, 0, "", false},
		{"80", 0, 0, "", false},
	} {
		h, cn, p, err := tile.ParsePort(c.line)
		if (err == nil) != c.ok || h != c.host || cn != c.cont || p != c.proto {
			t.Errorf("ParsePort(%q) = %d %d %q %v", c.line, h, cn, p, err)
		}
	}
}

// B26 for the run-to-completion kinds, refusals worded as tilelifecycle has them.
func TestRunKinds(t *testing.T) {
	cronRow := func(t *store.Tile) { t.Kind, t.Schedule, t.Command = tile.Cron, "*/5 * * * *", "./sweep" }
	fnRow := func(t *store.Tile) { t.Kind, t.GitURL, t.ImageRef = tile.Function, "", "alpine:3" }
	then := func(a, b func(*store.Tile)) func(*store.Tile) {
		return func(t *store.Tile) {
			a(t)
			b(t)
		}
	}
	for _, c := range []struct {
		name, msg string
		edit      func(*store.Tile)
	}{
		{
			"cron ok",
			"",
			cronRow,
		},
		{
			"cron with CRON_TZ",
			"",
			then(cronRow, func(t *store.Tile) { t.Schedule = "CRON_TZ=Europe/London 0 3 * * *" }),
		},
		{
			"cron paused",
			"",
			then(cronRow, func(t *store.Tile) { t.Paused = true }),
		},
		{
			"cron from an image",
			"",
			then(cronRow, func(t *store.Tile) { t.GitURL, t.ImageRef = "", "alpine:3" }),
		},
		{
			"cron with lan",
			"lan applies to service and image tiles only",
			then(cronRow, func(t *store.Tile) { t.Lan = "192.168.1.10:445" }),
		},
		{
			"cron with host network",
			"network: host applies to service and image tiles only",
			then(cronRow, func(t *store.Tile) { t.HostNetwork = true }),
		},
		{
			"cron without a schedule",
			"Give the cron a schedule, like 0 3 * * *.",
			then(cronRow, func(t *store.Tile) { t.Schedule = "" }),
		},
		{
			"cron with a bad schedule",
			"Not a cron schedule. Use five fields, like 0 3 * * * for 03:00 every day.",
			then(cronRow, func(t *store.Tile) { t.Schedule = "every day" }),
		},
		{
			"cron with a port",
			"cron tiles have no endpoint; port does not apply",
			then(cronRow, func(t *store.Tile) { t.ContainerPort = 80 }),
		},
		{
			"cron with replicas",
			"cron tiles do not take replicas",
			then(cronRow, func(t *store.Tile) { t.Replicas = 2 }),
		},
		{
			"cron with a health exec",
			"health.exec runs on service and image tiles",
			then(cronRow, func(t *store.Tile) { t.HealthExecCmd = "true" }),
		},
		{
			"cron with a health http",
			"health.http runs on service and image tiles",
			then(cronRow, func(t *store.Tile) { t.HealthHTTPPath = "/z" }),
		},
		{
			"cron with a user",
			"user applies to service tiles only",
			then(cronRow, func(t *store.Tile) { t.User = "1000" }),
		},
		{
			"cron with devices",
			"devices apply to service tiles only",
			then(cronRow, func(t *store.Tile) { t.Devices = "/dev/x" }),
		},
		{
			"cron with a trigger",
			"run_on_deploy applies to function tiles only",
			then(cronRow, func(t *store.Tile) { t.Trigger = "on_deploy" }),
		},
		{
			"cron with git and an image",
			"Set a Git URL or an image, not both.",
			then(cronRow, func(t *store.Tile) { t.ImageRef = "alpine:3" }),
		},
		{
			"cron with neither source",
			"Set a Git URL to build from or an image to run.",
			then(cronRow, func(t *store.Tile) { t.GitURL = "" }),
		},
		{
			"negative timeout",
			"Use 0 or more.",
			then(cronRow, func(t *store.Tile) { t.TimeoutMinutes = -1 }),
		},
		{
			"function ok",
			"",
			fnRow,
		},
		{
			"function on deploy",
			"",
			then(fnRow, func(t *store.Tile) { t.Trigger = "on_deploy" }),
		},
		{
			"function with a bad trigger",
			"Pick manually or on every deploy.",
			then(fnRow, func(t *store.Tile) { t.Trigger = "hourly" }),
		},
		{
			"function with a schedule",
			"schedule applies to cron tiles only",
			then(fnRow, func(t *store.Tile) { t.Schedule = "* * * * *" }),
		},
		{
			"function paused",
			"only cron tiles have a schedule to pause",
			then(fnRow, func(t *store.Tile) { t.Paused = true }),
		},
		{
			"function with a port",
			"function tiles have no endpoint; port does not apply",
			then(fnRow, func(t *store.Tile) { t.ContainerPort = 80 }),
		},
		{
			"function with privileged",
			"privileged applies to service tiles only",
			then(fnRow, func(t *store.Tile) { t.Privileged = true }),
		},
		{
			"service with a schedule",
			"schedule applies to cron tiles only",
			func(t *store.Tile) { t.Schedule = "* * * * *" },
		},
		{
			"service with a trigger",
			"run_on_deploy applies to function tiles only",
			func(t *store.Tile) { t.Trigger = "manual" },
		},
		{
			"service with a timeout",
			"service tiles do not take timeout_minutes",
			func(t *store.Tile) { t.TimeoutMinutes = 5 },
		},
		{
			"operated with replicas",
			"operated tiles do not take replicas. For postgres copies, list nodes under standbys:",
			func(t *store.Tile) { t.Kind, t.GitURL, t.Replicas = tile.Operated, "", 2 },
		},
		{"service with an entrypoint", "", func(t *store.Tile) { t.Entrypoint = "sh -c" }},
		{"image with an entrypoint", "", func(t *store.Tile) { t.Kind, t.GitURL, t.ImageRef, t.Entrypoint = tile.Image, "", "alpine:3", "sh" }},
		{"cron with an entrypoint", "", then(cronRow, func(t *store.Tile) { t.Entrypoint = "sh" })},
		{"function with an entrypoint", "", then(fnRow, func(t *store.Tile) { t.Entrypoint = "sh" })},
		{
			"operated with an entrypoint",
			"entrypoint does not apply to operated tiles",
			func(t *store.Tile) { t.Kind, t.GitURL, t.Entrypoint = tile.Operated, "", "x" },
		},
		{
			"operated with a command",
			"command does not apply to operated tiles",
			func(t *store.Tile) { t.Kind, t.GitURL, t.Command = tile.Operated, "", "x" },
		},
	} {
		row := store.Tile{Name: "x", Kind: tile.Service, GitURL: "https://github.com/a/b"}
		c.edit(&row)
		err := tile.Validate(&row)
		v, _ := errs.IsInvalid(err)
		if got := v.Msg; got != c.msg || (c.msg == "" && err != nil) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.msg)
		}
		if err == nil && tile.RunToCompletion(row.Kind) && row.TimeoutMinutes != tile.DefaultTimeout {
			t.Errorf("%s: timeout = %d, want the default", c.name, row.TimeoutMinutes)
		}
		if err == nil && row.Kind == tile.Function && row.Trigger == "" {
			t.Errorf("%s: trigger not defaulted", c.name)
		}
	}
}

// A slice tile names its target and nothing a container takes; slice_access
// is for the kinds that run.
func TestSliceKind(t *testing.T) {
	target := "infra:${{ env.name }}:pg-db"
	read := "read"
	admin := "admin"
	slice := func(t *store.Tile) {
		t.Kind, t.GitURL, t.ProvisionFrom = tile.Slice, "", &target
	}
	then := func(a, b func(*store.Tile)) func(*store.Tile) {
		return func(t *store.Tile) {
			a(t)
			b(t)
		}
	}
	for _, c := range []struct {
		name, field string
		edit        func(*store.Tile)
	}{
		{
			"slice ok",
			"",
			slice,
		},
		{
			"slice read",
			"",
			then(slice, func(t *store.Tile) { t.DefaultAccess = &read }),
		},
		{
			"slice without a target",
			"provision_from",
			func(t *store.Tile) { t.Kind, t.GitURL = tile.Slice, "" },
		},
		{
			"slice with two segments",
			"provision_from",
			then(slice, func(t *store.Tile) {
				two := "infra:pg-db"
				t.ProvisionFrom = &two
			}),
		},
		{
			"slice admin",
			"default_access",
			then(slice, func(t *store.Tile) { t.DefaultAccess = &admin }),
		},
		{
			"slice on_remove admin",
			"on_remove",
			then(slice, func(t *store.Tile) { t.OnRemove = &admin }),
		},
		{
			"service on_remove",
			"on_remove",
			func(t *store.Tile) { t.OnRemove = &read },
		},
		{
			"slice with a git url",
			"git_url",
			then(slice, func(t *store.Tile) { t.GitURL = "https://github.com/a/b" }),
		},
		{
			"service with a target",
			"provision_from",
			func(t *store.Tile) { t.ProvisionFrom = &target },
		},
		{
			"service reads a slice",
			"",
			func(t *store.Tile) { t.SliceAccess = store.SliceAccessList{{From: "api-db", Access: read}} },
		},
		{
			"service admin on a slice",
			"slice_access",
			func(t *store.Tile) { t.SliceAccess = store.SliceAccessList{{From: "api-db", Access: admin}} },
		},
		{
			"operated reads a slice",
			"slice_access",
			func(t *store.Tile) {
				t.Kind, t.GitURL = tile.Operated, ""
				t.SliceAccess = store.SliceAccessList{{From: "api-db", Access: read}}
			},
		},
	} {
		row := store.Tile{Name: "x", Kind: tile.Service, GitURL: "https://github.com/a/b"}
		c.edit(&row)
		err := tile.Validate(&row)
		if got := field(err); got != c.field || (c.field == "" && err != nil) {
			t.Errorf("%s: err = %v (field %q), want field %q", c.name, err, got, c.field)
		}
		if err == nil && row.Kind == tile.Slice && (row.DefaultAccess == nil || row.OnRemove == nil || *row.OnRemove != tile.Keep) {
			t.Errorf("%s: default_access or on_remove not defaulted", c.name)
		}
	}
	if e := tile.Effects(tile.Slice, tile.Changed{"provision_from": true}); e != nil {
		t.Errorf("slice target = %v; the plan redeploys the consumers, not the slice", e)
	}
	if e := tile.Effects(tile.Cron, tile.Changed{"slice_access": true}); !slices.Equal(e, []tile.Effect{tile.Redeploy}) {
		t.Errorf("cron slice_access = %v", e)
	}
}

// Which keys moved decides the effect.
func TestSideEffects(t *testing.T) {
	l, _, _, base := setup(t)
	api, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	for _, c := range []struct {
		name  string
		edit  func(*store.Tile)
		extra []string
		want  []tile.Effect
	}{
		{"nothing", func(*store.Tile) {}, nil, nil},
		{"restart spelling", func(t *store.Tile) { t.RestartPolicy = "" }, nil, nil},
		{"watch paths only", func(t *store.Tile) { t.WatchPaths = "src/**" }, nil, nil},
		{"domain only", func(*store.Tile) {}, []string{"domain +api.x.io"}, []tile.Effect{tile.Route}},
		{"port", func(t *store.Tile) { t.ContainerPort = 8080 }, nil, []tile.Effect{tile.Route, tile.Redeploy}},
		{"health exec", func(t *store.Tile) {
			t.HealthExecCmd = "true"
			t.HealthExecRetries = 3
		}, nil, []tile.Effect{tile.Route, tile.Redeploy}},
		{"health http", func(t *store.Tile) {
			t.HealthHTTPPath = "/z"
			t.HealthHTTPStatus = 2
		}, nil, []tile.Effect{tile.Route, tile.Redeploy}},
		{"slug is identity", func(t *store.Tile) { t.Slug = "other" }, nil, nil},
	} {
		cur := api
		c.edit(&cur)
		got, effects, err := l.Update(ctx, api, cur, c.extra...)
		if err != nil || !slices.Equal(effects, c.want) || got.Slug != "api" {
			t.Errorf("%s: effects %v, slug %s, err %v; want %v", c.name, effects, got.Slug, err, c.want)
		}
	}
	if !(tile.Changed{"branch": true}).NeedsBuild() || (tile.Changed{"port": true}).NeedsBuild() {
		t.Error("NeedsBuild")
	}
	if e := tile.Effects(tile.Operated, tile.Changed{"limits": true}); !slices.Equal(e, []tile.Effect{tile.Redeploy}) {
		t.Errorf("operated limits = %v", e)
	}
	for _, c := range []struct {
		kind string
		c    tile.Changed
		want []tile.Effect
	}{
		{tile.Cron, tile.Changed{"schedule": true}, []tile.Effect{tile.CronReload}},
		{tile.Cron, tile.Changed{"paused": true}, []tile.Effect{tile.CronReload}},
		{tile.Cron, tile.Changed{"command": true, "timeout_minutes": true}, nil},
		{tile.Cron, tile.Changed{"git_url": true}, []tile.Effect{tile.Redeploy}},
		{tile.Function, tile.Changed{"trigger": true, "env": true}, nil},
		{tile.Function, tile.Changed{"branch": true}, []tile.Effect{tile.Redeploy}},
		{tile.Service, tile.Changed{"published_allow": true}, []tile.Effect{tile.Rules}},
		{tile.Service, tile.Changed{"published_allow": true, "env": true}, []tile.Effect{tile.Rules, tile.Route, tile.Redeploy}},
		{tile.Operated, tile.Changed{"published_allow": true, "limits": true}, []tile.Effect{tile.Rules, tile.Redeploy}},
	} {
		if e := tile.Effects(c.kind, c.c); !slices.Equal(e, c.want) {
			t.Errorf("%s %v = %v, want %v", c.kind, c.c, e, c.want)
		}
	}
}

// The gate: healthy passes, a restart fails, a stuck "starting" times out,
// no HEALTHCHECK passes after the grace period. A failed replica is removed.
func TestGate(t *testing.T) {
	for _, c := range []struct {
		name string
		d    docker.Detail
		ok   bool
	}{
		{"healthy", docker.Detail{Running: true, Health: "healthy"}, true},
		{"no healthcheck, past grace", docker.Detail{Running: true}, true},
		{"crash loop", docker.Detail{Running: true, Health: "healthy", RestartCount: 1}, false},
		{"exited", docker.Detail{Health: "starting"}, false},
		{"unhealthy", docker.Detail{Running: true, Health: "unhealthy"}, false},
		{"timeout", docker.Detail{Running: true, Health: "starting"}, false},
	} {
		l, fake, _, base := setup(t)
		fake.RunID = "c1"
		fake.Details = map[string]docker.Detail{"c1": c.d}
		id, err := l.Start(ctx, svc(base, "api"), docker.ContainerSpec{Name: "api-1"}, io.Discard)
		removed := slices.ContainsFunc(fake.Calls(), func(k dockerfake.Call) bool { return k.Method == "StopRemove" })
		if (err == nil) != c.ok || removed == c.ok || (c.ok && id != "c1") {
			t.Errorf("%s: id %q, err %v, removed %v", c.name, id, err, removed)
		}
	}
}

// A replica that crashes on start says why: its last output goes to the
// log and its last line leads the error, before it is removed.
func TestGateKeepsLastWords(t *testing.T) {
	l, fake, _, base := setup(t)
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, RestartCount: 1}}
	fake.LogsOut = "booting\nfatal: QUEUE_URL is not set\n"
	var log strings.Builder
	_, err := l.Start(ctx, svc(base, "api"), docker.ContainerSpec{Name: "api-1"}, &log)
	if err == nil || !strings.HasSuffix(err.Error(), ": fatal: QUEUE_URL is not set (the container restarted during the health check)") {
		t.Errorf("err = %v", err)
	}
	if log.String() != "its last output:\nbooting\nfatal: QUEUE_URL is not set\n" {
		t.Errorf("log = %q", log.String())
	}
}

// A failing health check of a running app leads with the check's own
// output, not the app's last log line.
func TestGateUnhealthySaysTheCheck(t *testing.T) {
	l, fake, _, base := setup(t)
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "unhealthy", HealthOutput: "exec: \"/bin/sh\": no such file\n"}}
	fake.LogsOut = "level=info msg=serving\n"
	var log strings.Builder
	_, err := l.Start(ctx, svc(base, "api"), docker.ContainerSpec{Name: "api-1"}, &log)
	if err == nil || !strings.HasSuffix(err.Error(), `: health check: exec: "/bin/sh": no such file (the container reported unhealthy)`) {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(log.String(), "its last output:\nlevel=info msg=serving\n") || !strings.Contains(log.String(), "its health check said:\n") {
		t.Errorf("log = %q", log.String())
	}
}

// A check that fails with no output still names the check, not the app log.
func TestGateSilentCheck(t *testing.T) {
	l, fake, _, base := setup(t)
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "unhealthy"}}
	fake.LogsOut = "[notice] start worker process 35\n"
	_, err := l.Start(ctx, svc(base, "api"), docker.ContainerSpec{Name: "api-1"}, &strings.Builder{})
	if err == nil || !strings.HasSuffix(err.Error(), ": health check: failed with no output (the container reported unhealthy)") {
		t.Errorf("err = %v", err)
	}
}

// A check still starting at the deadline is named too, not the app's log.
func TestGateCheckNeverPassed(t *testing.T) {
	l, fake, _, base := setup(t)
	l.Gate.Deadline, l.Gate.Grace = time.Millisecond, time.Hour
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "starting"}}
	fake.LogsOut = "server ready\n"
	_, err := l.Start(ctx, svc(base, "api"), docker.ContainerSpec{Name: "api-1"}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "health check: no result before the deadline") {
		t.Errorf("err = %v", err)
	}
}

// One guard over stop, restart, remove and the terminal.
func TestGuard(t *testing.T) {
	l, fake, _, _ := setup(t)
	fake.Containers = []docker.Container{
		{ID: "panel", Labels: map[string]string{tile.LabelSystem: "true"}},
		{ID: "mine", Labels: map[string]string{tile.LabelTile: "t1"}},
		{ID: "theirs", Labels: map[string]string{tile.LabelTile: "t2"}},
	}
	fake.Details = map[string]docker.Detail{"panel": {Running: true}}
	if err := l.Stop(ctx, "", "panel"); !isConflict(err) {
		t.Errorf("stop panel = %v", err)
	}
	if _, err := l.Exec(ctx, "", "panel", []string{"sh"}); !isConflict(err) {
		t.Errorf("exec panel = %v", err)
	}
	if err := l.Remove(ctx, "", "panel"); !isConflict(err) {
		t.Errorf("remove running panel = %v", err)
	}
	fake.Details = map[string]docker.Detail{"panel": {Running: false}}
	if err := l.Remove(ctx, "", "panel"); err != nil {
		t.Errorf("remove exited panel = %v", err)
	}
	if err := l.Restart(ctx, "t1", "theirs"); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("another tile's container = %v", err)
	}
	if err := l.Restart(ctx, "t1", "mine"); err != nil {
		t.Errorf("own container: %v", err)
	}
	fake.Err = map[string]error{"List": errors.New("daemon down")}
	if err := l.Stop(ctx, "t1", "mine"); !isConflict(err) {
		t.Errorf("list failure = %v, want refused (fail closed)", err)
	}
}

func TestRouteAndTeardown(t *testing.T) {
	l, fake, v, base := setup(t)
	api := svc(base, "api")
	api.ID = "t1"
	fake.Containers = []docker.Container{
		{ID: "p", Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "pause"}},
		{ID: "r1", Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"}},
		{ID: "r2", Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"}},
	}
	fake.Details = map[string]docker.Detail{
		"p":  {Networks: map[string]string{"n": "10.0.0.2"}},
		"r1": {Running: true, Networks: map[string]string{"n": "10.0.0.3"}},
		"r2": {Networks: map[string]string{"n": "10.0.0.4"}},
	}
	must(t, l.Route(ctx, api, "n", nil))
	if got := v.set["10.0.0.2"]; !slices.Equal(got, []string{"10.0.0.3"}) {
		t.Errorf("vip = %v, want only the running replica", got)
	}
	must(t, l.Teardown(ctx, api, "n"))
	if len(v.set) != 0 {
		t.Errorf("vip left: %v", v.set)
	}
}

// A replica that fails its gate, and a gated one removed by a failed rollout,
// both tell Early they are gone.
func TestEarlyOffOnGateFailureAndRemove(t *testing.T) {
	l, fake, _, base := setup(t)
	var on, off []string
	var offEnv string
	l.Early = func(_ context.Context, tl store.Tile, id string, v bool) error {
		if v {
			on = append(on, id)
		} else {
			if !slices.ContainsFunc(fake.Calls(), func(k dockerfake.Call) bool { return k.String() == "StopRemove("+id+")" }) {
				t.Errorf("early off for %s before its StopRemove", id)
			}
			off = append(off, id)
			offEnv = tl.EnvironmentID
		}
		return nil
	}
	fake.RunID = "bad"
	fake.Details = map[string]docker.Detail{"bad": {Running: true, Health: "unhealthy"}}
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	if _, err := l.Start(ctx, tl, docker.ContainerSpec{Name: "api-1"}, io.Discard); err == nil {
		t.Fatal("gate passed")
	}
	if !slices.Equal(on, []string{"bad"}) || !slices.Equal(off, []string{"bad"}) {
		t.Fatalf("gate failure: on %v off %v", on, off)
	}
	fake.Containers = []docker.Container{{ID: "ok", Labels: map[string]string{tile.LabelTile: tl.ID}}}
	must(t, l.Remove(ctx, tl.ID, "ok"))
	if !slices.Equal(off, []string{"bad", "ok"}) {
		t.Fatalf("remove: off %v", off)
	}
	if offEnv == "" || offEnv != tl.EnvironmentID {
		t.Fatalf("remove told Early off without the tile's env: %q", offEnv)
	}
}

// The rules step runs before a start only for a tile with server ports and a
// port source list; a failure aborts the start before the container exists.
func TestRulesBeforeStart(t *testing.T) {
	l, fake, _, base := setup(t)
	fake.RunID = "c1"
	fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy"}}
	calls := 0
	var fail error
	l.Rules = func(context.Context) error { calls++; return fail }
	n := 0
	start := func(allow string) error {
		n++
		row := svc(base, fmt.Sprintf("api%d", n))
		row.PublishedPorts, row.PublishedAllow = "5432:5432", allow
		tl, err := l.Create(ctx, row)
		must(t, err)
		_, err = l.Start(ctx, tl, docker.ContainerSpec{Name: "api-1"}, io.Discard)
		return err
	}
	must(t, start(""))
	if calls != 0 {
		t.Fatalf("no list: rules ran %d times", calls)
	}
	must(t, start("10.0.0.1"))
	if calls != 1 {
		t.Fatalf("list: rules ran %d times", calls)
	}
	fail = errors.New("restore failed")
	runs := len(fake.Calls())
	if err := start("10.0.0.2"); err == nil || !strings.Contains(err.Error(), "restore failed") {
		t.Fatalf("a failed rules step did not abort the start: %v", err)
	}
	if slices.ContainsFunc(fake.Calls()[runs:], func(k dockerfake.Call) bool { return k.Method == "Run" }) {
		t.Error("a container was started despite the failed rules step")
	}
}

func TestWriteFilesRefusesOldDocker(t *testing.T) {
	l, fake, _, base := setup(t)
	base.ID = "0123456789"
	fake.Host = docker.HostInfo{Version: "25.0.3"}
	_, err := l.WriteFiles(ctx, base, "k", []byte("x"))
	if !isConflict(err) || !strings.Contains(err.Error(), "25.0.3") || !strings.Contains(err.Error(), "Docker 26") {
		t.Fatalf("err = %v", err)
	}
	for _, c := range fake.Calls() {
		if c.Method == "CreateVolume" || c.Method == "UntarVolume" {
			t.Errorf("wrote after refusing: %s", c.Method)
		}
	}
	fake.Host = docker.HostInfo{Version: "26.0.0"}
	if _, err := l.WriteFiles(ctx, base, "k", []byte("x")); err != nil {
		t.Fatal(err)
	}
}

func isInvalid(err error, field string) bool {
	bad, ok := errs.IsInvalid(err)
	return ok && bad.Field == field
}

// Validate names every refused field at once, each health number on its own
// key, and refuses an image reference or tag policy that cannot work.
func TestValidateEveryRefusal(t *testing.T) {
	row := store.Tile{
		Kind: tile.Image, ImageRef: "Bad Image!!", TagPolicy: "???", EndpointProtocol: "ftp", HealthHTTPPath: "nope",
		CPULimit: -1, MemLimitMB: -5, HealthExecCmd: "true", HealthExecIntervalS: -1, HealthExecRetries: -3, HealthHTTPTimeoutS: -1, ContainerPort: 99999,
		Volumes: "novolume", Files: "junk",
	}
	got := map[string]bool{}
	for _, bad := range errs.Invalids(tile.Validate(&row)) {
		got[bad.Field] = true
	}
	for _, f := range []string{"image", "tag_policy", "endpoint_protocol", "health.http.path", "limits.cpu", "limits.memory_mb",
		"health.exec.interval", "health.exec.retries", "health.http.timeout", "port", "volumes", "files"} {
		if !got[f] {
			t.Errorf("%s not refused; refused %v", f, got)
		}
	}
	for _, ok := range []string{"nginx:1.27", "traefik/whoami", "ghcr.io/acme/api:v2", "localhost:5000/x"} {
		row := store.Tile{Kind: tile.Image, ImageRef: ok, TagPolicy: "semver ^1.2"}
		if err := tile.Validate(&row); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
}

func TestValidateHealth(t *testing.T) {
	for _, c := range []struct {
		name  string
		edit  func(*store.Tile)
		field string // "" = accepted
	}{
		{"status 2", func(r *store.Tile) { r.HealthHTTPStatus = 2 }, ""},
		{"status 200", func(r *store.Tile) { r.HealthHTTPStatus = 200 }, ""},
		{"status 599", func(r *store.Tile) { r.HealthHTTPStatus = 599 }, ""},
		{"status 6", func(r *store.Tile) { r.HealthHTTPStatus = 6 }, "health.http.status"},
		{"status 99", func(r *store.Tile) { r.HealthHTTPStatus = 99 }, "health.http.status"},
		{"status 600", func(r *store.Tile) { r.HealthHTTPStatus = 600 }, "health.http.status"},
		{"status 700", func(r *store.Tile) { r.HealthHTTPStatus = 700 }, "health.http.status"},
		{"http timing without path", func(r *store.Tile) { r.HealthHTTPPath = ""; r.HealthHTTPRetries = 2 }, "health.http.path"},
		{"http status without path", func(r *store.Tile) { r.HealthHTTPPath = ""; r.HealthHTTPStatus = 200 }, "health.http.path"},
		{"exec timing without cmd", func(r *store.Tile) { r.HealthExecStartPeriodS = 5 }, "health.exec.cmd"},
		{"exec with cmd", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthExecStartPeriodS = 5 }, ""},
		{"whitespace cmd with timing", func(r *store.Tile) { r.HealthExecCmd = " \n"; r.HealthExecRetries = 2 }, "health.exec.cmd"},
		{"whitespace cmd alone", func(r *store.Tile) { r.HealthExecCmd = " \n" }, ""},
		{"negative http interval", func(r *store.Tile) { r.HealthHTTPIntervalS = -1 }, "health.http.interval"},
		{"huge health.http.interval", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthHTTPIntervalS = 86401 }, "health.http.interval"},
		{"huge health.http.timeout", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthHTTPTimeoutS = 9223372037 }, "health.http.timeout"},
		{"huge health.http.retries", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthHTTPRetries = 101 }, "health.http.retries"},
		{"huge health.exec.interval", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthExecIntervalS = 86401 }, "health.exec.interval"},
		{"huge health.exec.timeout", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthExecTimeoutS = 86401 }, "health.exec.timeout"},
		{"huge health.exec.retries", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthExecRetries = 101 }, "health.exec.retries"},
		{"huge health.exec.start_period", func(r *store.Tile) { r.HealthExecCmd = "true"; r.HealthExecStartPeriodS = 86401 }, "health.exec.start_period"},
		{"timings at the cap", func(r *store.Tile) {
			r.HealthExecCmd = "true"
			r.HealthHTTPIntervalS, r.HealthExecStartPeriodS, r.HealthExecRetries = 86400, 86400, 100
		}, ""},
	} {
		row := store.Tile{Kind: tile.Image, ImageRef: "nginx:1.27", TagPolicy: "semver ^1.2", HealthHTTPPath: "/z"}
		c.edit(&row)
		err := tile.Validate(&row)
		if c.field == "" && err != nil || c.field != "" && !isInvalid(err, c.field) {
			t.Errorf("%s: err %v, want field %q", c.name, err, c.field)
		}
	}
}

// A padded path or cmd is stored trimmed; a blank cmd is no check at all.
func TestValidateTrimsHealth(t *testing.T) {
	row := store.Tile{Kind: tile.Image, ImageRef: "nginx:1.27", TagPolicy: "semver ^1.2",
		HealthHTTPPath: " /healthz ", HealthExecCmd: "\tcurl -f x\n"}
	if err := tile.Validate(&row); err != nil || row.HealthHTTPPath != "/healthz" || row.HealthExecCmd != "curl -f x" {
		t.Errorf("path %q cmd %q err %v", row.HealthHTTPPath, row.HealthExecCmd, err)
	}
	row = store.Tile{Kind: tile.Image, ImageRef: "nginx:1.27", TagPolicy: "semver ^1.2", HealthExecCmd: " "}
	if err := tile.Validate(&row); err != nil || row.HealthExecCmd != "" {
		t.Errorf("blank cmd = %q err %v", row.HealthExecCmd, err)
	}
}

// Port sources are rules, not a container setting: alone they rewrite the
// node's rules; with anything else the rules come first, then the usual redeploy.
func TestPublishedAllowEffect(t *testing.T) {
	old, cur := store.Tile{PublishedPorts: "80:80"}, store.Tile{PublishedPorts: "80:80", PublishedAllow: "10.0.0.1"}
	c := tile.Diff(old, cur)
	for _, kind := range []string{tile.Service, tile.Image, tile.Operated} {
		if fx := tile.Effects(kind, c); len(fx) != 1 || fx[0] != tile.Rules {
			t.Errorf("%s: effects = %v, want rules only", kind, fx)
		}
	}
	c["port"] = true
	if fx := tile.Effects(tile.Service, c); !slices.Equal(fx, []tile.Effect{tile.Rules, tile.Route, tile.Redeploy}) {
		t.Errorf("with a port change: %v", fx)
	}
}

// Removing a published port rewrites the rules first, so the port closes at
// the edit, not at the end of the redeploy.
func TestRemovedPortEmitsRules(t *testing.T) {
	c := tile.Diff(store.Tile{PublishedPorts: "5432:5432"}, store.Tile{})
	if fx := tile.Effects(tile.Service, c); len(fx) == 0 || fx[0] != tile.Rules {
		t.Errorf("effects = %v, want rules first", fx)
	}
}

// A slice has no container, so only a moved bucket setting redeploys it (to
// re-sync its bucket); a moved default access does not.
func TestSliceBucketEffects(t *testing.T) {
	if fx := tile.Effects(tile.Slice, tile.Changed{"quota_gb": true}); len(fx) != 1 || fx[0] != tile.Redeploy {
		t.Errorf("quota_gb = %v", fx)
	}
	if fx := tile.Effects(tile.Slice, tile.Changed{"default_access": true}); len(fx) != 0 {
		t.Errorf("default_access = %v", fx)
	}
}

func called(fake *dockerfake.Fake, method string) bool {
	return slices.ContainsFunc(fake.Calls(), func(k dockerfake.Call) bool { return k.Method == method })
}

// A start of a container whose tile cannot be read aborts: the rules and the
// early entry cannot be checked.
func TestStartContainerAbortsWithoutTile(t *testing.T) {
	l, fake, _, _ := setup(t)
	l.Rules = func(context.Context) error { return nil }
	fake.Containers = []docker.Container{{ID: "c1", Labels: map[string]string{tile.LabelTile: "ghost"}}}
	if err := l.StartContainer(ctx, "ghost", "c1"); err == nil {
		t.Fatal("a start with an unreadable tile went through")
	}
	if called(fake, "Start") {
		t.Error("the container was started")
	}
}

// A started container gets its early entry as Launch does; one that cannot
// be declared goes down again.
func TestStartContainerEarlyEntry(t *testing.T) {
	l, fake, _, base := setup(t)
	tl, err := l.Create(ctx, svc(base, "api"))
	must(t, err)
	fake.Containers = []docker.Container{{ID: "c1", Labels: map[string]string{tile.LabelTile: tl.ID}}}
	var on []string
	var fail error
	l.Early = func(_ context.Context, _ store.Tile, id string, v bool) error {
		if v {
			on = append(on, id)
		}
		return fail
	}
	must(t, l.StartContainer(ctx, tl.ID, "c1"))
	if !slices.Equal(on, []string{"c1"}) {
		t.Fatalf("early entries: %v", on)
	}
	fail = errors.New("no rules")
	if err := l.StartContainer(ctx, tl.ID, "c1"); err == nil || !called(fake, "Stop") {
		t.Fatalf("a failed early entry left the container up: %v", err)
	}
}

// Two volumes of one tile back up at once: both Freezes succeed, the replica
// is paused once and stays paused until the last thaw.
func TestFreezeOverlap(t *testing.T) {
	l, fake, _, base := setup(t)
	tl := svc(base, "jelly")
	tl.ID = uuid.NewString()
	fake.Containers = []docker.Container{{
		ID: "c1", State: "running",
		Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
	}}
	count := func(m string) (n int) {
		for _, c := range fake.Calls() {
			if c.Method == m {
				n++
			}
		}
		return
	}
	thaw1, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	fake.Edit(func() { fake.Containers[0].State = "paused" })
	var wg sync.WaitGroup
	var thaw2 func() error
	var err2 error
	wg.Go(func() { thaw2, err2 = l.Freeze(ctx, []store.Tile{tl}) })
	wg.Wait()
	must(t, err2)
	_ = thaw1()
	if count("Pause") != 1 || count("Unpause") != 0 {
		t.Fatalf("after first thaw: pause %d unpause %d", count("Pause"), count("Unpause"))
	}
	_ = thaw2()
	_ = thaw2() // a repeat thaw is harmless
	if count("Pause") != 1 || count("Unpause") != 1 {
		t.Fatalf("after last thaw: pause %d unpause %d", count("Pause"), count("Unpause"))
	}

	// A failed Freeze leaves no count behind: the next one pauses afresh.
	fake.Edit(func() { fake.Containers[0].State = "running"; fake.Err = map[string]error{"Pause": errors.New("boom")} })
	if _, err := l.Freeze(ctx, []store.Tile{tl}); err == nil {
		t.Fatal("want pause error")
	}
	fake.Edit(func() { fake.Err = nil })
	thaw3, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	_ = thaw3()
	// (the failed Pause is followed by a best-effort Unpause: one extra)
	if count("Pause") != 3 || count("Unpause") != 3 {
		t.Fatalf("after failure: pause %d unpause %d", count("Pause"), count("Unpause"))
	}
	if tile.FrozenHas("c1") {
		t.Fatal("hold entry left after every thaw")
	}
}

// hungUnpause blocks Unpause of one container until its ctx ends.
type hungUnpause struct {
	*dockerfake.Fake
	id string
}

func (h hungUnpause) Unpause(ctx context.Context, id string) error {
	if id == h.id {
		<-ctx.Done()
		return ctx.Err()
	}
	return h.Fake.Unpause(ctx, id)
}

// A thaw hung on a dead node's tile does not block a Freeze of another tile.
func TestFreezeHungUnpauseDoesNotBlockOtherTile(t *testing.T) {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	l := tile.New(st.Tiles, hungUnpause{fake, "ca"}, &vipStub{set: map[string][]string{}})
	s, e := seed(t, st)
	a, b := svc(store.Tile{StackID: s, EnvironmentID: e}, "a"), svc(store.Tile{StackID: s, EnvironmentID: e}, "b")
	a.ID, b.ID = uuid.NewString(), uuid.NewString()
	fake.Containers = []docker.Container{
		{ID: "ca", State: "running", Labels: map[string]string{tile.LabelTile: a.ID, tile.LabelRole: "replica"}},
		{ID: "cb", State: "running", Labels: map[string]string{tile.LabelTile: b.ID, tile.LabelRole: "replica"}},
	}
	thawA, err := l.Freeze(ctx, []store.Tile{a})
	must(t, err)
	go func() { _ = thawA() }() // hangs in Unpause for up to the call timeout
	time.Sleep(50 * time.Millisecond)
	got := make(chan error, 1)
	go func() {
		thawB, err := l.Freeze(ctx, []store.Tile{b})
		if err == nil {
			_ = thawB()
		}
		got <- err
	}()
	select {
	case err := <-got:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Freeze of tile B blocked behind a hung Unpause of tile A")
	}
}

// slowUnpause makes Unpause of one container wait for release, then succeed.
type slowUnpause struct {
	*dockerfake.Fake
	started, release chan struct{}
}

func (h slowUnpause) Unpause(ctx context.Context, id string) error {
	select {
	case <-h.started:
	default:
		close(h.started)
	}
	<-h.release
	return h.Fake.Unpause(ctx, id)
}

// A Freeze that listed the replica as paused while a thaw is mid-Unpause still pauses it.
func TestFreezeDuringThawStillPauses(t *testing.T) {
	st := servicetest.Store(t)
	fake := dockerfake.New()
	h := slowUnpause{fake, make(chan struct{}), make(chan struct{})}
	l := tile.New(st.Tiles, h, &vipStub{set: map[string][]string{}})
	s, e := seed(t, st)
	a := svc(store.Tile{StackID: s, EnvironmentID: e}, "a")
	a.ID = uuid.NewString()
	fake.Containers = []docker.Container{
		{ID: "cz", State: "running", Labels: map[string]string{tile.LabelTile: a.ID, tile.LabelRole: "replica"}},
	}
	thaw1, err := l.Freeze(ctx, []store.Tile{a})
	must(t, err)
	fake.Edit(func() { fake.Containers[0].State = "paused" }) // what the second Freeze lists
	go func() { _ = thaw1() }()
	<-h.started
	var thaw2 func() error
	var err2 error
	done := make(chan struct{})
	go func() { thaw2, err2 = l.Freeze(ctx, []store.Tile{a}); close(done) }()
	time.Sleep(50 * time.Millisecond)
	close(h.release)
	<-done
	must(t, err2)
	n := 0
	for _, c := range fake.Calls() {
		if c.Method == "Pause" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("Pause calls = %d, want 2 (the second Freeze pauses afresh)", n)
	}
	_ = thaw2()
}

func freezeFixture(t *testing.T, id string) (*tile.Leaf, *dockerfake.Fake, store.Tile, func(string) int) {
	l, fake, _, base := setup(t)
	tl := svc(base, "frz")
	tl.ID = uuid.NewString()
	fake.Containers = []docker.Container{{
		ID: id, State: "running",
		Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
	}}
	return l, fake, tl, func(m string) (n int) {
		for _, c := range fake.Calls() {
			if c.Method == m {
				n++
			}
		}
		return
	}
}

// A failed Unpause leaves the container stuck; if it runs again by the next
// Freeze, that Freeze pauses it rather than trusting the old pause.
func TestFreezeStuckThenRunningPausesAgain(t *testing.T) {
	l, fake, tl, count := freezeFixture(t, "cs")
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	fake.Edit(func() { fake.Err = map[string]error{"Unpause": errors.New("daemon down")} })
	_ = thaw()
	fake.Edit(func() { fake.Err = nil; fake.Containers[0].State = "running" })
	thaw2, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	if count("Pause") != 2 {
		t.Fatalf("Pause calls = %d, want 2", count("Pause"))
	}
	_ = thaw2()
	if count("Unpause") != 2 {
		t.Fatalf("Unpause calls = %d, want 2 (the stuck one retried)", count("Unpause"))
	}
}

// A container something else paused is held but never unpaused here.
func TestFreezeForeignPauseIsNotUnpaused(t *testing.T) {
	l, fake, tl, count := freezeFixture(t, "cf")
	fake.Edit(func() {
		fake.Containers[0].State = "paused"
		fake.Err = map[string]error{"Pause": errors.New("container cf is already paused")}
	})
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	_ = thaw()
	if count("Unpause") != 0 {
		t.Fatalf("Unpause calls = %d, want 0", count("Unpause"))
	}
}

func TestDiffMarksEntrypoint(t *testing.T) {
	old := store.Tile{Kind: tile.Service}
	cur := old
	cur.Entrypoint = "sh -c"
	if !tile.Diff(old, cur)["entrypoint"] {
		t.Error("a changed entrypoint is not marked")
	}
	if tile.Diff(old, old)["entrypoint"] {
		t.Error("an unchanged entrypoint is marked")
	}
}

// ledger is an in-memory pause ledger.
type ledger struct {
	mu      sync.Mutex
	m       map[string]bool
	markErr error
}

func (g *ledger) Mark(_ context.Context, node, id string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.markErr != nil {
		return false, g.markErr
	}
	if g.m == nil {
		g.m = map[string]bool{}
	}
	was := g.m[node+"/"+id]
	g.m[node+"/"+id] = true
	return was, nil
}

func (g *ledger) Unmark(_ context.Context, node, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, node+"/"+id)
	return nil
}

func (g *ledger) Marked(_ context.Context, node string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for k := range g.m {
		if id, ok := strings.CutPrefix(k, node+"/"); ok {
			out = append(out, id)
		}
	}
	return out, nil
}

func (g *ledger) has(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.m["/"+id]
}

// Boot lifts only the pauses this panel recorded (a dead panel's backup): a
// pause with no record (a person's) stays, and a record of a container that is
// gone is dropped.
func TestUnpauseLeftovers(t *testing.T) {
	l, fake, _, count := freezeFixture(t, "mine")
	g := &ledger{}
	l.Ledger = g
	fake.Edit(func() {
		fake.Containers[0].State = "paused"
		fake.Containers = append(fake.Containers,
			docker.Container{ID: "manual", State: "paused", Labels: map[string]string{tile.LabelRole: "replica"}},
			docker.Container{ID: "other", State: "paused"})
	})
	_, _ = g.Mark(ctx, "", "mine")
	_, _ = g.Mark(ctx, "", "gone")
	must(t, l.Unpause(ctx))
	if count("Unpause") != 1 {
		t.Fatalf("Unpause calls = %d, want 1", count("Unpause"))
	}
	for _, c := range fake.Calls() {
		if c.Method == "Unpause" && c.Args[0] != "mine" {
			t.Fatalf("unpaused %v", c.Args)
		}
	}
	if g.has("mine") || g.has("gone") {
		t.Error("records of a released and of a gone container stayed")
	}
}

// Freeze records the pause before making it, thaw drops the record, and a
// record that cannot be written means no pause.
func TestFreezeRecordsPause(t *testing.T) {
	l, fake, tl, count := freezeFixture(t, "rec")
	g := &ledger{}
	l.Ledger = g
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	if !g.has("rec") {
		t.Fatal("pause not recorded")
	}
	must(t, thaw())
	if g.has("rec") {
		t.Fatal("record stayed after the unpause")
	}
	g.markErr = errors.New("db down")
	fake.Edit(func() { fake.Containers[0].State = "running" })
	before := count("Pause")
	if _, err := l.Freeze(ctx, []store.Tile{tl}); err == nil {
		t.Fatal("Freeze went on without a record")
	}
	if count("Pause") != before {
		t.Fatal("paused a container it could not record")
	}
}

// A thaw that fails to unpause says so and keeps the record for boot.
func TestThawErrorKeepsRecord(t *testing.T) {
	l, fake, tl, _ := freezeFixture(t, "keep")
	g := &ledger{}
	l.Ledger = g
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	fake.Edit(func() { fake.Err = map[string]error{"Unpause": errors.New("daemon down")} })
	if err := thaw(); err == nil {
		t.Error("thaw hid a failed unpause")
	}
	if !g.has("keep") {
		t.Error("record dropped while the container is still paused")
	}
}

// A node whose list answers after the boot budget ended unpauses nothing.
func TestUnpauseLeftoversAfterBudgetDoesNothing(t *testing.T) {
	l, fake, _, count := freezeFixture(t, "late")
	g := &ledger{}
	l.Ledger = g
	_, _ = g.Mark(ctx, "", "late")
	fake.Edit(func() { fake.Containers[0].State = "paused" })
	late, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.Unpause(late); err == nil {
		t.Error("a cancelled recovery reported success")
	}
	if count("Unpause") != 0 {
		t.Fatalf("Unpause calls = %d, want 0", count("Unpause"))
	}
}

// After a restart (no in-memory state, the record and the pause still there) a
// Freeze and its thaw release the pause and drop the record; a person's pause
// with no record is left paused and leaves no record.
func TestFreezeAfterRestartReleasesOwnLeftover(t *testing.T) {
	l, fake, tl, count := freezeFixture(t, "left")
	g := &ledger{}
	l.Ledger = g
	_, _ = g.Mark(ctx, "", "left") // the dead panel's record
	fake.Edit(func() {
		fake.Containers[0].State = "paused"
		fake.Err = map[string]error{"Pause": errors.New("container left is already paused")}
	})
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	must(t, thaw())
	if count("Unpause") != 1 || g.has("left") {
		t.Fatalf("Unpause calls = %d, record = %v: the leftover was not released", count("Unpause"), g.has("left"))
	}
}

func TestFreezeForeignPauseLeavesNoRecord(t *testing.T) {
	l, fake, tl, count := freezeFixture(t, "person")
	g := &ledger{}
	l.Ledger = g
	fake.Edit(func() {
		fake.Containers[0].State = "paused"
		fake.Err = map[string]error{"Pause": errors.New("container person is already paused")}
	})
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	if g.has("person") {
		t.Fatal("a person's pause got a record")
	}
	must(t, thaw())
	if count("Unpause") != 0 {
		t.Fatal("a person's pause was lifted")
	}
}

// A pause that errors and cannot be undone says the container may still be
// paused and keeps its record.
func TestFreezeAmbiguousPauseAndFailedUndo(t *testing.T) {
	l, fake, tl, _ := freezeFixture(t, "amb")
	g := &ledger{}
	l.Ledger = g
	fake.Edit(func() {
		fake.Err = map[string]error{"Pause": errors.New("timeout"), "Unpause": errors.New("daemon down")}
	})
	_, err := l.Freeze(ctx, []store.Tile{tl})
	if err == nil || !strings.Contains(err.Error(), "may still be paused") {
		t.Fatalf("err = %v", err)
	}
	if !g.has("amb") {
		t.Fatal("record dropped for a container that may be paused")
	}
}

// Boot recovery waits for a Freeze that holds the container and leaves it.
func TestUnpauseSkipsContainerAFreezeHolds(t *testing.T) {
	l, fake, tl, count := freezeFixture(t, "held")
	g := &ledger{}
	l.Ledger = g
	thaw, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	fake.Edit(func() { fake.Containers[0].State = "paused" })
	must(t, l.Unpause(ctx))
	if count("Unpause") != 0 {
		t.Fatal("recovery unpaused a container a live Freeze holds")
	}
	must(t, thaw())
}

// failingMarked is a ledger whose Marked read always fails.
type failingMarked struct{ *ledger }

func (f failingMarked) Marked(context.Context, string) ([]string, error) {
	return nil, errors.New("settings down")
}

// A thaw that releases nothing never reads the records: with two overlapping
// Freezes the first thaw (count 2 to 1) succeeds although the ledger is down.
func TestThawReadsRecordsOnlyWhenACountReachesZero(t *testing.T) {
	l, _, tl, count := freezeFixture(t, "two")
	l.Ledger = failingMarked{&ledger{}}
	thaw1, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	thaw2, err := l.Freeze(ctx, []store.Tile{tl})
	must(t, err)
	if err := thaw1(); err != nil {
		t.Fatalf("first thaw failed on a ledger it did not need: %v", err)
	}
	if count("Unpause") != 0 {
		t.Fatal("unpaused while another backup holds it")
	}
	if err := thaw2(); err == nil {
		t.Error("the last thaw hid a failed record read")
	}
	// a Freeze of nothing needs no ledger at all
	thaw3, err := l.Freeze(ctx, nil)
	must(t, err)
	must(t, thaw3())
}

// A move unpauses a backup's pause through the leaf: the pause record goes
// with it, so a boot never unpauses a container the move stopped.
func TestReleaseUnpausesAndDropsTheRecord(t *testing.T) {
	l, fake, _, count := freezeFixture(t, "mine")
	g := &ledger{}
	l.Ledger = g
	fake.Edit(func() { fake.Containers[0].State = "paused" })
	_, _ = g.Mark(ctx, "", "mine")
	must(t, l.Release(ctx, "mine"))
	if count("Unpause") != 1 || g.has("mine") {
		t.Fatalf("unpause calls %d, record kept %v", count("Unpause"), g.has("mine"))
	}
}
