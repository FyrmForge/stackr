package servicetest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

// Proof is the server's resolver as the check of a zone an org's connector
// serves sees it: it reads the fake DNS account's zone. Lookups is every name
// asked. Hide makes it answer nothing until the nth lookup (0 = never), Wrong
// makes it answer other text under the right name, Wild answers the same other
// text under any name (a wildcard record).
type Proof struct {
	mu      sync.Mutex
	e       *Env
	Lookups []string
	Hide    int
	Never   bool
	Wrong   bool
	Wild    bool
}

// Proof makes the check fast (a millisecond between lookups, three tries)
// and gives it this resolver.
func (e *Env) Proof(t *testing.T) *Proof {
	t.Helper()
	p := &Proof{e: e}
	e.Orch.SetDNSProof(service.DNSProofSeams{
		Lookup: p.lookup,
		Waits:  []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
		Limit:  5 * time.Second,
		Cool:   time.Nanosecond,
	})
	return p
}

func (p *Proof) lookup(_ context.Context, name string) ([]string, error) {
	p.mu.Lock()
	p.Lookups = append(p.Lookups, name)
	n := len(p.Lookups)
	p.mu.Unlock()
	if p.Never || n < p.Hide {
		return nil, nil
	}
	if p.Wild {
		return []string{"something else"}, nil
	}
	label, zone, _ := strings.Cut(strings.TrimSuffix(name, "."), ".")
	for _, r := range p.e.DNS.Zone(zone) {
		if r.Type == "TXT" && r.Name == label {
			if p.Wrong {
				return []string{"not the code"}, nil
			}
			return []string{r.Data}, nil
		}
	}
	return nil, nil
}
