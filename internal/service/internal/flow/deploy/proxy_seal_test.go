package deploy_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A row the plan did not see when it decided what is closed (saved after, or
// changed) never renders public: the host is closed at build time. A row the
// seals match, and a build with no seals, are left as they were.
func TestProxyConfigClosesRowsTheClosedSetNeverSaw(t *testing.T) {
	w := setup(t)
	in := domain.Install{AdminListen: "127.0.0.1:2019", TLSOff: true}
	d := store.Domain{ID: uuid.NewString(), TileID: w.tile.ID, Host: "late.example.com", ContainerPort: 80, CreatedAt: time.Now()}
	must(t, w.st.Domains.Create(ctx, d))

	cfg, err := w.f.ProxyConfig(ctx, in, nil)
	must(t, err)
	if strings.Contains(string(cfg), `"status_code":403`) {
		t.Fatalf("no seals changed the config: %s", cfg)
	}
	in.RowSeals = domain.HostSeals([]store.Domain{d})
	cfg, err = w.f.ProxyConfig(ctx, in, nil)
	must(t, err)
	if strings.Contains(string(cfg), `"status_code":403`) {
		t.Fatalf("a matching seal closed the host: %s", cfg)
	}
	in.RowSeals = map[string]string{} // the plan was read before the row existed
	cfg, err = w.f.ProxyConfig(ctx, in, nil)
	must(t, err)
	if !strings.Contains(string(cfg), `"host":["late.example.com","late.example.com."]`) || !strings.Contains(string(cfg), `"status_code":403`) {
		t.Fatalf("a host the plan never saw is not closed: %s", cfg)
	}
	d.TileIngress = "tailscale" // a pick saved after the plan was read
	must(t, w.st.Domains.Update(ctx, d))
	in.RowSeals = domain.HostSeals([]store.Domain{{ID: d.ID, Host: d.Host}})
	cfg, err = w.f.ProxyConfig(ctx, in, nil)
	must(t, err)
	if !strings.Contains(string(cfg), `"status_code":403`) {
		t.Fatalf("a row changed since the plan is not closed: %s", cfg)
	}
}
