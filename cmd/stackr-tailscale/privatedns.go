package main

import (
	"context"
	"reflect"
)

const keyPrivateInventory = "inventory/private-dns"

type privateDNSCache struct {
	Held    []string        `json:"held"`
	Records []PrivateRecord `json:"records"`
}

func (r *Runtime) privateInventory(ctx context.Context) privateDNSCache {
	if !r.privateKnown {
		saved, _, err := loadJSON[privateDNSCache](ctx, r.St, keyPrivateInventory)
		if err == nil {
			r.lastPrivateInventory, r.privateKnown = saved, true
		}
	}
	return r.lastPrivateInventory
}

func (r *Runtime) updatePrivateInventory(ctx context.Context, inv Inventory) privateDNSCache {
	old := r.privateInventory(ctx)
	next := privateDNSCache{Held: inv.ProbeHosts(), Records: inv.PrivateRecords}
	if !inv.Complete {
		named := inv.Named()
		for _, name := range old.Held {
			if !named[name] {
				next.Held = append(next.Held, name)
			}
		}
		// Without a records generation, this inventory no longer grants
		// access to record values. Keep the name holds without their data.
		if inv.PrivateRecordsGeneration != "" {
			for _, rec := range old.Records {
				if !named[normHost(rec.Owner)] {
					next.Records = append(next.Records, rec)
				}
			}
		}
	}
	if !reflect.DeepEqual(old, next) {
		if err := saveJSON(ctx, r.St, keyPrivateInventory, next); err != nil {
			r.Log.Warn("private DNS records were not saved")
		}
		r.lastPrivateInventory, r.privateKnown = next, true
	}
	return next
}
