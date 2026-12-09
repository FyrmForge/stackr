package service

import (
	"context"
	"encoding/json"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The proxy config, the firewall front list and the daily range check, for
// the ranges tests.
func (o *Orchestrator) ProxyConfigsForTest(ctx context.Context) (map[string]json.RawMessage, error) {
	return o.proxyConfigs(ctx)
}

func (o *Orchestrator) FrontForTest(ctx context.Context, n store.Node) []string {
	b, _ := o.vipBase(ctx, n, nil)
	return b.Front
}

func (o *Orchestrator) TrustedWatchForTest(ctx context.Context) { o.trustedWatch(ctx) }

func (o *Orchestrator) ProblemOpenForTest(ctx context.Context, alertKey string) bool {
	return o.hasProblem(ctx, alertKey)
}

func (o *Orchestrator) OpenProblemForTest(ctx context.Context, alertKey string) {
	o.openProblem(ctx, alertKey, SevWarning, "x")
}

func (o *Orchestrator) FailIngressesInUseForTest(err error) {
	f := func() error { return err }
	o.inUseErr.Store(&f)
}

func (o *Orchestrator) FailProxyBuildForTest(err error) {
	if err == nil {
		o.buildErr.Store(nil)
		return
	}
	f := func() error { return err }
	o.buildErr.Store(&f)
}

func (o *Orchestrator) TrustedSeenForTest() string {
	s, _ := o.trustedSeen.Load().(string)
	return s
}

type renamedKind struct {
	connectors.Kind
	name string
}

func (r renamedKind) Name() string { return r.name }

// RekindForTest makes connection id one of a kind called name, a copy of its
// own kind registered with scope.
func (o *Orchestrator) RekindForTest(ctx context.Context, id, name string, scope connectors.Scope) error {
	c, err := o.store.Connectors.Get(ctx, id)
	if err != nil {
		return err
	}
	k, _ := o.kinds.Get(c.Kind)
	if err := o.kinds.Add(renamedKind{k, name}, connectors.Owner{Scope: scope, Org: "o"}); err != nil {
		return err
	}
	c.Kind = name
	return o.store.Connectors.Update(ctx, c)
}

// CheckRecordOptionsForTest is the records sync of the daily chores.
func (o *Orchestrator) CheckRecordOptionsForTest(ctx context.Context) error {
	return o.reconcileDNS(dnscap.WithOptionsCheck(ctx), nil)
}

// OptionsDueForTest reads the flag the next records sync checks; SetOptionsDueForTest is what the daily chores do.
func (o *Orchestrator) OptionsDueForTest() bool { return o.dnsOptsDue.Load() }

func (o *Orchestrator) SetOptionsDueForTest(v bool) { o.dnsOptsDue.Store(v) }
