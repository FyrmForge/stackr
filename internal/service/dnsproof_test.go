package service_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

const notFound = "stackr could not find its check record for acme.dev in DNS. A domain can only be managed through a connector that really serves it."

// proofRig is an org with a connection of a kind it installed, and the fake
// resolver for the check.
func proofRig(t *testing.T) (*servicetest.Env, *servicetest.Proof, string, string) {
	t.Helper()
	env, acme, _ := dnsRig(t)
	pr := env.Proof(t)
	return env, pr, acme, rekinded(t, env, &acme, "x-test-"+acme[:8], connectors.OrgScope)
}

// rekinded is a new connection of the org's (nil = the server's) whose kind
// is a copy of namecheap called name, registered at scope.
func rekinded(t *testing.T, env *servicetest.Env, org *string, name string, scope connectors.Scope) string {
	t.Helper()
	got, err := env.Orch.AddConnector(context.Background(), service.ConnectorAdd{OrgID: org, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.RekindForTest(context.Background(), got.Connector.ID, name, scope); err != nil {
		t.Fatal(err)
	}
	return got.Connector.ID
}

func checkRecords(log []string) int {
	n := 0
	for _, l := range log {
		if strings.Contains(l, " _stackr-check-") {
			n++
		}
	}
	return n
}

func proofEvents(t *testing.T, env *servicetest.Env, action string) int {
	t.Helper()
	es, err := env.Orch.SecurityLog(context.Background(), service.SecurityFilter{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if strings.Contains(e.Detail, "code") || strings.Contains(e.Detail, sentinelKey) {
			t.Errorf("the log row says too much: %q", e.Detail)
		}
	}
	return len(es)
}

// A domain through an org's own kind is managed once the connector's check
// record is read back from DNS; the records are gone after, the log says so.
func TestProofPassManagesAndCleans(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	ctx := context.Background()
	d, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
	if err != nil || d.State != service.DNSManaged {
		t.Fatalf("manage = %+v %v", d, err)
	}
	app, del, _ := env.DNS.Log()
	if checkRecords(app) != 1 || checkRecords(del) != 1 || len(pr.Lookups) != 2 { // the name and the wildcard canary
		t.Fatalf("appended %v deleted %v lookups %v", app, del, pr.Lookups)
	}
	for _, r := range env.DNS.Zone("acme.dev") {
		if r.Type == "TXT" && strings.HasPrefix(r.Name, "_stackr-check-") {
			t.Errorf("check record left: %+v", r)
		}
	}
	if proofEvents(t, env, "dns.proof_pass") != 1 || proofEvents(t, env, "dns.proof_fail") != 0 {
		t.Error("the security log is wrong")
	}
}

// Nothing read back: refused with the plain sentence, nothing managed, every
// label tried is deleted.
func TestProofMissRefusesAndCleans(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	pr.Never = true
	_, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil)
	var r errs.Refused
	if !errors.As(err, &r) || r.Msg != notFound {
		t.Fatalf("manage = %v", err)
	}
	app, del, _ := env.DNS.Log()
	if checkRecords(app) != 3 || checkRecords(del) != 3 || len(pr.Lookups) != 3 {
		t.Fatalf("appended %v deleted %v lookups %v", app, del, pr.Lookups)
	}
	if got, _ := env.Orch.UsableDNSDomains(context.Background(), acme); len(got) != 0 {
		t.Errorf("managed anyway: %v", got)
	}
	if pr.Lookups[0] == pr.Lookups[1] || pr.Lookups[1] == pr.Lookups[2] {
		t.Errorf("a miss reused its label: %v", pr.Lookups)
	}
	if proofEvents(t, env, "dns.proof_fail") != 1 {
		t.Error("no failure in the security log")
	}
}

// A resolver that remembers "no such name" for the first label: the second,
// new label passes.
func TestProofPassesOnTheSecondLabel(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	pr.Hide = 2
	if _, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	app, del, _ := env.DNS.Log()
	if len(pr.Lookups) != 3 || pr.Lookups[0] == pr.Lookups[1] || checkRecords(app) != 2 || checkRecords(del) != 2 {
		t.Fatalf("lookups %v appended %v deleted %v", pr.Lookups, app, del)
	}
}

// Other text under the right name, or a wildcard answering every name, is no
// proof.
func TestProofWrongTextRefuses(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*servicetest.Proof){
		"wrong": func(p *servicetest.Proof) { p.Wrong = true },
		"wild":  func(p *servicetest.Proof) { p.Wild = true },
	} {
		t.Run(name, func(t *testing.T) {
			env, pr, acme, id := proofRig(t)
			set(pr)
			_, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil)
			if err == nil || err.Error() != notFound {
				t.Fatalf("manage = %v", err)
			}
		})
	}
}

