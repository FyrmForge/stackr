package service_test

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

func TestPrivateDNSRecordStaysOutOfPublicProvider(t *testing.T) {
	r := newTSRig(t)
	ctx := t.Context()
	r.seed(t, "wiki.acme.dev")
	const idPrefix = "wiki.acme.dev"
	id := idPrefix + r.dev.ID
	seed, err := r.env.Store.Domains.Get(ctx, id)
	must(t, err)
	seed.ContainerPort = 80
	must(t, r.env.Store.Domains.Update(ctx, seed))
	r.env.Orch.WaitDNS()
	r.env.DNS.AfterNextGet(func() { t.Error("saving private data read from the public provider") })
	record, err := r.env.Orch.AddTileDomainRecord(ctx, r.dev.ID, id, service.CustomRecordIn{
		Type: "TXT", Value: "environment=development",
	})
	must(t, err)
	if record.Written || !strings.Contains(record.Note, "Public DNS verification cannot read") {
		t.Fatalf("record does not describe its private destination: %+v", record)
	}
	r.env.DNS.AfterNextGet(nil)
	must(t, r.env.Orch.ReconcileDNSForTest(ctx))
	r.env.Orch.WaitDNS()
	if got := count(r.env.DNS.Records["acme.dev"], "wiki", "TXT", "environment=development"); got != 0 {
		t.Fatalf("private TXT was published publicly %d times", got)
	}
	row, err := r.env.Store.Domains.Get(ctx, id)
	must(t, err)
	if len(row.Records) != 1 || !row.Records[0].PrivateOnly {
		t.Fatalf("private record provenance was not persisted: %+v", row.Records)
	}
	out, err := r.env.Orch.TileDomainRecords(ctx, r.dev.ID, id)
	must(t, err)
	if !strings.Contains(out.Source, "tailnet") || len(out.Records) != 1 {
		t.Fatalf("record list = %+v", out)
	}
	_, err = r.env.Orch.SetDomainTileIngress(ctx, id, "direct")
	if err == nil || !strings.Contains(err.Error(), "private custom records") {
		t.Fatalf("opening a private name with custom data: %v", err)
	}
}
