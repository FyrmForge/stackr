package volume_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// Each rule of a share row refuses; a good row of each kind passes.
func TestCheckShare(t *testing.T) {
	ok := func(sp volume.ShareSpec) volume.ShareSpec { return sp }
	good := []volume.ShareSpec{
		ok(volume.ShareSpec{Slug: "media", Kind: "nfs", Source: "nas:/export", Options: "nfsvers=4"}),
		ok(volume.ShareSpec{Slug: "tuned", Kind: "nfs", Source: "nas:/export", Options: "noac,sync"}),
		ok(volume.ShareSpec{Slug: "docs", Kind: "smb", Source: "//nas/docs/x", User: "bob",
			PasswordRef: "${{ org.params.nas.pw }}"}),
		ok(volume.ShareSpec{Slug: "pub", Kind: "smb", Source: "//nas/pub"}),
	}
	for _, sp := range good {
		if err := volume.CheckShare(sp); err != nil {
			t.Errorf("%+v: %v", sp, err)
		}
	}
	for name, sp := range map[string]volume.ShareSpec{
		"bad slug":        {Slug: "Bad Name", Kind: "nfs", Source: "nas:/e"},
		"bad kind":        {Slug: "a", Kind: "ftp", Source: "nas:/e"},
		"nfs source":      {Slug: "a", Kind: "nfs", Source: "//nas/e"},
		"smb source":      {Slug: "a", Kind: "smb", Source: "nas:/e"},
		"nfs creds":       {Slug: "a", Kind: "nfs", Source: "nas:/e", User: "bob"},
		"user no pass":    {Slug: "a", Kind: "smb", Source: "//nas/e", User: "bob"},
		"literal pass":    {Slug: "a", Kind: "smb", Source: "//nas/e", User: "bob", PasswordRef: "hunter2"},
		"server pass":     {Slug: "a", Kind: "smb", Source: "//nas/e", User: "bob", PasswordRef: "${{ server.params.nas.pw }}"},
		"server user":     {Slug: "a", Kind: "smb", Source: "//nas/e", User: "${{ server.params.nas.user }}", PasswordRef: "${{ org.params.nas.pw }}"},
		"options space":   {Slug: "a", Kind: "nfs", Source: "nas:/e", Options: "ro nolock"},
		"options device":  {Slug: "a", Kind: "nfs", Source: "nas:/e", Options: "device=/x"},
		"options secrets": {Slug: "a", Kind: "smb", Source: "//nas/e", Options: "password=x"},
		"options unknown": {Slug: "a", Kind: "nfs", Source: "nas:/e", Options: "ro,bind"},
		"smb noac":        {Slug: "a", Kind: "smb", Source: "//nas/e", Options: "noac"},
		"smb sync":        {Slug: "a", Kind: "smb", Source: "//nas/e", Options: "sync"},
		"options foreign": {Slug: "a", Kind: "nfs", Source: "nas:/e", Options: "cache=none"},
		"options value":   {Slug: "a", Kind: "smb", Source: "//nas/e", Options: "vers=3.0/../x"},
	} {
		if err := volume.CheckShare(sp); err == nil {
			t.Errorf("%s: accepted %+v", name, sp)
		}
	}
}

