package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// A connection whose kind is not loaded still needs a proof: an unknown kind
// is never trusted.
func TestAnUnknownKindNeedsAProof(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	if !env.Orch.ProofNeeded(ctx, &acme, id, "acme.dev") {
		t.Fatal("setup: an org's own kind needs a proof")
	}
	c, err := env.Orch.ConnectorAt(ctx, &acme, id)
	if err != nil {
		t.Fatal(err)
	}
	if !env.Orch.RemoveConnectorKind(c.Kind) {
		t.Fatal("setup: the kind was not registered")
	}
	if !env.Orch.ProofNeeded(ctx, &acme, id, "acme.dev") {
		t.Error("a connection of a kind that is not loaded was not asked for a proof")
	}
}

// The overlap rule is read again together with the insert: a domain another
// owner got managed while the proof ran stops the insert.
func TestAnOverlapMadeDuringTheProofStopsTheInsert(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	env.DNS.Zones = append(env.DNS.Zones, service.DNSZone{Name: "team.acme.dev", OurDNS: true})
	ctx := context.Background()
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	made := false
	env.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(_ context.Context, name string) ([]string, error) {
			if !made { // the first look: the server manages a domain below the one being proven
				made = true
				if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "team.acme.dev", nil); err != nil {
					t.Error(err)
				}
			}
			label, zone, _ := strings.Cut(strings.TrimSuffix(name, "."), ".")
			for _, r := range env.DNS.Zone(zone) {
				if r.Type == "TXT" && r.Name == label {
					return []string{r.Data}, nil
				}
			}
			return nil, nil
		},
		Waits: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
		Limit: 5 * time.Second,
		Cool:  time.Nanosecond,
	})
	_, err = env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
	var r errs.Refused
	if !errors.As(err, &r) {
		t.Fatalf("manage = %v", err)
	}
	if rows, _ := env.Store.DNSDomains.ListByConnector(ctx, id); len(rows) != 0 {
		t.Errorf("acme.dev was managed over the other owner's domain: %v", rows)
	}
}

// A domain that is unmanaged while a re-share waits for its row does not come
// back: it would be managed again without a proof.
func TestAReshareOfARowThatWentDoesNotBringItBack(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	ctx := context.Background()
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	row, err := env.Store.DNSDomains.GetByName(ctx, "acme.dev")
	if err != nil {
		t.Fatal(err)
	}
	proofs := len(pr.Lookups)
	release := env.Orch.HoldDNSRowForTest(row.ID)
	done := make(chan error, 1)
	go func() {
		_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
		done <- err
	}()
	for !env.Orch.ManagingForTest(id, "acme.dev") {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // it has read the row and waits for the lock
	if err := env.Store.DNSDomains.Delete(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err == nil {
		t.Error("the re-share went on")
	}
	if rows, _ := env.Store.DNSDomains.ListByConnector(ctx, id); len(rows) != 0 || len(pr.Lookups) != proofs {
		t.Errorf("the row came back (%d rows) with %d new lookups", len(rows), len(pr.Lookups)-proofs)
	}
}