// A connector that will not write the record is named in the refusal.
func TestProofConnectorRefusesTheWrite(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	env.DNS.Fail(errs.Refusedf("no"))
	_, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil)
	if err == nil || !strings.HasPrefix(err.Error(), "Namecheap refused the check record for acme.dev") {
		t.Fatalf("manage = %v", err)
	}
}

// A built in kind and a server level install are trusted: no record, no
// lookup. A domain managed already is not checked again when who may use it
// changes; unmanaged and managed again it is.
func TestProofOnlyForANewDomainOfAnOrgKind(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	ctx := context.Background()
	third := env.Org(t, "third")
	builtin, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &third, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &third, builtin.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	srv := rekinded(t, env, nil, "x-test-server", connectors.ServerScope)
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.UnmanageDNSDomain(ctx, nil, srv, "acme.dev"); err != nil {
		t.Fatal(err)
	}
	app, _, _ := env.DNS.Log()
	if len(pr.Lookups) != 0 || checkRecords(app) != 0 {
		t.Fatalf("built in or server kind was checked: %v %v", pr.Lookups, app)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil || len(pr.Lookups) != 2 {
		t.Fatalf("a domain managed already was checked again: %v %v", err, pr.Lookups)
	}
	if err := env.Orch.UnmanageDNSDomain(ctx, &acme, id, "acme.dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil || len(pr.Lookups) != 4 {
		t.Fatalf("manage again without a check: %v %v", err, pr.Lookups)
	}
}

// A zone on DNS elsewhere is refused as before, with no check record written.
func TestProofSkippedForAZoneNotServedByTheProvider(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	if _, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "away.com", nil); err == nil || !strings.Contains(err.Error(), "uses DNS elsewhere") {
		t.Fatalf("manage = %v", err)
	}
	if app, _, _ := env.DNS.Log(); len(pr.Lookups) != 0 || checkRecords(app) != 0 {
		t.Error("a check ran for a zone the provider does not serve")
	}
}

// The check record's name is stackr's own: no custom record on a managed
// domain or an app host may take it, at any depth.
func TestCustomRecordRefusesTheCheckName(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"_stackr-check-abc", "_stackr-check-abc.team", "team._stackr-check-1"} {
		_, err := env.Orch.AddDNSDomainRecord(ctx, &acme, id, "acme.dev", service.CustomRecordIn{Name: name, Type: "TXT", Value: "x"})
		if _, ok := errs.IsInvalid(err); !ok {
			t.Errorf("%s: %v, want an Invalid", name, err)
		}
	}
	if _, err := env.Orch.AddDNSDomainRecord(ctx, &acme, id, "acme.dev", service.CustomRecordIn{Name: "_dmarc", Type: "TXT", Value: "x"}); err != nil {
		t.Errorf("an ordinary underscore name: %v", err)
	}
}

