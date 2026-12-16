package render

import (
	"context"
	"slices"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/access"
)

// ControllerWarn is the approve form's warning for a stack whose envs run
// on the controller; nil when none do, the cluster has one node, or pending
// holds nothing but forward auth.
func ControllerWarn(ctx context.Context, o *service.Orchestrator, orgSlug, stackID, stackSlug string, pending []string) (*access.ControllerWarn, error) {
	// A forward auth line only lets the proxy reach one address: nothing here
	// reaches the other nodes, so it alone never warns.
	if !slices.ContainsFunc(pending, func(l string) bool { return access.Parse(l).Kind != access.KindFwdAuth }) {
		return nil, nil
	}
	node, envs, err := o.ControllerEnvs(ctx, stackID)
	if err != nil || len(envs) == 0 {
		return nil, err
	}
	w := &access.ControllerWarn{Node: node}
	for _, e := range envs {
		w.Envs = append(w.Envs, access.ControllerEnv{
			Name: e.Slug,
			Move: "/" + orgSlug + "/" + stackSlug + "/" + e.Slug + "/-/drawer?tab=settings&open=placement",
		})
	}
	return w, nil
}
