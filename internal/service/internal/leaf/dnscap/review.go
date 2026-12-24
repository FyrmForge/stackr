package dnscap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Review binds one confirmation to the full provider values (including
// redacted redirect paths) and the exact public tile addresses replacing them.
type Review struct {
	Before []libdns.Record
	After  []Ref
}

func (r Review) Code(connector, zone, scope string) string {
	if len(r.After) == 0 {
		return ""
	}
	var records []string
	add := func(op, name, typ, value string) {
		b, _ := json.Marshal([4]string{op, strings.ToLower(name), typ, value})
		records = append(records, string(b))
	}
	add("zone", zone, connector, scope)
	for _, x := range r.Before {
		v := x.RR()
		add("-", v.Name, v.Type, v.Data)
	}
	for _, v := range r.After {
		add("+", v.Name, v.Type, v.Value)
	}
	slices.Sort(records)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(records, "\n"))))
}

// ReplaceReviewed uses the normal zone writer and ownership bookkeeping,
// confined to this review. A later sync never inherits its permission.
func (l *Leaf) ReplaceReviewed(ctx context.Context, d store.DNSDomain, review Review, wantsFn func(context.Context) ([]Want, error), acct Accounts) error {
	if err := l.recMu.LockCtx(ctx); err != nil {
		return err
	}
	defer l.recMu.Unlock()
	wants, err := wantsFn(ctx)
	if err != nil && wants == nil {
		return err
	}
	rows, err := l.recs.List(ctx)
	if err != nil {
		return err
	}
	zw := zoneWork{review: &review}
	replace := map[string]bool{}
	for _, ref := range review.After {
		replace[fqdn(d.Name, ref.Name)] = true
	}
	changed := errs.Conflictf("The addresses for %s changed. Review DNS again.", d.Name)
	seen := map[Ref]bool{}
	for _, w := range wants {
		if w.Zone != d.Name || !replace[fqdn(d.Name, w.Name)] {
			continue
		}
		if w.Hold {
			return changed
		}
		if w.DNSDomainID != d.ID || w.kind() != store.RecordApp {
			continue
		}
		ref := Ref{Name: w.Name, Type: w.Type, Value: w.Value}
		if !slices.Contains(review.After, ref) {
			return changed
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		zw.add = append(zw.add, w)
		for _, row := range rows {
			if rowKey(row) == w.key() {
				if row.Kind != store.RecordApp {
					return changed
				}
				zw.move = append(zw.move, row)
			}
		}
	}
	if len(seen) != len(review.After) {
		return changed
	}
	_, err = l.apply(ctx, 0, d.Name, d.ID, zw, rows, replace, acct)
	return err
}
