package connpanel_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// listWith is a list naming the example connector at 1.0.0 (the install's
// digest) and, when newer, at 1.1.0 on another digest.
func listWith(newer bool) string {
	body := `catalog: 1
name: Acme
entries:
  - kind: connector
    name: example-dns
    label: Example DNS
    hint: Keeps your records.
    publisher: Acme
    versions:
      - version: 1.0.0
        image: ghcr.io/acme/dns:1@` + servicetest.Digest("a") + `
        contract: 1
`
	if newer {
		body += `      - version: 1.1.0
        image: ghcr.io/acme/dns:2@` + servicetest.Digest("b") + `
        contract: 1
`
	}
	return body
}

// listURL is the Connectors list of the rig's level.
func listURL(r *rig) string {
	if r.srv {
		return srvBase
	}
	return "/acme/-/drawer?tab=connectors"
}

// An installed connector with no connection is a row, with its setup and
// its drawer; a newer version on a list is offered on it too.
func TestUnconnectedInstallHasRow(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.installed(t)
		kind := service.ConnectorKindName(id)
		b := r.do("GET", listURL(r), nil).Body.String()
		need(t, b, "Example DNS", "Setup not finished", "Finish setup", "/new/"+kind+"?modal=1", "Installation", "/-/xconnectors/"+id)
		if !r.srv {
			need(t, b, `hx-get="/acme/-/xconnectors/`+id+`"`)
		}
		lack(t, b, "No connectors yet")

		if rec := r.do("GET", r.base+"/new/"+kind+"?modal=1", nil); rec.Code != http.StatusOK {
			t.Errorf("finish setup = %d\n%s", rec.Code, rec.Body)
		}
	})
}

func TestUnconnectedInstallOffersUpdate(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.installed(t)
		r.x.Release("ghcr.io/acme/dns:2", servicetest.Digest("b"), r.mf("1.1.0", "addresses.read", "nodes.read"))
		r.addList(t, "Acme", listWith(true), "")
		b := r.do("GET", listURL(r), nil).Body.String()
		need(t, b, "Setup not finished", "Update available", "/installs/"+id+"/update/review")
	})
}

// Once the install has a connection it is one row, the connection's, with
// no setup chip and no installation drawer.
func TestUnconnectedInstallGoesAwayWhenConnected(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		id := r.installed(t)
		if _, err := r.s.Orch.AddConnector(context.Background(), service.ConnectorAdd{OrgID: r.org, Kind: service.ConnectorKindName(id), Values: map[string]string{"token": "t"}}); err != nil {
			t.Fatal(err)
		}
		b := r.do("GET", listURL(r), nil).Body.String()
		lack(t, b, "Setup not finished", "Finish setup", "Installation")
		need(t, b, "Example DNS")
	})
}

// A member who may not manage connectors sees no install row.
func TestUnconnectedInstallNotForViewers(t *testing.T) {
	levels(t, func(t *testing.T, r *rig) {
		r.installed(t)
		var sess string
		if r.srv {
			sess = r.s.Session(t, r.s.User(t, "nobody@x.test", false))
		} else {
			m := r.s.User(t, "member@acme.test", false)
			r.s.Member(t, r.s.Org, m, "member")
			sess = r.s.Session(t, m)
		}
		rec := r.s.As(t, sess, "GET", listURL(r), nil)
		lack(t, rec.Body.String(), "Setup not finished", "Installation")
	})
}
