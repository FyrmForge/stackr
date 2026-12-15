package connpanel

import (
	"fmt"
	"strings"

	"github.com/labstack/echo/v5"
)

// Moved is one line per address change that touched this org's domains:
// the server's address and nodes stay out of it. The server level lists
// none (it has its own section).
func (p Panel) Moved(c *echo.Context) []string {
	org := p.Org(c)
	if org == nil {
		return nil
	}
	cs, err := p.Orch.AddressChangesFor(c.Request().Context(), org)
	if err != nil {
		return nil
	}
	var out []string
	for i := len(cs) - 1; i >= 0; i-- { // newest first
		ch := cs[i]
		if ch.Dismissed {
			continue
		}
		day := ch.At.Format("02-01") + ": "
		var parts []string
		for _, z := range ch.Done {
			if n := len(z.Moved); n > 0 {
				w := "records"
				if n == 1 {
					w = "record"
				}
				parts = append(parts, fmt.Sprintf("%d %s in %s", n, w, z.Zone))
			}
		}
		switch {
		case len(parts) > 0:
			out = append(out, day+"The server's address changed. "+strings.Join(parts, ", ")+" moved.")
		case ch.DoneAt == nil && len(ch.Zones) > 0:
			out = append(out, day+"The server's address changed. Records in "+strings.Join(ch.Zones, ", ")+" are moving.")
		}
	}
	return out
}
