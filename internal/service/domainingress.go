package service

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// resIngress is the tile ingress default of the managed DNS domain tied to a
// domain resource. Have is "" for direct. Check refuses a name the domain's
// connection does not offer.
type resIngress struct {
	Have  string
	Check func(name string) error
}

func foldDirect(s string) string {
	if s = normIngress(s); s == tileingress.Direct {
		return ""
	}
	return s
}

// resourceIngress maps the resources of res that a managed DNS domain is tied
// to, by host, for the server and org files' domains: entries.
func (o *Orchestrator) resourceIngress(ctx context.Context, res []store.DomainResource) (map[string]resIngress, error) {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]resIngress{}
	for _, z := range zones {
		if z.ResourceID == nil {
			continue
		}
		for _, r := range res {
			if r.ID != *z.ResourceID {
				continue
			}
			out[r.Host] = resIngress{
				Have: foldDirect(z.TileIngress),
				Check: func(name string) error {
					v, err := o.zoneIngress(ctx, z, ingressMemo{})
					if err != nil {
						return err
					}
					return tileingress.Check(name, z.Name, tileingress.Zone{Name: z.Name}, v.offered())
				},
			}
		}
	}
	return out, nil
}

// setResourceTileIngress writes a domains: entry's tile_ingress to the
// managed DNS domain tied to the resource. A resource with none is left
// alone: the plan refused a name for it.
func (o *Orchestrator) setResourceTileIngress(ctx context.Context, resID, name string) error {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	name = foldDirect(name)
	for _, z := range zones {
		if z.ResourceID == nil || *z.ResourceID != resID || foldDirect(z.TileIngress) == name {
			continue
		}
		_, err := o.SetDNSDomainTileIngress(ctx, z.OrgID, z.ConnectorID, z.Name, name)
		return err
	}
	return nil
}
