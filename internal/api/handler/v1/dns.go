package v1

import (
	"net/http"
	"reflect"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// Connectors of a registered kind, and the DNS capability's verbs on them,
// at two levels: server ones (admin, /admin/...) and an org's (owner,
// /orgs/:org/...). The same handlers serve both; level says which.

type (
	// ManageIn is who may use a server connector's domain: these orgs,
	// or every org when empty. An org connector takes no org_ids. Adopt
	// is the existing records to take over, as the plan lists them.
	// Under is the name below the domain stackr manages at and under ("" =
	// the whole domain); a managed domain keeps its own.
	ManageIn struct {
		Confirm string           `json:"confirm,omitempty"`
		OrgIDs  []string         `json:"org_ids"`
		Adopt   []service.DNSRef `json:"adopt"`
		Under   string           `json:"under,omitempty"`
	}
	// RescopeIn is a managed domain's new scope: the name below it stackr
	// manages at and under ("" = the whole domain), and the existing
	// records to take over, as the rescope plan lists them. From is the
	// plan's from, required ("" is a scope, so a pointer tells missing
	// apart): a confirm of a plan gone stale is refused.
	RescopeIn struct {
		Confirm string           `json:"confirm,omitempty"`
		Under   string           `json:"under,omitempty"`
		From    *string          `json:"from" api:"required"`
		Adopt   []service.DNSRef `json:"adopt"`
	}
	// TileIngressIn is a managed domain's default ingress: "" or "direct"
	// clears it.
	TileIngressIn struct {
		TileIngress string `json:"tile_ingress"`
		// Confirm is the code of the 409 that listed the addresses it flips.
		Confirm string `json:"confirm,omitempty"`
	}
	// IngressOut is an ingress a managed domain's connection offers.
	IngressOut struct {
		Name  string `json:"name"`
		Label string `json:"label"`
		Hint  string `json:"hint"`
	}
	// DNSDomainOut is a domain as its connector sees it, with the ingresses
	// the connection offers besides direct.
	DNSDomainOut struct {
		service.DNSDomain
		Offered []IngressOut `json:"ingresses"`
	}
	// TakeOverIn is the domain typed out.
	TakeOverIn struct {
		Confirm string `json:"confirm"`
	}
)

func (ManageIn) BodyOptional() {}

// Level picks whose connectors a handler reaches.
type Level bool

const (
	ServerLevel Level = true
	OrgLevel    Level = false
)

func (l Level) org(c *echo.Context) *string {
	if l == ServerLevel {
		return nil
	}
	id := orgID(c)
	return &id
}

func (h *H) DNSConnectors(l Level) Endpoint {
	return Get(func(c *echo.Context) ([]service.Connector, error) {
		return list(h.Orch.DNSConnectors(rc(c), l.org(c)))
	})
}

func dnsDomainOut(d service.DNSDomain) DNSDomainOut {
	o := DNSDomainOut{DNSDomain: d, Offered: make([]IngressOut, 0, len(d.Ingresses))}
	for _, i := range d.Ingresses {
		o.Offered = append(o.Offered, IngressOut{Name: i.Name, Label: i.Label, Hint: i.Hint})
	}
	return o
}

func (h *H) DNSDomains(l Level) Endpoint {
	return Get(func(c *echo.Context) ([]DNSDomainOut, error) {
		ds, err := list(h.Orch.DNSDomains(rc(c), l.org(c), c.Param("connector")))
		out := make([]DNSDomainOut, len(ds))
		for i, d := range ds {
			out[i] = dnsDomainOut(d)
		}
		return out, err
	})
}

func (h *H) ManageDNSDomain(l Level) Endpoint {
	return h.asks(JSON(200, func(c *echo.Context, in ManageIn) (DNSDomainOut, error) {
		ctx := rc(c)
		if h.Orch.ProofNeeded(ctx, l.org(c), c.Param("connector"), c.Param("zone")) {
			// the check takes up to a minute, the request's clock is shorter
			rest, work, cancel := service.DetachedProof(ctx)
			defer cancel()
			c.SetRequest(c.Request().WithContext(rest))
			ctx = work
		}
		d, err := h.Orch.ManageDNSDomainAdopting(ctx, l.org(c), c.Param("connector"), c.Param("zone"), service.DNSScope(c.Param("zone"), in.Under), in.OrgIDs, in.Adopt, in.Confirm)
		return dnsDomainOut(d), err
	}))
}

// SetDNSDomainTileIngress sets the ingress new addresses in the managed
// domain use.
func (h *H) SetDNSDomainTileIngress(l Level) Endpoint {
	return h.asks(JSON(200, func(c *echo.Context, in TileIngressIn) (DNSDomainOut, error) {
		d, err := h.Orch.SetDNSDomainTileIngress(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), in.TileIngress, in.Confirm)
		return dnsDomainOut(d), err
	}))
}

