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

// One org owner cannot run several proofs at once by naming several zones:
// one proof per connection at a time.
func TestOneProofPerConnectionAtATime(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	asked, release := make(chan struct{}, 4), make(chan struct{})
	env.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(context.Context, string) ([]string, error) {
			asked <- struct{}{}
			select {
			case <-release:
			case <-time.After(time.Second):
			}
			return nil, nil
		},
		Waits: []time.Duration{time.Millisecond},
		Limit: 5 * time.Second,
		Cool:  time.Nanosecond,
	})
	first := make(chan error, 1)
	go func() {
		_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
		first <- err
	}()
	<-asked
	calls := env.DNS.Calls
	_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "shop.io", nil)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "Another domain check is running on this connection") {
		t.Errorf("a proof of another zone beside a running one = %v", err)
	}
	if env.DNS.Calls != calls {
		t.Error("the connector was asked for the second zone")
	}
	close(release)
	if err := <-first; err == nil {
		t.Error("the first proof passed with no record")
	}
	if proofEvents(t, env, "dns.proof_fail") != 1 {
		t.Error("the refused second proof wrote a log row")
	}
}

// After a failed proof the connection waits a third of the zone's wait
// before any other zone is proven through it.
func TestProofFailureCoolsTheWholeConnection(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	env.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(context.Context, string) ([]string, error) { return nil, nil },
		Waits:  []time.Duration{time.Millisecond},
		Limit:  5 * time.Second,
		Cool:   3 * time.Second,
	})
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err == nil {
		t.Fatal("no refusal")
	}
	calls := env.DNS.Calls
	_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "shop.io", nil)
	if _, ok := errs.IsConflict(err); !ok || env.DNS.Calls != calls || proofEvents(t, env, "dns.proof_fail") != 1 {
		t.Fatalf("another zone at once = %v, calls %d to %d", err, calls, env.DNS.Calls)
	}
	time.Sleep(1100 * time.Millisecond)
	_, err = env.Orch.ManageDNSDomain(ctx, &acme, id, "shop.io", nil)
	if _, ok := errs.IsConflict(err); ok || proofEvents(t, env, "dns.proof_fail") != 2 {
		t.Errorf("after the connection's wait = %v", err)
	}
}

// A name ABOVE one managed for someone else is refused too: it would take
// over how their hosts are treated.
func TestProofRefusesANameAboveAnotherOwnersDomain(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	env.DNS.Zones = append(env.DNS.Zones, service.DNSZone{Name: "team.acme.dev", OurDNS: true})
	ctx := context.Background()
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "team.acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	_, err = env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
	var r errs.Refused
	if !errors.As(err, &r) || !strings.Contains(r.Msg, "overlaps a domain that is managed for someone else") {
		t.Fatalf("manage = %v", err)
	}
	if app, _, _ := env.DNS.Log(); len(pr.Lookups) != 0 || checkRecords(app) != 0 {
		t.Error("a refused overlap still wrote a check record")
	}
}

// An unmanage that lands while a manage of the same new domain is in its
// last steps leaves nothing behind: no row and no domain resource, whichever
// of the two reports an error.
func TestUnmanageDuringAManageLeavesNothing(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	held, release := make(chan struct{}), make(chan struct{})
	env.DNS.AfterNextGet(func() {
		close(held)
		<-release
	})
	managed := make(chan error, 1)
	go func() {
		_, err := env.Orch.ManageDNSDomainAdopting(ctx, &acme, id, "acme.dev", "", nil, []service.DNSRef{{Name: "www", Type: "A", Value: "192.0.2.9"}})
		managed <- err
	}()
	<-held
	if err := env.Orch.UnmanageDNSDomain(ctx, &acme, id, "acme.dev"); err != nil {
		t.Fatalf("unmanage = %v", err)
	}
	close(release)
	t.Logf("manage = %v", <-managed)
	if got, _ := env.Orch.UsableDNSDomains(ctx, acme); len(got) != 0 {
		t.Errorf("a row stayed: %v", got)
	}
	if rs, _ := env.Store.DomainResources.List(ctx); len(rs) != 0 {
		t.Errorf("a domain resource stayed: %v", rs)
	}
}
