package service

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// planWithRows is the plan of a stack file whose rows are newRows, over stored rows oldRows (host, path, ingress).
func planWithRows(t *testing.T, oldRows [][3]string, newRows [][2]string, bare ...string) *Plan {
	w := newWorld(t)
	ctx := context.Background()
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	tl := w.promoteTile(t, "mon", "    mon:\n      image: nginx:1\n      port: 80\n")
	for i, r := range oldRows {
		must(t, w.st.Domains.Create(ctx, store.Domain{ID: "a" + string(rune('0'+i)), TileID: tl.ID, Host: r[0], Path: r[1], HTTPS: true, ProxyJSON: "{}", TileIngress: r[2], CreatedAt: time.Now()}))
	}
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		y := "version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n    mon:\n      image: nginx:1\n      port: 80\n      domains:\n"
		for _, r := range newRows {
			y += "        - host: " + r[0] + "\n          path: " + r[1] + "\n"
			for _, o := range oldRows {
				if o[0] == r[0] && o[2] != "" && !slices.Contains(bare, r[1]) {
					y += "          tile_ingress: " + o[2] + "\n"
					break
				}
			}
		}
		return []byte(y), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c2"}})
	must(t, err)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel.ID)
	must(t, err)
	return pp.Plan
}

func TestStackFileSplitOfAPrivateSiteNamesEveryNewHost(t *testing.T) {
	t.Parallel()
	p := planWithRows(t, [][3]string{{"app.example.org", "/app", "tailscale"}}, [][2]string{{"n1.example.org", "/app"}, {"n2.example.org", "/app"}})
	if got := strings.Join(p.Opens, ","); got != "n1.example.org,n2.example.org" {
		t.Errorf("split: opens = %q, want both new hosts", got)
	}
}

func TestStackFileMergeOfPrivateSitesIntoAPublicHostNamesIt(t *testing.T) {
	t.Parallel()
	p := planWithRows(t, [][3]string{{"app.example.org", "/app", "tailscale"}, {"b.example.org", "/app", "tailscale"}}, [][2]string{{"n1.example.org", "/app"}})
	if got := strings.Join(p.Opens, ","); got != "n1.example.org" {
		t.Errorf("merge: opens = %q, want n1.example.org", got)
	}
}

// A private path that moves to a new public host while another path of its old
// host stays is still an opening: the moved path was private, it is public now.
func TestStackFileMovingOnePathOffAPrivateHostNamesTheNewHost(t *testing.T) {
	t.Parallel()
	p := planWithRows(t,
		[][3]string{{"app.example.org", "/app", "tailscale"}, {"app.example.org", "/other", "tailscale"}},
		[][2]string{{"n1.example.org", "/app"}, {"app.example.org", "/other"}}, "/other")
	// (the staying path names no pick here, as no Tailscale is connected in this world: it is named too)
	if len(p.Blockers) > 0 || !slices.Contains(p.Opens, "n1.example.org") {
		t.Errorf("opens = %v, blockers %v, want n1.example.org named", p.Opens, p.Blockers)
	}
}
