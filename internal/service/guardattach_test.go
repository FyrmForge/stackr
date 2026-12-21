package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Who else holds a host is read again under the ingress lock on attach: another org that takes the name while the provider is asked wins.
func TestAttachOwnershipIsCheckedAgainUnderTheLock(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	ctx := context.Background()
	theirs := z.env.Tile(t, z.other)
	z.env.DNS.AfterNextGet(func() {
		must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "theirs", TileID: theirs.ID, Host: "third.acme.dev", Path: "/login", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	})
	d, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Host: "third.acme.dev", Path: "/", Port: 80})
	if err == nil {
		t.Fatalf("attach took %s that another org took while the provider was asked", d.Host)
	}
}
