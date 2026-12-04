package store_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// The tile ingress columns write and read back; an unset one reads as nil.
func TestTileIngressColumns(t *testing.T) {
	ctx := context.Background()
	env := servicetest.New(t)
	org := env.Org(t, "acme")
	conn := env.Connector(t, org, "s")
	s := env.Store

	facts := store.Facts{{Label: "SSL mode", Value: "Flexible", Warning: "Set Full.", LinkLabel: "Open", LinkURL: "https://x.test"}}
	dd := store.DNSDomain{ID: uuid.NewString(), ConnectorID: conn, OrgID: &org, Name: "vulpe.dev", TileIngress: "proxy", Facts: facts, CreatedAt: t0}
	if err := s.DNSDomains.Create(ctx, dd); err != nil {
		t.Fatal(err)
	}
	got, err := s.DNSDomains.Get(ctx, dd.ID)
	if err != nil || got.TileIngress != "proxy" || !reflect.DeepEqual(got.Facts, facts) {
		t.Fatalf("dns domain = %+v, %v", got, err)
	}

	rec := store.DNSRecord{ID: uuid.NewString(), DNSDomainID: &dd.ID, Zone: "vulpe.dev", Name: "a", Type: "A", Value: "1.2.3.4", TTL: 1, Kind: store.RecordApp, CreatedAt: t0, Options: store.RecordOptions{"proxied": "true"}}
	bare := rec
	bare.ID, bare.Name, bare.Options = uuid.NewString(), "b", nil
	for _, r := range []store.DNSRecord{rec, bare} {
		if err := s.DNSRecords.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := s.DNSRecords.List(ctx)
	if err != nil || len(rs) != 2 {
		t.Fatalf("records = %+v, %v", rs, err)
	}
	for _, r := range rs {
		want := store.RecordOptions(nil)
		if r.ID == rec.ID {
			want = rec.Options
		}
		if !reflect.DeepEqual(r.Options, want) {
			t.Errorf("%s options = %v, want %v", r.Name, r.Options, want)
		}
	}
}
