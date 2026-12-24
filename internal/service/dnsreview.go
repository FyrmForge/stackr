package service

import (
	"context"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
)

// DNSReview is the panel's single confirmation. Existing zones keep their
// current scope and sharing. API callers without a review never replace.
type DNSReview struct {
	DNSManagePlan
	Replace []DNSWrite
	Code    string
}

func (o *Orchestrator) ReviewDNS(ctx context.Context, orgID *string, id, domain, under string, existing bool) (DNSReview, error) {
	var plan DNSManagePlan
	var err error
	if existing {
		_, p, row, _, e := o.rescopeOf(ctx, orgID, id, domain, "")
		if e != nil {
			return DNSReview{}, e
		}
		plan, err = o.planZone(ctx, p, row)
		plan.Adopt = nil
	} else {
		plan, err = o.PlanManageDNSDomain(ctx, orgID, id, domain, under, nil)
	}
	if err != nil {
		return DNSReview{}, err
	}
	zone := dnscap.Normal(domain)
	r := DNSReview{DNSManagePlan: plan, Code: plan.review.Code(id, zone, plan.Scope)}
	if existing {
		r.Writes = nil
	}
	for _, before := range plan.review.Before {
		x := before.RR()
		r.Replace = append(r.Replace, DNSWrite{Host: zoneHost(x.Name, zone), Type: x.Type, Value: dnscap.DisplayValue(x)})
	}
	r.Conflicts = slices.DeleteFunc(r.Conflicts, func(c DNSConflict) bool {
		return slices.ContainsFunc(r.Replace, func(v DNSWrite) bool { return strings.EqualFold(v.Host, c.Host) })
	})
	for _, a := range plan.review.After {
		r.Writes = append(r.Writes, DNSWrite{Host: zoneHost(a.Name, zone), Type: a.Type, Value: a.Value})
	}
	return r, nil
}

// ApplyDNSReview re-plans before managing, then checks the exact records
// again inside the zone writer. A failed provider write leaves management
// and any successful writes intact so Review DNS can safely retry.
func (o *Orchestrator) ApplyDNSReview(ctx context.Context, orgID *string, id, domain, under, code string, existing bool, adopt []DNSRef) error {
	plan, err := o.ReviewDNS(ctx, orgID, id, domain, under, existing)
	if err != nil {
		return err
	}
	if code == "" || plan.Code != code {
		return errs.Conflictf("DNS changed for %s. Review DNS again.", domain)
	}
	if !existing {
		if _, err = o.manageDNSDomain(ctx, orgID, id, domain, under, nil, adopt, true); err != nil {
			return err
		}
	}
	_, _, row, _, err := o.rescopeOf(ctx, orgID, id, domain, "")
	if err != nil {
		return err
	}
	defer o.rowLock(row.ID)()
	if plan.review.Code(row.ConnectorID, row.Name, row.Scope) != code {
		return errs.Conflictf("DNS scope changed. Review DNS again.")
	}
	ctx = o.withPanelFacts(ctx, false)
	if err = o.dns.ReplaceReviewed(ctx, row, plan.review, o.dnsWants, o.dnsAccounts); err != nil {
		return err
	}
	o.dnsKick.Kick()
	return nil
}
