package domain_test

import (
	"encoding/json"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"slices"
	"strings"
	"testing"
)

// The panel on the private server: its exact host only (no registry. host),
// and its certificate stays a plain name, never a wildcard.
func TestPanelOnPrivateServer(t *testing.T) {
	for _, on := range []bool{true, false} {
		in := privInstall()
		in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
		in.PanelPrivate = on
		in.PrivateHosts, in.ClosedHosts = nil, nil
		all, err := domainBuildAll(in)
		must(t, err)
		c := parse(t, all["ctl"])
		p := c.Apps.HTTP.Servers["private"]
		var hosts []string
		for _, r := range p.Routes {
			hosts = append(hosts, hostsOf(t, r)...)
		}
		if on != slices.Equal(hosts, []string{"panel.example.com"}) && on || !on && len(hosts) != 0 {
			t.Errorf("on=%v private hosts %v", on, hosts)
		}
		if on && !strings.Contains(string(p.Routes[1]), `"X-Forwarded-For"`) {
			t.Errorf("no client address from the PROXY header: %s", p.Routes[1])
		}
		if last := string(p.Routes[len(p.Routes)-1]); !strings.Contains(last, `"abort":true`) {
			t.Errorf("last private route is not an abort: %s", last)
		}
		if got := c.Apps.TLS.Certificates.Automate; slices.Contains(got, "*.panel.example.com") {
			t.Errorf("panel in wildcards %v", got)
		}
		pub := string(c.Apps.HTTP.Servers["https"].Routes[0])
		if !strings.Contains(pub, "registry.panel.example.com") {
			t.Errorf("public panel route changed: %s", pub)
		}
	}
}

func domainBuildAll(in domain.Install) (map[string]json.RawMessage, error) {
	return domain.BuildAll(in, nil, nil, nil)
}