// A zone proven under, or above, a name managed for someone else is refused:
// the longest zone decides a host's treatment, so the proof would change
// how the other owner's hosts are handled. One owner's zones nest freely.
func TestProofRefusesOverlapWithAnotherOwner(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	env.DNS.Zones = append(env.DNS.Zones, service.DNSZone{Name: "team.acme.dev", OurDNS: true}, service.DNSZone{Name: "ops.team.acme.dev", OurDNS: true})
	ctx := context.Background()
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	for _, zone := range []string{"team.acme.dev", "ops.team.acme.dev"} {
		_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, zone, nil)
		var r errs.Refused
		if !errors.As(err, &r) || !strings.Contains(r.Msg, "overlaps a domain that is managed for someone else") {
			t.Fatalf("%s: %v", zone, err)
		}
	}
	if app, _, _ := env.DNS.Log(); len(pr.Lookups) != 0 || checkRecords(app) != 0 {
		t.Error("a refused overlap still wrote a check record")
	}
	// the other way round: the server manages the sub zone, the org proves above it
	other := env.Org(t, "third")
	c2 := rekinded(t, env, &other, "x-test-"+other[:8], connectors.OrgScope)
	if _, err := env.Orch.ManageDNSDomain(ctx, &other, c2, "ops.team.acme.dev", nil); err == nil {
		t.Fatal("the zone below the server's was proven")
	}
	// the same owner's zones nest
	if err := env.Orch.UnmanageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev"); err != nil {
		t.Fatal(err)
	}
	for _, zone := range []string{"team.acme.dev", "ops.team.acme.dev"} {
		if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, zone, nil); err != nil {
			t.Fatalf("%s of one owner: %v", zone, err)
		}
	}
}

// A second manage of the same zone while a check runs is turned away, and the
// check holds no lock the other domains need.
func TestProofDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	in, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	env.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(context.Context, string) ([]string, error) {
			once.Do(func() { close(in) })
			<-release
			return nil, nil
		},
		Waits: []time.Duration{time.Millisecond},
		Limit: 10 * time.Second,
	})
	done := make(chan error, 1)
	go func() {
		_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
		done <- err
	}()
	<-in
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second manage = %v", err)
	}
	third := env.Org(t, "third")
	built, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &third, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &third, built.Connector.ID, "shop.io", nil); err != nil {
		t.Errorf("another domain during a check: %v", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Error("the held check passed with no answer")
	}
}

// A connector that says "not mine" to the first Zones call and "mine" to the
// next gets no managed row and no proof: Manage never runs without one.
func TestProofCannotBeSkippedByAZonesAnswerThatFlips(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	env.DNS.NotMineOnce()
	_, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil)
	if err == nil {
		t.Fatal("managed without a proof")
	}
	if got, _ := env.Orch.UsableDNSDomains(context.Background(), acme); len(got) != 0 {
		t.Errorf("managed: %v", got)
	}
	if proofEvents(t, env, "dns.proof_pass") != 0 || len(pr.Lookups) != 0 {
		t.Error("a proof ran or passed")
	}
}

// wildcardResolver answers every name under acme.dev with the code of the
// latest check record written there, as a wildcard TXT record would.
func wildcardResolver(env *servicetest.Env) func(context.Context, string) ([]string, error) {
	return func(_ context.Context, name string) ([]string, error) {
		var out []string
		for _, r := range env.DNS.Zone("acme.dev") {
			if r.Type == "TXT" && strings.HasPrefix(r.Name, "_stackr-check-") {
				out = append(out, r.Data)
			}
		}
		return out, nil
	}
}

// An odd spelling of a name is one name everywhere: "acme.dev.." is refused
// before anything is asked, never proven as "acme.dev" and stored as
// "acme.dev.", whatever the resolver says.
func TestManageRefusesAnOddDomainName(t *testing.T) {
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
	env.Orch.SetDNSProof(service.DNSProofSeams{Lookup: wildcardResolver(env), Waits: []time.Duration{time.Millisecond}, Limit: 5 * time.Second})
	for _, odd := range []string{"acme.dev..", "acme.dev .", "*.acme.dev", "a..dev", "acme.dev/x"} {
		before, _, _ := env.DNS.Log()
		_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, odd, nil)
		if _, ok := errs.IsInvalid(err); !ok {
			t.Errorf("%q: %v, want an Invalid", odd, err)
		}
		if after, _, _ := env.DNS.Log(); len(after) != len(before) {
			t.Errorf("%q: the connector was asked to write", odd)
		}
	}
	rows, err := env.Orch.DNSDomains(ctx, &acme, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range rows {
		if d.State == service.DNSManaged {
			t.Errorf("a row was made: %+v", d)
		}
	}
	if got, _ := env.Orch.UsableDNSDomains(ctx, acme); len(got) != 1 || got[0] != "acme.dev" {
		t.Errorf("the org may use %v, want only the server's acme.dev", got)
	}
}

