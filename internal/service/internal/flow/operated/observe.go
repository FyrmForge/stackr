package operated

import (
	"context"
	"regexp"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Observed is one NAME=number line of an imported engine's observe action.
type Observed struct{ Name, Value string }

// observeLines is how many lines an observe action may print.
const observeLines = 20

var observedLine = regexp.MustCompile(`^([a-z0-9_]{1,40})=(-?\d{1,20}(?:\.\d{1,20})?)$`)

// Observes says instance m runs an imported engine with an observe action.
func Observes(m store.OperatedInstance) bool {
	o, _, err := outsideOf(m)
	if err != nil || o.r.File == nil {
		return false
	}
	_, ok := o.r.File.Actions["observe"]
	return ok
}

// Observe runs the observe action of instance tile it once. It changes
// nothing, so it takes no lock and records no exec: it does not wait behind a
// long job. ok false = not available, whatever the reason.
func (f *Flow) Observe(ctx context.Context, it store.Tile, m store.OperatedInstance) ([]Observed, bool) {
	o, _, err := outsideOf(m)
	if err != nil || o.r.File == nil {
		return nil, false
	}
	if ctx, err = f.Tiles.OnNode(ctx, it); err != nil {
		return nil, false
	}
	r, err := f.run(ctx, it, m, o, "observe", nil, "")
	if err != nil || r.Code != 0 || r.Truncated {
		return nil, false
	}
	return parseObserved(r.Stdout)
}

// parseObserved is strict: one bad or extra line spoils all of it.
func parseObserved(out string) ([]Observed, bool) {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) > observeLines {
		return nil, false
	}
	seen := make([]Observed, 0, len(lines))
	for _, l := range lines {
		p := observedLine.FindStringSubmatch(l)
		if p == nil {
			return nil, false
		}
		seen = append(seen, Observed{Name: p[1], Value: p[2]})
	}
	return seen, true
}
