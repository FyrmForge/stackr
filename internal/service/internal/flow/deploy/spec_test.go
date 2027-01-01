package deploy

import (
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestSpecEntrypoint(t *testing.T) {
	ep, _ := splitCommand("sh -c")
	cmd, _ := splitCommand("'echo hi'")
	got := spec(store.Tile{}, resolved{entrypoint: ep, cmd: cmd})
	if !slices.Equal(got.Entrypoint, []string{"sh", "-c"}) || !slices.Equal(got.Cmd, []string{"echo hi"}) {
		t.Errorf("entrypoint %q cmd %q", got.Entrypoint, got.Cmd)
	}
	if got := spec(store.Tile{}, resolved{}); got.Entrypoint != nil {
		t.Errorf("empty entrypoint = %q, want nil", got.Entrypoint)
	}
}

// A grant is bound to this fingerprint: an unset entrypoint must keep the
// value from before the field existed, or every host grant drops at upgrade.
func TestTileSourceEntrypoint(t *testing.T) {
	base := store.Tile{ImageRef: "nginx:1", Command: "run"}
	// sha256("nginx:1\x00run")[:6], computed before the entrypoint existed.
	if got, want := tileSource(base), "ecfd58186ed5"; got != want {
		t.Errorf("fingerprint with no entrypoint = %s, want %s", got, want)
	}
	with := base
	with.Entrypoint = "sh -c"
	if tileSource(with) == tileSource(base) {
		t.Error("a set entrypoint does not change the fingerprint")
	}
}

func TestTileSourceEntrypointCanonical(t *testing.T) {
	base := store.Tile{ImageRef: "nginx:1", Command: "run"}
	fp := func(ep string) string { x := base; x.Entrypoint = ep; return tileSource(x) }
	list := JoinCommand([]string{"sh", "-c", "echo hi"}) // what a stack-file list is stored as
	for _, same := range []string{"sh  -c   'echo hi'", " sh -c \"echo hi\" ", "sh\t-c 'echo hi'"} {
		if fp(same) != fp(list) {
			t.Errorf("%q fingerprints differently from %q", same, list)
		}
	}
	if fp("sh -c 'echo ho'") == fp(list) {
		t.Error("different entrypoint, same fingerprint")
	}
	if fp("   ") != tileSource(base) {
		t.Error("blank entrypoint changed the fingerprint")
	}
}

func TestSplitCommandAndPorts(t *testing.T) {
	for in, want := range map[string][]string{
		`--config.file=/etc/p.yml --web.listen-address=":9090"`: {"--config.file=/etc/p.yml", "--web.listen-address=:9090"},
		`sh -c 'echo "hi there"'`:                               {"sh", "-c", `echo "hi there"`},
		`a\ b c`:                                                {"a b", "c"},
	} {
		if got, err := splitCommand(in); err != nil || !slices.Equal(got, want) {
			t.Errorf("splitCommand(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := splitCommand(`echo "open`); err == nil {
		t.Error("unterminated quote accepted")
	}
	p, warn := publishedPorts("8080:80\n5353:53/udp\n53:53\n53:53/udp\nbad")
	if p["8080"] != "80" || p["5353/udp"] != "53/udp" || p["53"] != "53" || p["53/udp"] != "53/udp" || len(warn) != 1 {
		t.Errorf("ports = %v, warn %v", p, warn)
	}
	if RepoOf("localhost:5000/a/b:1") != "localhost:5000/a/b" || RepoOf("nginx@sha256:x") != "nginx" {
		t.Error("repoOf")
	}
}

// A replica names the ref it was started for: the pinned one when the deploy
// knows it, else the image it runs.
func TestSpecRefLabel(t *testing.T) {
	got := spec(store.Tile{}, resolved{image: "nginx:1", pinRef: "nginx@sha256:one"}).Labels[LabelRef]
	if got != "nginx@sha256:one" {
		t.Errorf("label = %q; want the pinned ref", got)
	}
	got = spec(store.Tile{}, resolved{image: "nginx:1"}).Labels[LabelRef]
	if got != "nginx:1" {
		t.Errorf("label = %q; want the image", got)
	}
}

// A bridge or host-network tile drops NET_RAW; a privileged one keeps it.
func TestSpecDropsNetRaw(t *testing.T) {
	for name, c := range map[string]struct {
		r    resolved
		drop bool
	}{
		"bridge":     {resolved{}, true},
		"host net":   {resolved{hostNet: true}, true},
		"privileged": {resolved{privileged: true}, false},
	} {
		if got := slices.Contains(spec(store.Tile{}, c.r).CapDrop, "NET_RAW"); got != c.drop {
			t.Errorf("%s: dropped = %v", name, got)
		}
	}
}

// An engine's own restart policy wins over the tile row's: postgres members
// are "no", started only by the panel.
func TestSpecRestart(t *testing.T) {
	row := store.Tile{RestartPolicy: "always"}
	if got := spec(row, resolved{}).Restart; got != "unless-stopped" {
		t.Errorf("a tile's restart = %q, want unless-stopped", got)
	}
	if got := spec(row, resolved{restart: "no"}).Restart; got != "no" {
		t.Errorf("an engine's restart = %q, want no", got)
	}
	// an imported engine's "always" must become unless-stopped, or docker
	// starts a stopped engine after a daemon restart
	if got := spec(row, resolved{restart: "always"}).Restart; got != "unless-stopped" {
		t.Errorf("an imported engine's always = %q, want unless-stopped", got)
	}
	if got := spec(row, resolved{restart: "on-failure"}).Restart; got != "on-failure" {
		t.Errorf("an engine's on-failure = %q, want on-failure", got)
	}
	if got := spec(store.Tile{}, resolved{}).Restart; got != "unless-stopped" {
		t.Errorf("no policy at all = %q, want unless-stopped", got)
	}
}

func TestJoinCommandRoundTrip(t *testing.T) {
	for _, want := range [][]string{
		{"sh", "-c"},
		{"echo", "a b", "c"},
		{"it's", `say "hi"`},
		{`a\b`, ``, `both ' and "`},
		{"tab\there"},
	} {
		got, err := SplitCommand(JoinCommand(want))
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("round trip of %q = %q (%q), %v", want, got, JoinCommand(want), err)
		}
	}
}