// A slug is the org's own; another org may reuse it; updates keep id and slug.
func TestShareRows(t *testing.T) {
	st := storetest.Store(t)
	l := volume.New(st.Volumes, dockerfake.New()).WithShares(st.Shares)
	for _, id := range []string{"o1", "o2"} {
		if err := st.Orgs.Create(ctx, store.Org{ID: id, Name: id, Slug: id, EnvColors: "{}", Settings: "{}",
			CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	sp := volume.ShareSpec{Slug: "media", Kind: "nfs", Source: "nas:/e"}
	s, err := l.CreateShare(ctx, "o1", sp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateShare(ctx, "o1", sp); err == nil {
		t.Error("a duplicate slug in one org was accepted")
	}
	if _, err := l.CreateShare(ctx, "o2", sp); err != nil {
		t.Errorf("another org's slug: %v", err)
	}
	if _, err := l.ShareOf(ctx, "o2", s.ID); err == nil {
		t.Error("o2 reached o1's share by id")
	}
	sp.Source = "nas2:/e"
	up, err := l.UpdateShare(ctx, s, sp)
	if err != nil || up.ID != s.ID || up.Source != "nas2:/e" {
		t.Errorf("update = %+v, %v", up, err)
	}
	if err := l.DeleteShare(ctx, s, []string{"web"}); err == nil {
		t.Error("deleted while mounted")
	}
	if err := l.DeleteShare(ctx, s, nil); err != nil {
		t.Error(err)
	}
}

// shareWorld is org o1 with an NFS share "media" and docker volumes labelled
// for it: one a tile row still names, one nothing names.
func sweepWorld(t *testing.T) (*volume.Leaf, *dockerfake.Fake, store.Share, string, string) {
	t.Helper()
	st := storetest.Store(t)
	d := dockerfake.New()
	l := volume.New(st.Volumes, d).WithShares(st.Shares)
	if err := st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "o1", Slug: "o1", EnvColors: "{}", Settings: "{}",
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s, err := l.CreateShare(ctx, "o1", volume.ShareSpec{Slug: "media", Kind: "nfs", Source: "nas:/e"})
	if err != nil {
		t.Fatal(err)
	}
	live, gone := volume.ShareVolumeName(s, "a"), volume.ShareVolumeName(s, "b")
	lbl := map[string]string{volume.ShareLabel: s.ID}
	d.Volumes = []docker.VolumeInfo{
		{Name: live, Labels: lbl},
		{Name: gone, Labels: lbl},
		{Name: "stackr-share-other-x", Labels: map[string]string{volume.ShareLabel: "other"}},
		{Name: "stackr-vol-c", Labels: map[string]string{"stackr.volume": "c"}},
	}
	return l, d, s, live, gone
}

func removedVolumes(d *dockerfake.Fake) []string {
	var out []string
	for _, c := range d.Calls() {
		if c.Method == "RemoveVolume" {
			out = append(out, c.Args[0])
		}
	}
	return out
}

// A deploy-made volume of a tile row that still names it survives a sweep
// even though no container holds it yet (the image is still pulling); the
// volume no row names goes; another org's and plain volumes are untouched.
func TestSweepSharesKeepsRowVolumes(t *testing.T) {
	l, d, _, _, gone := sweepWorld(t)
	held, err := l.SweepShares(ctx, "o1", []volume.ShareUse{{Share: "media", Sub: "a"}})
	if err != nil || len(held) != 0 {
		t.Fatalf("sweep = %v, %v", held, err)
	}
	if got := removedVolumes(d); len(got) != 1 || got[0] != gone {
		t.Errorf("removed %v, want only %s", got, gone)
	}
}

// Docker's in-use refusal means held (named, row-less volume stays); any
// other error comes back as an error.
func TestSweepSharesErrors(t *testing.T) {
	l, d, _, _, gone := sweepWorld(t)
	d.Err = map[string]error{"RemoveVolume": errors.New("remove x: volume is in use")}
	held, err := l.SweepShares(ctx, "o1", nil)
	if err != nil || len(held) != 2 {
		t.Fatalf("in-use sweep = %v, %v", held, err)
	}
	if !slices.Contains(held, gone) {
		t.Errorf("held %v lacks %s", held, gone)
	}
	d.Err = map[string]error{"RemoveVolume": errors.New("Cannot connect to the Docker daemon")}
	if _, err = l.SweepShares(ctx, "o1", nil); err == nil {
		t.Error("a daemon error was reported as held")
	}
	d.Err = map[string]error{"RemoveVolume": context.Canceled}
	if _, err = l.SweepShares(ctx, "o1", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled sweep err = %v", err)
	}
}

// ReconcileShares removes the volumes of a deleted share and an old recipe,
// keeps the ones a row names, and leaves plain volumes alone; a held one is
// reported, a daemon error is an error.
func TestReconcileShares(t *testing.T) {
	l, d, s, live, gone := sweepWorld(t)
	uses := map[string][]volume.ShareUse{"o1": {{Share: "media", Sub: "a"}}}
	held, err := l.ReconcileShares(ctx, uses)
	if err != nil || len(held) != 0 {
		t.Fatalf("reconcile = %v, %v", held, err)
	}
	if got := removedVolumes(d); !slices.Equal(got, []string{gone, "stackr-share-other-x"}) {
		t.Errorf("removed %v, want the old recipe's and the unknown share's", got)
	}
	if err := l.DeleteShare(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	d.Err = map[string]error{"RemoveVolume": errors.New("remove x: volume is in use")}
	if held, err = l.ReconcileShares(ctx, uses); err != nil || !slices.Contains(held, live) {
		t.Errorf("held = %v, %v, want %s among them", held, err, live)
	}
	d.Err = map[string]error{"RemoveVolume": errors.New("Cannot connect to the Docker daemon")}
	if _, err = l.ReconcileShares(ctx, uses); err == nil {
		t.Error("a daemon error was reported as held")
	}
}

// The volume name follows the share's refs, not the expanded secret: a
// rotated password mounts the same volume.
func TestShareVolumeNameIgnoresSecretValue(t *testing.T) {
	l, d, _, _, _ := sweepWorld(t)
	s := store.Share{ID: "s1", Slug: "docs", Kind: volume.SMB, Source: "//nas/docs", User: "bob",
		PasswordRef: "${{ org.params.nas.pw }}"}
	a, err := l.EnsureShare(ctx, s, "x", "", "bob", "old")
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.EnsureShare(ctx, s, "x", "", "bob", "new")
	if err != nil || a != b {
		t.Errorf("names %q, %q (%v)", a, b, err)
	}
	if a != volume.ShareVolumeName(s, "x") {
		t.Errorf("%q is not ShareVolumeName", a)
	}
	_ = d
	s.PasswordRef = "${{ org.params.nas.pw2 }}"
	if volume.ShareVolumeName(s, "x") == a {
		t.Error("another password ref kept the name")
	}
}

// A row saved before the options allowlist reads back without the options
// CheckShare would refuse, so its next edit saves.
func TestShareOldOptionsReadClean(t *testing.T) {
	st := storetest.Store(t)
	l := volume.New(st.Volumes, dockerfake.New()).WithShares(st.Shares)
	if err := st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "o1", Slug: "o1", EnvColors: "{}", Settings: "{}",
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	old := store.Share{ID: "s1", OrgID: "o1", Slug: "media", Kind: "nfs", Source: "nas:/e", Options: "ro,bind,nfsvers=4,x=/../y", CreatedAt: time.Now()}
	if err := st.Shares.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	s, err := l.ShareOf(ctx, "o1", "media")
	if err != nil || s.Options != "ro,nfsvers=4" {
		t.Fatalf("read = %q, %v", s.Options, err)
	}
	if _, err := l.UpdateShare(ctx, s, volume.ShareSpec{Kind: s.Kind, Source: s.Source, Options: s.Options}); err != nil {
		t.Errorf("edit of an old row: %v", err)
	}
}

func TestShareDenied(t *testing.T) {
	got := volume.ShareDenied(store.Share{Slug: "media", Source: "nas:/export"})
	want := "The NAS refused access to share media (nas:/export). It likely maps root to nobody: give Other read and execute on the export's top folder, or set maproot."
	if got != want {
		t.Fatalf("got %q", got)
	}
}

func TestShareDeniedSMB(t *testing.T) {
	got := volume.ShareDenied(store.Share{Slug: "media", Kind: volume.SMB, Source: "nas/export"})
	want := "The NAS refused the login or access for share media (nas/export)."
	if got != want {
		t.Fatalf("got %q", got)
	}
}

func TestMaskMount(t *testing.T) {
	for _, pass := range []string{`p"w`, `p'w`, `a=b`, `back\slash`, `p:w`, `"quoted"`, `x"y'z=\`} {
		for _, raw := range []string{
			`error while mounting volume: mount //nas/x:/var/lib/docker/volumes/v/_data, data: username=bob,password=` + pass + `,addr=10.0.0.5: permission denied`,
			`mount error(13): Permission denied; mount -t cifs -o "username=bob,password=` + pass + `" //nas/x /mnt`,
			`failed: password="` + pass + `" refused`,
			`opts were ` + pass + ` end`,
		} {
			got := volume.MaskMount(raw, pass)
			if strings.Contains(got, pass) || strings.Contains(got, "bob") {
				t.Fatalf("leaked %q from %q: %q", pass, raw, got)
			}
		}
	}
	// A known user name is masked by position only, never inside a host path.
	if got := volume.MaskMount(`mount //bob.nas/bob: failed, username=bob`, "pw"); !strings.Contains(got, "//bob.nas/bob") || strings.Contains(got, "username=bob") {
		t.Fatalf("got %q", got)
	}
	// Whitespace and commas cannot go in a login, so no mask has to cope.
	for _, bad := range []string{"a\tb", "a\rb", "a b", "a,b"} {
		if _, err := volume.ShareOpts(store.Share{Kind: volume.SMB, Source: "//nas/x"}, "", "", "bob", bad); err == nil {
			t.Errorf("password %q accepted", bad)
		}
	}
	// Without known secrets the driver option text still goes.
	got := volume.MaskMount(`mount //nas/x, data: username=bob,password=a"b\c=d,addr=1.2.3.4: permission denied`)
	if strings.Contains(got, "bob") || strings.Contains(got, `a"b`) || !strings.Contains(got, "permission denied") {
		t.Fatalf("got %q", got)
	}
}

// A share test's fresh probe volume survives both sweeps; one a crash leaked
// (old) is cleared.
func TestSweepsSkipLiveProbeVolume(t *testing.T) {
	l, d, s, _, _ := sweepWorld(t)
	lbl := map[string]string{volume.ShareLabel: s.ID}
	d.Volumes = []docker.VolumeInfo{
		{Name: "stackr-sharetest-new", Labels: lbl, Created: time.Now().Format(time.RFC3339Nano)},
		{Name: "stackr-sharetest-old", Labels: lbl, Created: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)},
		{Name: "stackr-sharetest-notime", Labels: lbl}, // no timestamp: sweepable, never live forever
	}
	if _, err := l.SweepShares(ctx, "o1", nil); err != nil {
		t.Fatal(err)
	}
	if got := removedVolumes(d); len(got) != 2 || !slices.Contains(got, "stackr-sharetest-old") || !slices.Contains(got, "stackr-sharetest-notime") {
		t.Errorf("SweepShares removed %v, want the old and the timeless probe", got)
	}
	d.Volumes = append(d.Volumes[:1], docker.VolumeInfo{Name: "stackr-sharetest-old", Labels: lbl, Created: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)})
	before := len(removedVolumes(d))
	if _, err := l.ReconcileShares(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := removedVolumes(d)[before:]; len(got) != 1 || got[0] != "stackr-sharetest-old" {
		t.Errorf("ReconcileShares removed %v, want only the old probe", got)
	}
}
