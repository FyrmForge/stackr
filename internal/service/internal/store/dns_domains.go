package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"time"
)

// DNSDomain is a row of dns_domains: a domain of a DNS connector's account
// that stackr manages. OrgID is the connector's org, nil for a server
// connector, whose domain is available to every org (ShareAll) or OrgIDs.
type DNSDomain struct {
	ID          string     `db:"id" json:"id"`
	ConnectorID string     `db:"connector_id" json:"connector_id"`
	OrgID       *string    `db:"org_id" json:"org_id"`
	Name        string     `db:"name" json:"name"`
	ShareAll    bool       `db:"share_all" json:"share_all"`
	OrgIDs      StringList `db:"org_ids" json:"org_ids"`
	// ResourceID is the domain resource stackr made for the domain; nil
	// when one already held its host.
	ResourceID *string `db:"resource_id" json:"resource_id"`
	// Scope is the name stackr manages at and under, inside Name; "" =
	// the whole domain.
	Scope     string    `db:"scope" json:"scope"`
	CreatedAt time.Time `db:"created_at" json:"created_at"`
	// Records is the custom DNS records declared on the domain itself.
	Records CustomRecords `db:"records" json:"records"`
	// TileIngress is the default for new addresses on the domain; "" = direct.
	TileIngress string `db:"tile_ingress" json:"tile_ingress"`
	// Facts is what the connector last reported about the domain.
	Facts Facts `db:"facts" json:"facts"`
}

// Fact is one thing a connector reports about a managed domain. A Warning
// marks a problem.
type Fact struct {
	Label     string `json:"label"`
	Value     string `json:"value"`
	Warning   string `json:"warning,omitempty"`
	LinkLabel string `json:"link_label,omitempty"`
	LinkURL   string `json:"link_url,omitempty"`
}

// Facts is a JSON list column; none reads back as nil.
type Facts []Fact

func (l Facts) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal([]Fact(l))
	return string(b), err
}

func (l *Facts) Scan(src any) error {
	if err := scanJSON("Facts", src, (*[]Fact)(l)); err != nil {
		return err
	}
	if len(*l) == 0 {
		*l = nil
	}
	return nil
}

type DNSDomainStore interface {
	Create(ctx context.Context, d DNSDomain) error
	Get(ctx context.Context, id string) (DNSDomain, error)
	Update(ctx context.Context, d DNSDomain) error
	Delete(ctx context.Context, id string) error
	ListByConnector(ctx context.Context, connectorID string) ([]DNSDomain, error)
	GetByName(ctx context.Context, name string) (DNSDomain, error)
	List(ctx context.Context) ([]DNSDomain, error)
	// SetFacts writes the facts column only, so a change to another column
	// of the row landing meanwhile is kept.
	SetFacts(ctx context.Context, id string, facts Facts) error
	// SetTileIngress writes the default ingress column only.
	SetTileIngress(ctx context.Context, id, ingress string) error
	// ListFor is the domains orgID may use: its own connectors', and the
	// server connectors' shared with it.
	ListFor(ctx context.Context, orgID string) ([]DNSDomain, error)
}

var dnsDomainsT = newTable[DNSDomain]("dns_domains", nil)

type dnsDomains struct{ crud[DNSDomain] }

func (s dnsDomains) ListByConnector(ctx context.Context, connectorID string) ([]DNSDomain, error) {
	return s.many(ctx, "connector_id = ? ORDER BY name", connectorID)
}

func (s dnsDomains) SetFacts(ctx context.Context, id string, facts Facts) error {
	res, err := s.q.ExecContext(ctx, "UPDATE dns_domains SET facts = ? WHERE id = ?", facts, id)
	return affected(res, err)
}

func (s dnsDomains) SetTileIngress(ctx context.Context, id, ingress string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE dns_domains SET tile_ingress = ? WHERE id = ?", ingress, id)
	return affected(res, err)
}

func (s dnsDomains) ListFor(ctx context.Context, orgID string) ([]DNSDomain, error) {
	return s.many(ctx, `org_id = ? OR (org_id IS NULL AND (share_all = 1 OR EXISTS
		(SELECT 1 FROM json_each(org_ids) WHERE value = ?))) ORDER BY name`, orgID, orgID)
}

func (s dnsDomains) GetByName(ctx context.Context, name string) (DNSDomain, error) {
	return s.one(ctx, "name = ?", name)
}

func (s dnsDomains) List(ctx context.Context) ([]DNSDomain, error) {
	return s.many(ctx, "1 = 1 ORDER BY name")
}
