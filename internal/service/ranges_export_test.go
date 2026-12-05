package service

import (
	"context"
	"encoding/json"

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
	o.inUseErr = func() error { return err }
}

func (o *Orchestrator) FailProxyBuildForTest(err error) {
	if err == nil {
		o.buildErr = nil
		return
	}
	o.buildErr = func() error { return err }
}

func (o *Orchestrator) TrustedSeenForTest() string {
	s, _ := o.trustedSeen.Load().(string)
	return s
}

// CheckRecordOptionsForTest is the records sync of the daily chores.
func (o *Orchestrator) CheckRecordOptionsForTest(ctx context.Context) error {
	return o.reconcileDNS(dnscap.WithOptionsCheck(ctx), nil)
}

// OptionsDueForTest reads the flag the next records sync checks; SetOptionsDueForTest is what the daily chores do.
func (o *Orchestrator) OptionsDueForTest() bool { return o.dnsOptsDue.Load() }

func (o *Orchestrator) SetOptionsDueForTest(v bool) { o.dnsOptsDue.Store(v) }
