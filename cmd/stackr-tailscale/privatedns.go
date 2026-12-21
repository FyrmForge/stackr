package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const (
	keyDNSInventory = "inventory/dns"
	maxDNSInventory = 1 << 20 // connector storage request limit
)

// The versioned value holds one atomic snapshot. Separate legacy keys could
// have been written on different passes and cannot prove record ownership.
type privateDNSCache struct {
	Scope   string          `json:"scope,omitempty"`
	Version int             `json:"version"`
	Hosts   []string        `json:"hosts"`
	Held    []string        `json:"held"`
	Records []PrivateRecord `json:"records"`
}

type dnsInventoryState struct {
	scope          string
	current, saved privateDNSCache
	loaded, dirty  bool
	warning        string
	// Names decided by partial inventories while the baseline was unreadable.
	decided  map[string]bool
	withheld bool
}

func (c privateDNSCache) equal(other privateDNSCache) bool {
	return c.Version == other.Version && slices.Equal(c.Hosts, other.Hosts) && slices.Equal(c.Held, other.Held) && slices.Equal(c.Records, other.Records)
}

// retain carries forward only owners omitted from a partial inventory.
func (c *privateDNSCache) retain(old privateDNSCache, named map[string]bool, records bool) {
	for _, host := range old.Hosts {
		if !named[host] {
			c.Hosts = append(c.Hosts, host)
		}
	}
	for _, host := range old.Held {
		if !named[host] {
			c.Held = append(c.Held, host)
		}
	}
	if records {
		for _, rec := range old.Records {
			if !named[normHost(rec.Owner)] {
				c.Records = append(c.Records, rec)
			}
		}
	}
}

func (c *privateDNSCache) order() {
	slices.Sort(c.Hosts)
	c.Hosts = slices.Compact(c.Hosts)
	slices.Sort(c.Held)
	slices.SortFunc(c.Records, func(a, b PrivateRecord) int {
		return cmp.Or(strings.Compare(a.Owner, b.Owner), strings.Compare(a.Name, b.Name), strings.Compare(a.Type, b.Type), strings.Compare(a.Value, b.Value))
	})
}

func (r *Runtime) privateInventory(ctx context.Context) privateDNSCache {
	state := &r.inventory
	if state.loaded {
		return state.current
	}
	saved, found, err := loadJSON[privateDNSCache](ctx, r.St, keyDNSInventory)
	if err == nil && found && saved.Version != 1 {
		err = errors.New("invalid DNS snapshot version")
	}
	// An unscoped snapshot cannot prove which connection supplied the answers.
	if saved.Scope != state.scope {
		saved = privateDNSCache{}
	}
	if err != nil {
		state.warning = "The saved private DNS inventory could not be read. Stackr will retry."
		r.Log.Warn("could not read the private DNS inventory", "err", errText(err))
		return state.current
	}
	state.saved = saved
	if state.decided == nil {
		state.current = saved
	} else {
		state.current.retain(saved, state.decided, !state.withheld)
		state.current.order()
		state.decided = nil
		state.withheld = false
	}
	state.loaded = true
	return state.current
}

func (r *Runtime) updatePrivateInventory(ctx context.Context, inv Inventory) privateDNSCache {
	return r.saveDNSInventory(ctx, r.prepareDNSInventory(ctx, inv), inv.Complete)
}

func (r *Runtime) prepareDNSInventory(ctx context.Context, inv Inventory) privateDNSCache {
	state := &r.inventory
	old := r.privateInventory(ctx)
	// The panel is always gated by SetPanel and a fresh probe, including after restart.
	next := privateDNSCache{Scope: state.scope, Version: 1, Held: inv.ProbeHosts()}
	sites := inv
	sites.Panel = nil
	next.Hosts = sites.Hosts()
	if inv.PrivateRecordsGeneration != "" {
		next.Records = slices.Clone(inv.PrivateRecords)
	}
	if !inv.Complete {
		named := inv.Named()
		// An omitted owner keeps its cached records until the inventory names it.
		next.Records = slices.DeleteFunc(next.Records, func(rec PrivateRecord) bool { return !named[normHost(rec.Owner)] })
		next.retain(old, named, inv.PrivateRecordsGeneration != "")
		if !state.loaded {
			if state.decided == nil {
				state.decided = map[string]bool{}
			}
			for host := range named {
				state.decided[host] = true
			}
			state.withheld = state.withheld || inv.PrivateRecordsGeneration == ""
		}
	}
	return next
}

func (r *Runtime) saveDNSInventory(ctx context.Context, next privateDNSCache, complete bool) privateDNSCache {
	state := &r.inventory
	// Only a complete, successful sync can replace an unread baseline.
	if complete && !state.loaded {
		state.loaded, state.dirty = true, true
		state.decided, state.withheld = nil, false
	}
	next.order()
	state.current = next
	// DNS must serve the new answer even while storage is slow or unavailable.
	if r.node != nil && r.node.DNS != nil {
		r.node.DNS.SetInventory(next.Hosts, next.Held, next.Records)
	}
	if !state.loaded {
		return next
	}
	if !state.dirty && next.equal(state.saved) {
		state.warning = ""
		return next
	}
	// Even a write that returned an error may have landed. Retry the latest
	// snapshot on the next usable pass, including a return to the old values.
	state.dirty = true
	raw, err := json.Marshal(next)
	if len(raw) > maxDNSInventory {
		state.warning = "The private DNS inventory exceeds 1 MiB. A restart will use the last saved inventory."
		r.Log.Warn("private DNS inventory too large", "bytes", len(raw))
		return next
	}
	if err == nil {
		err = r.St.Put(ctx, keyDNSInventory, raw)
	}
	if err != nil {
		state.warning = "Private DNS changes could not be saved. Stackr will retry. A restart may restore older data."
		r.Log.Warn("private DNS inventory was not saved", "err", errText(err))
		return next
	}
	state.saved, state.dirty, state.warning = next, false, ""
	return next
}