// A wildcard answers the check name too: a name never written that returns
// the code as well is no proof.
func TestProofRefusesAWildcardAnswer(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	var names []string
	wild := wildcardResolver(env)
	env.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(ctx context.Context, name string) ([]string, error) {
			names = append(names, name)
			return wild(ctx, name)
		},
		Waits: []time.Duration{time.Millisecond},
		Limit: 5 * time.Second,
	})
	_, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil)
	var r errs.Refused
	if !errors.As(err, &r) || r.Msg != notFound {
		t.Fatalf("manage = %v", err)
	}
	if len(names) != 2 || names[0] == names[1] {
		t.Errorf("lookups %v, want the check name and a fresh one", names)
	}
	if got, _ := env.Orch.UsableDNSDomains(context.Background(), acme); len(got) != 0 {
		t.Errorf("managed: %v", got)
	}
}

// The name looked up is fully qualified, so the resolver never tries the
// host's search domains on a miss.
func TestProofLooksUpAFullyQualifiedName(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	if _, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	for _, n := range pr.Lookups {
		if !strings.HasSuffix(n, ".acme.dev.") {
			t.Errorf("looked up %q, want a name ending in the zone and a dot", n)
		}
	}
	if len(pr.Lookups) == 0 {
		t.Error("no lookup")
	}
}

// A step that fails after the row was made takes the row back: the caller
// got an error, so nothing stays managed.
func TestManageFailingAfterTheRowLeavesNoRow(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env.DNS.AfterNextGet(cancel)
	_, err := env.Orch.ManageDNSDomainAdopting(ctx, &acme, id, "acme.dev", "", nil, []service.DNSRef{{Name: "www", Type: "A", Value: "192.0.2.9"}})
	if err == nil {
		t.Fatal("the manage did not fail")
	}
	if got, _ := env.Orch.UsableDNSDomains(context.Background(), acme); len(got) != 0 {
		t.Errorf("a row stayed: %v", got)
	}
}

// serverZone is a server connection that manages acme.dev for every org.
func serverZone(t *testing.T, env *servicetest.Env) {
	t.Helper()
	ctx := context.Background()
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
}

// An org's connection that plans or takes over a name touching a domain
// managed for someone else is refused before the connector is asked for
// anything: its slow answer could not be held against the others.
func TestPlanAndTakeOverRefuseANameOfSomeoneElseBeforeAnyCall(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	env.DNS.Zones = append(env.DNS.Zones, service.DNSZone{Name: "away.acme.dev"})
	serverZone(t, env)
	ctx := context.Background()
	calls := env.DNS.Calls
	overlap := func(err error) {
		t.Helper()
		var r errs.Refused
		if !errors.As(err, &r) || !strings.Contains(r.Msg, "overlaps a domain that is managed for someone else") {
			t.Errorf("got %v, want the overlap refusal", err)
		}
	}
	_, err := env.Orch.PlanManageDNSDomain(ctx, &acme, id, "acme.dev", "", nil)
	overlap(err)
	_, err = env.Orch.PlanManageDNSDomain(ctx, &acme, id, "x.acme.dev", "", nil) // inside theirs
	overlap(err)
	overlap(env.Orch.TakeOverDNSDomain(ctx, &acme, id, "away.acme.dev", "away.acme.dev"))
	if env.DNS.Calls != calls {
		t.Errorf("the connector was asked %d times", env.DNS.Calls-calls)
	}
}

// A rescope is held to the same rule: a scope may not reach into a name
// managed for someone else.
func TestRescopeRefusesANameOfSomeoneElse(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	env.DNS.Zones = append(env.DNS.Zones, service.DNSZone{Name: "team.acme.dev", OurDNS: true})
	ctx := context.Background()
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "team.acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	serverZone(t, env)
	calls := env.DNS.Calls
	_, err := env.Orch.PlanRescopeDNSDomain(ctx, &acme, id, "team.acme.dev", "x.team.acme.dev")
	var r errs.Refused
	if !errors.As(err, &r) || !strings.Contains(r.Msg, "overlaps a domain that is managed for someone else") {
		t.Errorf("plan = %v", err)
	}
	if _, err := env.Orch.RescopeDNSDomain(ctx, &acme, id, "team.acme.dev", "x.team.acme.dev", nil, nil); !errors.As(err, &r) {
		t.Errorf("rescope = %v", err)
	}
	if env.DNS.Calls != calls {
		t.Error("the connector was asked")
	}
}

