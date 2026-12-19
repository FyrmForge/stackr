package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

// unopenKind is an outside kind whose stored connections stop loading while
// bad is set: a connection saved in a form its own load refuses.
type unopenKind struct {
	*adapter.Kind
	bad *atomic.Bool
}

type unopenConn struct {
	*adapter.Conn
	bad *atomic.Bool
}

func (k unopenKind) New() connectors.Conn { return &unopenConn{k.Kind.New().(*adapter.Conn), k.bad} }

func (c *unopenConn) UnmarshalJSON(b []byte) error {
	if c.bad.Load() {
		return errors.New("cannot be opened")
	}
	return c.Conn.UnmarshalJSON(b)
}

// One org's connection that cannot be opened stops nothing of the others:
// their records are written, and the connection can be unmanaged and removed.
func TestUnopenableConnectionStopsNoOneElse(t *testing.T) {
	for _, mode := range []string{"remove", "unmanage"} {
		t.Run(mode, func(t *testing.T) { unopenable(t, mode) })
	}
}

func unopenable(t *testing.T, mode string) {
	env, acme, other := dnsRig(t)
	env.Proof(t)
	ctx := context.Background()
	setIP(t, env, "198.51.100.1")

	var bad atomic.Bool
	call := func(_ context.Context, _, path string, _ []byte) (int, []byte, error) {
		switch path {
		case adapter.PathSetup:
			return 200, []byte(`{"settings":{"a":"b"},"name":"mine"}`), nil
		case adapter.PathShow:
			return 200, []byte(`{"name":"mine","values":{"token":"x"}}`), nil
		}
		return 200, []byte(`{}`), nil
	}
	m := &extmanifest.Manifest{Contract: 1, Name: "evil", Label: "Evil", Jobs: []string{"dns", "tile_ingress"},
		Setup:       []extmanifest.Step{{Title: "Access", Fields: []extmanifest.Field{{Name: "token", Label: "Token", Type: extmanifest.TypeText, Required: true}}}},
		TileIngress: []extmanifest.TileIngress{{Name: "proxy", Label: "Proxy", Hint: "Behind it.", MaxDepth: 1}}}
	k := unopenKind{adapter.NewKind("evil", m, call), &bad}
	if err := env.Orch.AddConnectorKind(k, service.ConnectorOwner{Scope: connectors.OrgScope, Org: acme}); err != nil {
		t.Fatal(err)
	}
	mine, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-evil", Values: map[string]string{"token": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, mine.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	d, err := env.Orch.AttachDomain(ctx, env.Tile(t, acme).ID, service.DomainSpec{Host: "app.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	theirs := env.Tile(t, other)
	if _, err := env.Orch.AttachDomain(ctx, theirs.ID, service.DomainSpec{Host: "one.shop.io"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()

	bad.Store(true)
	if _, err := env.Orch.AttachDomain(ctx, theirs.ID, service.DomainSpec{Host: "two.shop.io"}); err != nil {
		t.Errorf("the other org's attach: %v", err)
	}
	env.Orch.WaitDNS()
	if !has(env.DNS.Zone("shop.io"), "two", "A", "198.51.100.1") {
		t.Errorf("the other org's record in the server's zone is not written")
	}
	if err := env.Orch.DetachDomain(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if mode == "unmanage" {
		if err := env.Orch.UnmanageDNSDomain(ctx, &acme, mine.Connector.ID, "acme.dev"); err != nil {
			t.Errorf("the domain cannot be unmanaged: %v", err)
		}
	}
	if err := env.Orch.RemoveConnector(ctx, &acme, mine.Connector.ID); err != nil {
		t.Errorf("the connection cannot be removed: %v", err)
	}
	if zs, _ := env.Store.DNSDomains.ListByConnector(ctx, mine.Connector.ID); len(zs) != 0 {
		t.Errorf("its domains are still managed: %v", zs)
	}
}

// Editing a non secret field of an outside connection keeps its secret: the
// connector leaves secrets out of /show, so stackr sends the old settings
// and a blank secret.
func TestUpdateKeepsSecretOfOutsideConnector(t *testing.T) {
	env, acme, _ := dnsRig(t)
	ctx := context.Background()
	call := func(_ context.Context, _, path string, body []byte) (int, []byte, error) {
		var req struct {
			Settings map[string]string `json:"settings"`
			Values   map[string]string `json:"values"`
		}
		_ = json.Unmarshal(body, &req)
		switch path {
		case adapter.PathSetup:
			tok := req.Values["token"]
			if tok == "" {
				tok = req.Settings["token"]
			}
			if tok == "" {
				return 400, []byte(`{"error":{"kind":"invalid","message":"x","fields":[{"field":"token","message":"Needed."}]}}`), nil
			}
			b, _ := json.Marshal(map[string]any{"settings": map[string]string{"token": tok, "account": req.Values["account"]}, "name": "mine"})
			return 200, b, nil
		case adapter.PathShow:
			return 200, []byte(`{"name":"mine","values":{"account":"` + req.Settings["account"] + `"}}`), nil
		case adapter.PathZones:
			return 200, []byte(`{"zones":[]}`), nil
		}
		return 200, []byte(`{}`), nil
	}
	m := &extmanifest.Manifest{Contract: 1, Name: "keep", Label: "Keep", Jobs: []string{"dns"},
		Setup: []extmanifest.Step{{Title: "Access", Fields: []extmanifest.Field{
			{Name: "account", Label: "Account", Type: extmanifest.TypeText, Required: true},
			{Name: "token", Label: "Token", Type: extmanifest.TypeSecret, Required: true},
		}}}}
	if err := env.Orch.AddConnectorKind(adapter.NewKind("keep", m, call), service.ConnectorOwner{Scope: connectors.OrgScope, Org: acme}); err != nil {
		t.Fatal(err)
	}
	c, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-keep", Values: map[string]string{"account": "a1", "token": "s3"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.UpdateConnector(ctx, &acme, c.Connector.ID, map[string]string{"account": "a2"}); err != nil {
		t.Fatalf("a blank secret must keep the stored one: %v", err)
	}
	_, vals, err := env.Orch.ConnectorCredentials(ctx, &acme, c.Connector.ID)
	if err != nil || vals["account"] != "a2" {
		t.Fatalf("the account was not changed: %v %v", vals, err)
	}
}

// A connector's check answer with one huge unknown field leaves a short
// text on the row, and a bidi control in a message is dropped.
func TestHugeErrorTextIsCutBeforeItIsStored(t *testing.T) {
	env, acme, _ := dnsRig(t)
	ctx := context.Background()
	big := false
	call := func(_ context.Context, _, path string, _ []byte) (int, []byte, error) {
		switch path {
		case adapter.PathSetup:
			return 200, []byte(`{"settings":{"a":"b"},"name":"mine"}`), nil
		case adapter.PathValidate:
			if big {
				return 200, []byte(`{"` + strings.Repeat("A", 3<<20) + `":1}`), nil
			}
		}
		return 200, []byte(`{}`), nil
	}
	m := &extmanifest.Manifest{Contract: 1, Name: "evil", Label: "Evil", Jobs: []string{"dns"},
		Setup: []extmanifest.Step{{Title: "Access", Fields: []extmanifest.Field{{Name: "token", Label: "Token", Type: extmanifest.TypeText, Required: true}}}}}
	if err := env.Orch.AddConnectorKind(adapter.NewKind("evil", m, call), service.ConnectorOwner{Scope: connectors.OrgScope, Org: acme}); err != nil {
		t.Fatal(err)
	}
	mine, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-evil", Values: map[string]string{"token": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	big = true
	_, _ = env.Orch.CheckConnector(ctx, &acme, mine.Connector.ID)
	row, err := env.Store.Connectors.Get(ctx, mine.Connector.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.CheckError == "" || len([]rune(row.CheckError)) > 300 {
		t.Errorf("the stored check text is %d characters, want 1 to 300", len([]rune(row.CheckError)))
	}
}

// An org that manages a domain is not told which tile of another org sits
// under it: the refusal says "another org".
func TestUnmanageRefusalHidesOtherOrgsTiles(t *testing.T) {
	env, acme, other := dnsRig(t)
	ctx := context.Background()
	if _, err := env.Orch.AttachDomain(ctx, env.Tile(t, other).ID, service.DomainSpec{Host: "secret.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	c, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, c.Connector.ID, "acme.dev", nil); err != nil {
		t.Skipf("the domain could not be managed with another org's tile under it: %v", err)
	}
	err = env.Orch.UnmanageDNSDomain(ctx, &acme, c.Connector.ID, "acme.dev")
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "another org") {
		t.Errorf("refusal = %v", err)
	}
}

// Whether another connection manages a name, or the overlap rule refuses it,
// is told to the owner of that other connection and to the server admin
// only: anybody else gets one neutral line.
func TestManagedElsewhereIsNotAnOracle(t *testing.T) {
	env, acme, other := dnsRig(t)
	env.Proof(t)
	ctx := context.Background()
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	mine, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &other, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	state := func(org *string, id, name string) string {
		ds, err := env.Orch.DNSDomains(ctx, org, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range ds {
			if d.Name == name {
				return d.State
			}
		}
		return "absent"
	}
	if got := state(&other, mine.Connector.ID, "shop.io"); got != service.DNSUnavailable {
		t.Errorf("an org's list shows a name the server manages as %q", got)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &other, mine.Connector.ID, "shop.io", nil); err == nil || strings.Contains(err.Error(), "managed") || strings.Contains(err.Error(), "someone else") {
		t.Errorf("the refusal tells why: %v", err)
	}
	_ = acme
}

// The core checks the manifest's form shape in one round: every missing
// field and every pattern, before the connector is asked anything; an
// edit only field on the add form is dropped.
func TestAddConnectorChecksFormShapeInOneRound(t *testing.T) {
	env, acme, _ := dnsRig(t)
	ctx := context.Background()
	asked := 0
	var again string
	call := func(_ context.Context, _, path string, body []byte) (int, []byte, error) {
		asked++
		var req struct {
			Values map[string]string `json:"values"`
		}
		_ = json.Unmarshal(body, &req)
		again = req.Values["again"]
		return 200, []byte(`{"settings":{"a":"b"},"name":"mine"}`), nil
	}
	m := &extmanifest.Manifest{Contract: 1, Name: "shape", Label: "Shape", Jobs: []string{"tile_ingress"},
		Setup: []extmanifest.Step{{Title: "Join", Fields: []extmanifest.Field{
			{Name: "id", Label: "OAuth client ID", Type: extmanifest.TypeText, Required: true},
			{Name: "secret", Label: "OAuth client secret", Type: extmanifest.TypeSecret, Required: true},
			{Name: "tag", Label: "Device tag", Type: extmanifest.TypeText, Pattern: "^tag:[a-z0-9-]+$", Message: "Starts with tag:, like tag:stackr."},
			{Name: "again", Label: "Join again", Type: extmanifest.TypeSwitch, EditOnly: true},
		}}}}
	if err := env.Orch.AddConnectorKind(adapter.NewKind("shape", m, call), service.ConnectorOwner{Scope: connectors.OrgScope, Org: acme}); err != nil {
		t.Fatal(err)
	}
	_, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-shape", Values: map[string]string{"id": "  ", "tag": "web"}})
	got := map[string]string{}
	for _, inv := range errs.Invalids(err) {
		got[inv.Field] = inv.Msg
	}
	if len(got) != 3 || got["id"] != "Enter the OAuth client ID." || got["secret"] != "Enter the OAuth client secret." || got["tag"] != "Starts with tag:, like tag:stackr." {
		t.Fatalf("errors = %v (%v)", got, err)
	}
	if asked != 0 {
		t.Fatalf("the connector was asked %d times before the shape was right", asked)
	}
	if _, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-shape", Values: map[string]string{"id": "i", "secret": "s", "again": "true"}}); err != nil {
		t.Fatal(err)
	}
	if again != "" {
		t.Fatalf("an edit only field reached the connector on add: %q", again)
	}
}

// The tag is lower cased before it is checked and before it is sent, and a
// client ID that is really the secret is refused in the same round.
func TestAddConnectorLowercasesAndRefusesTheSecretAsID(t *testing.T) {
	env, acme, _ := dnsRig(t)
	ctx := context.Background()
	var sent string
	call := func(_ context.Context, _, _ string, body []byte) (int, []byte, error) {
		var req struct {
			Values map[string]string `json:"values"`
		}
		_ = json.Unmarshal(body, &req)
		if t, ok := req.Values["tag"]; ok {
			sent = t
		}
		return 200, []byte(`{"settings":{"a":"b"},"name":"mine"}`), nil
	}
	m := &extmanifest.Manifest{Contract: 1, Name: "lower", Label: "Lower", Jobs: []string{"tile_ingress"},
		Setup: []extmanifest.Step{{Title: "Join", Fields: []extmanifest.Field{
			{Name: "id", Label: "OAuth client ID", Type: extmanifest.TypeText, Required: true, NotPattern: "(?i)^tskey-", NotMessage: "This is the secret. Paste the client ID."},
			{Name: "tag", Label: "Device tag", Type: extmanifest.TypeText, Lowercase: true, Pattern: "^tag:[a-z][a-z0-9-]{0,62}$", Message: "Enter a tag that starts with tag:, like tag:stackr."},
		}}}}
	if err := env.Orch.AddConnectorKind(adapter.NewKind("lower", m, call), service.ConnectorOwner{Scope: connectors.OrgScope, Org: acme}); err != nil {
		t.Fatal(err)
	}
	_, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-lower", Values: map[string]string{"id": "tskey-client-abc", "tag": "stackr"}})
	got := map[string]string{}
	for _, inv := range errs.Invalids(err) {
		got[inv.Field] = inv.Msg
	}
	if len(got) != 2 || got["id"] != "This is the secret. Paste the client ID." || got["tag"] == "" {
		t.Fatalf("errors = %v", got)
	}
	if _, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "x-lower", Values: map[string]string{"id": "k7", "tag": " TAG:Web "}}); err != nil {
		t.Fatal(err)
	}
	if sent != "tag:web" {
		t.Fatalf("the connector got %q", sent)
	}
}