// PlanDNSDomain is what managing the zone would write, the existing
// records it may adopt and the ones it leaves alone (?org_id=, repeated,
// as org_ids in the body; ?under= as under).
func (h *H) PlanDNSDomain(l Level) Endpoint {
	return Get(func(c *echo.Context) (service.DNSManagePlan, error) {
		under := service.DNSScope(c.Param("zone"), c.QueryParam("under"))
		return h.Orch.PlanManageDNSDomain(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), under, c.QueryParams()["org_id"])
	}).Q("org_id", "under")
}

// PlanRescopeDNSDomain is what changing a managed zone's scope to ?under=
// ("" = the whole domain) would do: the records handed back, written and
// adoptable, or the refusal.
func (h *H) PlanRescopeDNSDomain(l Level) Endpoint {
	return Get(func(c *echo.Context) (service.DNSRescopePlan, error) {
		under := service.DNSScope(c.Param("zone"), c.QueryParam("under"))
		return h.Orch.PlanRescopeDNSDomain(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), under)
	}).Q("under")
}

func (h *H) RescopeDNSDomain(l Level) Endpoint {
	return h.asks(JSON(200, func(c *echo.Context, in RescopeIn) (service.DNSDomain, error) {
		if in.From == nil {
			return service.DNSDomain{}, errs.Invalidf("from", "from is required: the from of the rescope plan this confirms")
		}
		return h.Orch.RescopeDNSDomain(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), service.DNSScope(c.Param("zone"), in.Under), in.From, in.Adopt, in.Confirm)
	}))
}

// DNSDomainRecords is the custom records declared on a managed domain
// itself.
func (h *H) DNSDomainRecords(l Level) Endpoint {
	return Get(func(c *echo.Context) (service.CustomRecords, error) {
		return h.Orch.DNSDomainRecords(rc(c), l.org(c), c.Param("connector"), c.Param("zone"))
	})
}

func (h *H) AddDNSDomainRecord(l Level) Endpoint {
	return JSON(201, func(c *echo.Context, in service.CustomRecordIn) (service.CustomRecord, error) {
		return h.Orch.AddDNSDomainRecord(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), in)
	})
}

func (h *H) RemoveDNSDomainRecord(l Level) Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.RemoveDNSDomainRecord(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), c.Param("record"))
	})
}

// UnmanageDNSDomainOut carries a note when the provider's records were left.
type UnmanageDNSDomainOut struct {
	Note string `json:"note,omitempty"`
}

// UnmanageDNSDomain answers 204 as it always did, and 200 with a note only
// when the provider's records were left.
func (h *H) UnmanageDNSDomain(l Level) Endpoint {
	return Endpoint{
		Out:    reflect.TypeFor[UnmanageDNSDomainOut](),
		Status: http.StatusOK,
		Note:   "Answers 204 with no body, or 200 with a note when the provider's records were left as they are.",
		Handle: func(c *echo.Context) error {
			note, err := h.Orch.UnmanageDNSDomainNoted(rc(c), l.org(c), c.Param("connector"), c.Param("zone"))
			if err != nil {
				return err
			}
			if note == "" {
				return c.NoContent(http.StatusNoContent)
			}
			return c.JSON(http.StatusOK, UnmanageDNSDomainOut{Note: note})
		},
	}
}

func (h *H) TakeOverDNSDomain(l Level) Endpoint {
	return Done(func(c *echo.Context, in TakeOverIn) error {
		return h.Orch.TakeOverDNSDomain(rc(c), l.org(c), c.Param("connector"), c.Param("zone"), in.Confirm)
	})
}

// RemoveConnector removes an org's connector of a registered kind, each
// capability cleaning up first.
func (h *H) RemoveConnector(l Level) Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.RemoveConnector(rc(c), l.org(c), c.Param("connector"))
	})
}

// ManagedDomains is every managed domain the level sees and the records
// stackr wrote on it (the Domains page); an org only its own tiles'.
func (h *H) ManagedDomains(l Level) Endpoint {
	return Get(func(c *echo.Context) ([]service.ManagedDomain, error) {
		return list(h.Orch.ManagedDomains(rc(c), l.org(c)))
	})
}

func (h *H) ManagedDomain(l Level) Endpoint {
	return Get(func(c *echo.Context) (service.ManagedDomain, error) {
		return h.Orch.ManagedDomainNamed(rc(c), l.org(c), c.Param("zone"))
	})
}