// One connection's slow provider call holds only its own zones: another
// org's connection on the same zone name is not made to wait.
func TestASlowConnectionDoesNotHoldAnotherOrgsZone(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	held, release := make(chan struct{}), make(chan struct{})
	env.DNS.AfterNextGet(func() {
		close(held)
		<-release
	})
	planned := make(chan error, 1)
	go func() {
		_, err := env.Orch.PlanManageDNSDomain(ctx, &acme, id, "shop.io", "", nil)
		planned <- err
	}()
	<-held
	other := env.Org(t, "third")
	c2 := rekinded(t, env, &other, "x-test-"+other[:8], connectors.OrgScope)
	done := make(chan error, 1)
	go func() {
		_, err := env.Orch.ManageDNSDomain(ctx, &other, c2, "shop.io", nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the other org's manage = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("another org's connection waited on the slow one")
	}
	close(release)
	if err := <-planned; err != nil {
		t.Errorf("plan = %v", err)
	}
}

// A name that is its own public suffix is never proven.
func TestProofRefusesAPublicSuffix(t *testing.T) {
	t.Parallel()
	env, pr, acme, id := proofRig(t)
	calls := env.DNS.Calls
	for _, zone := range []string{"com", "co.uk", "github.io", "localhost"} {
		_, err := env.Orch.ManageDNSDomain(context.Background(), &acme, id, zone, nil)
		var r errs.Refused
		if !errors.As(err, &r) || r.Msg != zone+" is not a domain that can be managed here." {
			t.Errorf("%s: %v", zone, err)
		}
	}
	if env.DNS.Calls != calls || len(pr.Lookups) != 0 {
		t.Error("the connector was asked")
	}
}

// A zone whose check failed is not checked again at once: no connector
// call, no second log row, until the wait is over.
func TestProofFailureCoolsDown(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	env.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: func(context.Context, string) ([]string, error) { return nil, nil },
		Waits:  []time.Duration{time.Millisecond},
		Limit:  5 * time.Second,
		Cool:   400 * time.Millisecond,
	})
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err == nil {
		t.Fatal("no refusal")
	}
	calls, zones := env.DNS.Calls, env.DNS.ZoneCalls
	app, _, _ := env.DNS.Log()
	_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
	if _, ok := errs.IsConflict(err); !ok || env.DNS.Calls != calls || proofEvents(t, env, "dns.proof_fail") != 1 {
		t.Fatalf("second try = %v, calls %d to %d", err, calls, env.DNS.Calls)
	}
	if app2, _, _ := env.DNS.Log(); len(app2) != len(app) || env.DNS.ZoneCalls != zones {
		t.Errorf("the connector was asked again: zone lists %d to %d, writes %d to %d", zones, env.DNS.ZoneCalls, len(app), len(app2))
	}
	time.Sleep(450 * time.Millisecond)
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); errors.Is(err, errs.ErrNotFound) || proofEvents(t, env, "dns.proof_fail") != 2 {
		t.Errorf("after the wait = %v", err)
	}
}

// A second manage of a domain whose first manage is still running is
// refused at once, to the end of the first call and not only while it
// proves: it never runs beside it, so it can never take back the first
// call's row.
func TestDoubleManageOfTheSameNewDomainIsRefusedUntilTheFirstEnds(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	held, release := make(chan struct{}), make(chan struct{})
	env.DNS.AfterNextGet(func() {
		close(held)
		<-release
	})
	first := make(chan error, 1)
	go func() {
		_, err := env.Orch.ManageDNSDomainAdopting(ctx, &acme, id, "acme.dev", "", nil, []service.DNSRef{{Name: "www", Type: "A", Value: "192.0.2.9"}})
		first <- err
	}()
	<-held // the proof passed and the row is made: the first call is in its last steps
	_, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second manage = %v, want the already running conflict", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("first manage = %v", err)
	}
	if got, _ := env.Orch.UsableDNSDomains(ctx, acme); len(got) != 1 {
		t.Errorf("rows after both: %v", got)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil {
		t.Errorf("a manage after the first ended = %v", err)
	}
}
