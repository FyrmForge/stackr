package service

import (
	"cmp"
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// resIngress is the tile ingress default of the managed DNS domain tied to a
// domain resource. Have is "" for direct. Check refuses a name the domain's
// connection does not offer.
type resIngress struct {
	Have  string
	Check func(name string) error
	Flips func(name string) (string, []string, error)
}

func foldDirect(s string) string {
	if s = normIngress(s); s == tileingress.Direct {
		return ""
	}
	return s
}

// zoneOwnsResource says the managed domain z is tied to resource r: the one
// it made (resource_id), or for a domain managed over a resource that already
// existed (resource_id empty, and it must stay so: unmanaging deletes the
// resource a row names) the one at the zone's host and level.
func zoneOwnsResource(z store.DNSDomain, r store.DomainResource) bool {
	if z.ResourceID != nil {
		return r.ID == *z.ResourceID
	}
	if r.Host != cmp.Or(z.Scope, z.Name) {
		return false
	}
	if z.OrgID == nil {
		return r.Level == domainres.Instance
	}
	return r.Level == domainres.Org && r.OrgID != nil && *r.OrgID == *z.OrgID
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
		for _, r := range res {
			if !zoneOwnsResource(z, r) {
				continue
			}
			out[r.Host] = resIngress{
				Flips: func(name string) (string, []string, error) {
					c := hostChange{Zones: map[string]string{z.ID: foldDirect(name)}}
					if z.OrgID != nil {
						c.OrgID = *z.OrgID
					}
					flips, err := o.planFlips(ctx, c)
					return impactText(flips, nil), openedHosts(flips), err
				},
				Have: foldDirect(z.TileIngress),
				Check: func(name string) error {
					if err := refuseManagedPrivate(name); err != nil {
						return err
					}
					v, err := o.zoneIngress(ctx, z, ingressMemo{})
					if err != nil {
						return err
					}
					offers, _ := o.serverOffers(ctx, ingressMemo{})
					return tileingress.Check(name, z.Name, tileingress.Zone{Name: z.Name}, withOffers(v.offered(), offers))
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
	r, err := o.domainres.Get(ctx, resID)
	if err != nil {
		return err
	}
	name = foldDirect(name)
	for _, z := range zones {
		if !zoneOwnsResource(z, r) || foldDirect(z.TileIngress) == name {
			continue
		}
		_, err := o.SetDNSDomainTileIngress(ctx, z.OrgID, z.ConnectorID, z.Name, name)
		return err
	}
	return nil
}
