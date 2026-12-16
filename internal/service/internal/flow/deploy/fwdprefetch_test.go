package deploy_test

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// deadDNS answers "good.example.com" at once and makes every other host hang
// until the caller gives up, as a dead name server does.
type deadDNS struct {
	mu    sync.Mutex
	calls map[string]int
}

func (d *deadDNS) lookup(ctx context.Context, host string) []netip.Addr {
	d.mu.Lock()
	d.calls[host]++
	d.mu.Unlock()
	if host == "good.example.com" {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}
	}
	<-ctx.Done()
	return nil
}

// Dead hosts are looked up together, 32 at a time, under one total budget of
// 15 s: 40 dead hosts cost two rounds of 3 s and not 120 s; a longer queue
// stops at the budget and the rest count as not resolved. The working host,
// first in line, always has its answer.
func TestFwdPrefetchRunsTogetherUnderOneBudget(t *testing.T) {
	for name, c := range map[string]struct {
		dead int
		max  time.Duration
	}{
		"40 dead hosts":  {40, 6 * time.Second},
		"300 dead hosts": {300, 15 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dns := &deadDNS{calls: map[string]int{}}
				f := &deploy.Flow{FwdLookup: dns.lookup}
				ctx := f.FwdCtx(context.Background())
				hosts := []string{"good.example.com"}
				for i := range c.dead {
					hosts = append(hosts, fmt.Sprintf("dead%d.example.com", i))
				}
				start := time.Now()
				f.FwdPrefetch(ctx, hosts)
				if got := time.Since(start); got > c.max {
					t.Errorf("prefetch took %v, want at most %v", got, c.max)
				}
				if as := domain.FwdLookup(ctx, "good.example.com"); len(as) != 1 {
					t.Errorf("the working host got %v", as)
				}
				for _, h := range hosts {
					if as := domain.FwdLookup(ctx, h); h != "good.example.com" && len(as) != 0 {
						t.Errorf("%s resolved to %v", h, as)
					}
				}
				if got := time.Since(start); got > c.max {
					t.Errorf("reading the answers back looked up again: %v", got)
				}
			})
		})
	}
}
