package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
)

// ConnectorPrivateRecord is a declared application record for a private name.
type ConnectorPrivateRecord struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

func privateDNSRecords(plan HostPlan, domains []Domain, account string) ([]ConnectorPrivateRecord, string) {
	var records []ConnectorPrivateRecord
	for _, row := range domains {
		owner := canonHost(row.Host)
		policy := plan.Hosts[owner]
		if !policy.Private || !policy.SplitDNS || policy.ConnectorID != account {
			continue
		}
		for _, r := range row.Records {
			name := dnscap.CustomFQDN(r.Name, owner)
			if strings.Contains(name, "*") {
				continue
			}
			records = append(records, ConnectorPrivateRecord{owner, name, r.Type, r.Value})
		}
	}
	slices.SortFunc(records, func(a, b ConnectorPrivateRecord) int {
		return strings.Compare(a.Owner+"\x00"+a.Name+"\x00"+a.Type+"\x00"+a.Value,
			b.Owner+"\x00"+b.Name+"\x00"+b.Type+"\x00"+b.Value)
	})
	records = slices.Compact(records)
	b, _ := json.Marshal(records)
	sum := sha256.Sum256(b)
	return records, hex.EncodeToString(sum[:])
}

func (o *Orchestrator) privateDNSAccount(ctx context.Context, install string) (string, error) {
	has, err := o.extconn.HasGrant(ctx, install, "private_dns.read")
	if err != nil || !has {
		return "", err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound || b.InstallID != install || b.State != tsActive {
		return "", err
	}
	mode, _ := o.tsConnSettings(ctx, b)
	if mode != "tailscale" {
		return "", nil
	}
	return b.ConnectorID, nil
}

// Existing records must be reviewed before switching their exposure.
func (o *Orchestrator) checkPrivateRecordFlips(ctx context.Context, flips []IngressFlip) error {
	if len(flips) == 0 {
		return nil
	}
	mode, err := o.privateRecordMode(ctx)
	if err != nil {
		return err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	hasRecords := map[string]bool{}
	for _, d := range ds {
		if len(d.Records) != 0 {
			hasRecords[canonHost(d.Host)] = true
		}
	}
	for _, f := range flips {
		if !hasRecords[canonHost(f.Host)] {
			continue
		}
		if !f.ToPrivate {
			return errs.Conflictf("%s has private custom records. Remove them before making it public.", f.Host)
		}
		if mode == "headscale" {
			return errs.Conflictf("%s has custom records. Headscale private names do not support them yet.", f.Host)
		}
	}
	return nil
}

// Headscale currently distributes address records only.
func (o *Orchestrator) checkPrivateRecordMode(ctx context.Context, mode string) error {
	if mode != "headscale" {
		return nil
	}
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if len(d.Records) != 0 && privateRecordName(plan, d.Host) {
			return errs.Conflictf("%s has custom records. Headscale private names do not support them yet.", d.Host)
		}
	}
	return nil
}
