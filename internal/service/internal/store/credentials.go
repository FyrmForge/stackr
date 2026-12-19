package store

import (
	"context"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// Credential is a row of credentials: registry pull creds for one org.
type Credential struct {
	ID        string    `db:"id" json:"id"`
	OrgID     string    `db:"org_id" json:"org_id"`
	Name      string    `db:"name" json:"name"`
	URL       string    `db:"url" json:"url"`
	Username  string    `db:"username" json:"username"`
	Password  string    `db:"password" json:"-"`
	CreatedAt time.Time `db:"created_at" json:"created_at"`
}

type CredentialStore interface {
	Create(ctx context.Context, c Credential) error
	Get(ctx context.Context, id string) (Credential, error)
	ListByOrg(ctx context.Context, orgID string) ([]Credential, error)
	Update(ctx context.Context, c Credential) error
	Delete(ctx context.Context, id string) error
}

var credentialsT = newTable("credentials", func(c *Credential) []*string { return []*string{&c.Password} })

type credentials struct{ crud[Credential] }

func (s credentials) ListByOrg(ctx context.Context, orgID string) ([]Credential, error) {
	return s.many(ctx, "org_id = ?", orgID)
}

// Connector removal states. An empty state represents an active or pending account.
const (
	ConnectorRemoving = "removing"
	ConnectorRemoved  = "removed"
)

// Connector is a row of connectors: one connection of a kind, an org's or
// the server's (OrgID nil), which the admin shares with named orgs
// (connector_shares) or all of them (ShareAll). Settings is the kind's
// sealed blob. Host is the host a git connection serves (its Git source
// says); any other kind holds its kind there.
type Connector struct {
	ID           string    `db:"id" json:"id"`
	OrgID        *string   `db:"org_id" json:"org_id"`
	Kind         string    `db:"kind" json:"kind"`
	Name         string    `db:"name" json:"name"`
	Host         string    `db:"host" json:"host"`
	Settings     string    `db:"settings" json:"-"`
	RemovalState string    `db:"removal_state" json:"-"`
	CreatedAt    time.Time `db:"created_at" json:"created_at"`
	ShareAll     bool      `db:"share_all" json:"share_all"`
	// Capabilities is what the connector does: "git", "dns".
	Capabilities StringList `db:"capabilities" json:"capabilities"`
	// CheckedAt is when the core last asked the provider (nil = never),
	// CheckError what it refused then ("" = working).
	CheckedAt  *time.Time `db:"checked_at" json:"checked_at"`
	CheckError string     `db:"check_error" json:"check_error"`
	// Shared marks a server connector in an org's list; not a column.
	Shared bool `db:"-" json:"shared"`
	// Pending: its setup is out at the provider; not a column.
	Pending bool `db:"-" json:"pending"`
}

type ConnectorStore interface {
	Create(ctx context.Context, c Connector) error
	Get(ctx context.Context, id string) (Connector, error)
	Kind(ctx context.Context, id string) (string, error)
	GetByHost(ctx context.Context, orgID, host string) (Connector, error)
	ListByOrg(ctx context.Context, orgID string) ([]Connector, error)
	// ListAll is every connector, org and server.
	ListAll(ctx context.Context) ([]Connector, error)
	// CountByKind is how many connectors have kind, without reading their settings.
	CountByKind(ctx context.Context, kind string) (int, error)
	SettingsByKind(ctx context.Context, kind string) ([]ConnectorSettings, error)
	// RestoreSettingsByKind restores settings only while the saved and live
	// connection IDs for this kind match exactly.
	RestoreSettingsByKind(ctx context.Context, kind string, saved []ConnectorSettings) error
	// ListServer is the server connectors (no org), by name.
	ListServer(ctx context.Context) ([]Connector, error)
	// ListSharedWith is the server connectors an org may read: shared with
	// all orgs, or with this one by name.
	ListSharedWith(ctx context.Context, orgID string) ([]Connector, error)
	// ShareOrgs is the org ids a server connector is shared with by name
	// (share_all is the row's own flag).
	ShareOrgs(ctx context.Context, id string) ([]string, error)
	// SetShares replaces a connector's named orgs.
	SetShares(ctx context.Context, id string, orgIDs []string) error
	// MakeServer turns org orgID's connector id into a server one shared with
	// that org, in one transaction: the id stays, so every binding follows.
	MakeServer(ctx context.Context, id, orgID string) error
	// SetShareAll, SetName and SetApp write the one thing that changed, so
	// a stale read cannot put back columns another writer just set.
	SetShareAll(ctx context.Context, id string, all bool) error
	SetName(ctx context.Context, id, name string) error
	// SetApp is the finished handshake: the name and the (sealed) settings.
	SetApp(ctx context.Context, id, name, settings string) error
	// SetSettings rewrites the settings blob only.
	SetSettings(ctx context.Context, id, settings string) error
	SetRemovalState(ctx context.Context, id, state string) error
	// SetCheck records a check of the provider: when, and its refusal.
	SetCheck(ctx context.Context, id string, at time.Time, refusal string) error
	Update(ctx context.Context, c Connector) error
	Delete(ctx context.Context, id string) error
}

var connectorsT = newTable("connectors", func(c *Connector) []*string { return []*string{&c.Settings} })

type connectors struct{ crud[Connector] }

func (s connectors) Kind(ctx context.Context, id string) (string, error) {
	var kind string
	err := s.q.GetContext(ctx, &kind, `SELECT kind FROM connectors WHERE id = ?`, id)
	return kind, mapErr(err)
}

// ConnectorSettings is one connection's settings for a lifecycle operation.
type ConnectorSettings struct {
	ID       string  `json:"id"`
	Kind     string  `json:"kind"`
	Settings string  `json:"settings"`
	OrgID    *string `json:"-"`
}

func (s connectors) SettingsByKind(ctx context.Context, kind string) ([]ConnectorSettings, error) {
	var rows []Connector
	if err := s.q.SelectContext(ctx, &rows, `SELECT id, org_id, settings FROM connectors WHERE kind = ?`, kind); err != nil {
		return nil, mapErr(err)
	}
	settings := make([]ConnectorSettings, 0, len(rows))
	for _, row := range rows {
		if err := s.open(&row); err != nil {
			return nil, err
		}
		settings = append(settings, ConnectorSettings{ID: row.ID, Kind: kind, Settings: row.Settings, OrgID: row.OrgID})
	}
	return settings, nil
}

func (s connectors) RestoreSettingsByKind(ctx context.Context, kind string, saved []ConnectorSettings) error {
	return inTx(ctx, s.q, func(q querier) error {
		var ids []string
		if err := q.SelectContext(ctx, &ids, `SELECT id FROM connectors WHERE kind = ?`, kind); err != nil {
			return mapErr(err)
		}
		changed := errs.Conflictf("The connector's connections changed since the upgrade snapshot.")
		byID := make(map[string]string, len(saved))
		for _, entry := range saved {
			if entry.Kind != kind {
				return changed
			}
			byID[entry.ID] = entry.Settings
		}
		if len(ids) != len(saved) || len(byID) != len(saved) {
			return changed
		}
		for _, id := range ids {
			if _, ok := byID[id]; !ok {
				return changed
			}
		}
		tx := connectors{crud[Connector]{q, s.box, connectorsT}}
		for _, id := range ids {
			if err := tx.SetSettings(ctx, id, byID[id]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s connectors) GetByHost(ctx context.Context, orgID, host string) (Connector, error) {
	return s.one(ctx, "org_id = ? AND host = ?", orgID, host)
}

func (s connectors) MakeServer(ctx context.Context, id, orgID string) error {
	return inTx(ctx, s.q, func(q querier) error {
		if err := affected(q.ExecContext(ctx, "UPDATE connectors SET org_id = NULL WHERE id = ? AND org_id = ?", id, orgID)); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, "INSERT INTO connector_shares (connector_id, org_id) VALUES (?, ?)", id, orgID)
		return mapErr(err)
	})
}

func (s connectors) SetShareAll(ctx context.Context, id string, all bool) error {
	res, err := s.q.ExecContext(ctx, "UPDATE connectors SET share_all = ? WHERE id = ?", all, id)
	return affected(res, err)
}

func (s connectors) SetName(ctx context.Context, id, name string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE connectors SET name = ? WHERE id = ?", name, id)
	return affected(res, err)
}

func (s connectors) SetApp(ctx context.Context, id, name, settings string) error {
	row := Connector{ID: id, Settings: settings}
	if err := s.seal(&row); err != nil {
		return err
	}
	res, err := s.q.ExecContext(ctx, "UPDATE connectors SET name = ?, settings = ? WHERE id = ?", name, row.Settings, id)
	return affected(res, err)
}

func (s connectors) SetSettings(ctx context.Context, id, settings string) error {
	row := Connector{ID: id, Settings: settings}
	if err := s.seal(&row); err != nil {
		return err
	}
	res, err := s.q.ExecContext(ctx, "UPDATE connectors SET settings = ? WHERE id = ?", row.Settings, id)
	return affected(res, err)
}

func (s connectors) SetRemovalState(ctx context.Context, id, state string) error {
	return affected(s.q.ExecContext(ctx, "UPDATE connectors SET removal_state = ? WHERE id = ?", state, id))
}

func (s connectors) SetCheck(ctx context.Context, id string, at time.Time, refusal string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE connectors SET checked_at = ?, check_error = ? WHERE id = ?", at, refusal, id)
	return affected(res, err)
}

func (s connectors) ListByOrg(ctx context.Context, orgID string) ([]Connector, error) {
	return s.many(ctx, "org_id = ?", orgID)
}

func (s connectors) ListAll(ctx context.Context) ([]Connector, error) {
	return s.many(ctx, "1 = 1 ORDER BY id")
}

func (s connectors) CountByKind(ctx context.Context, kind string) (int, error) {
	var n int
	err := s.q.GetContext(ctx, &n, "SELECT COUNT(*) FROM connectors WHERE kind = ?", kind)
	return n, mapErr(err)
}

func (s connectors) ListServer(ctx context.Context) ([]Connector, error) {
	return s.many(ctx, "org_id IS NULL ORDER BY name")
}

func (s connectors) ListSharedWith(ctx context.Context, orgID string) ([]Connector, error) {
	return s.many(ctx, `org_id IS NULL AND (share_all = 1 OR id IN
		(SELECT connector_id FROM connector_shares WHERE org_id = ?)) ORDER BY name`, orgID)
}

func (s connectors) ShareOrgs(ctx context.Context, id string) ([]string, error) {
	var ids []string
	err := s.q.SelectContext(ctx, &ids, "SELECT org_id FROM connector_shares WHERE connector_id = ? ORDER BY org_id", id)
	return ids, mapErr(err)
}

// SetShares clears then inserts in one transaction (or the caller's, when the
// store is already bound to one).
func (s connectors) SetShares(ctx context.Context, id string, orgIDs []string) error {
	return inTx(ctx, s.q, func(q querier) error {
		if _, err := q.ExecContext(ctx, "DELETE FROM connector_shares WHERE connector_id = ?", id); err != nil {
			return mapErr(err)
		}
		for _, o := range orgIDs {
			if _, err := q.ExecContext(
				ctx,
				"INSERT OR IGNORE INTO connector_shares (connector_id, org_id) VALUES (?, ?)",
				id,
				o,
			); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}
