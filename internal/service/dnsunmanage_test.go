package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// An org's unmanage of a name its connection does not manage is not found
// and touches nothing of the server's zone.
func TestUnmanageOfAnotherOwnersZoneKeepsTheirRecordRows(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AddDNSDomainRecord(ctx, nil, srv.Connector.ID, "acme.dev", service.CustomRecordIn{Name: "_dmarc", Type: "TXT", Value: "v=DMARC1"}); err != nil {
		t.Fatal(err)
	}
	before, _ := env.Store.DNSRecords.List(ctx)
	err = env.Orch.UnmanageDNSDomain(ctx, &acme, id, "acme.dev")
	if !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("unmanage = %v, want not found", err)
	}
	after, _ := env.Store.DNSRecords.List(ctx)
	if len(after) != len(before) {
		t.Errorf("the org's unmanage dropped %d record rows of the server's zone", len(before)-len(after))
	}
}

// A suffix above other orgs' hosts is not found: the answer never names them.
func TestUnmanageOfASuffixNamesNoOtherOrgsTiles(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	other := env.Org(t, "third")
	tl := env.Tile(t, other)
	env.Domain(t, tl.ID, "secret-app.example.org")
	err := env.Orch.UnmanageDNSDomain(ctx, &acme, id, "org")
	if !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("unmanage = %v, want not found", err)
	}
	if err != nil && strings.Contains(err.Error(), "secret-app") {
		t.Errorf("the refusal names another org's tile: %v", err)
	}
}
