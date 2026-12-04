package store

import (
	"context"
	"errors"
	"time"
)

// ConnectorInstall is a row of connector_installs: an installed connector,
// one container on one node. OrgID nil = server level. Token is sealed; the
// store hands it back plain, TokenHash is what a lookup by token uses.
type ConnectorInstall struct {
	ID        string    `db:"id" json:"id"`
	OrgID     *string   `db:"org_id" json:"org_id"`
	Name      string    `db:"name" json:"name"`
	Label     string    `db:"label" json:"label"`
	Image     string    `db:"image" json:"image"`
	Digest    string    `db:"digest" json:"digest"`
	Source    string    `db:"source" json:"source"` // the reference the admin installed from, "" on older rows
	Manifest  string    `db:"manifest" json:"manifest"`
	NodeID    string    `db:"node_id" json:"node_id"`
	Port      int       `db:"port" json:"port"`
	MemoryMB  int       `db:"memory_mb" json:"memory_mb"`
	CPULimit  float64   `db:"cpu_limit" json:"cpu_limit"`
	Subnet    string    `db:"subnet" json:"subnet"`
	Token     string    `db:"token" json:"-"`
	TokenHash string    `db:"token_hash" json:"-"`
	CreatedAt time.Time `db:"created_at" json:"created_at"`
}

type ConnectorInstallStore interface {
	Create(ctx context.Context, c ConnectorInstall) error
	Get(ctx context.Context, id string) (ConnectorInstall, error)
	GetByTokenHash(ctx context.Context, hash string) (ConnectorInstall, error)
	// ListByOrg is an org's installs by name; ListServer the server level
	// ones; ListAll every one; ListByNode those that run on a node.
	ListByOrg(ctx context.Context, orgID string) ([]ConnectorInstall, error)
	ListServer(ctx context.Context) ([]ConnectorInstall, error)
	ListAll(ctx context.Context) ([]ConnectorInstall, error)
	ListByNode(ctx context.Context, nodeID string) ([]ConnectorInstall, error)
	// Update writes label, image, digest, source, manifest, node, port and
	// limits only: never the subnet or the token, so a stale read cannot put
	// back what SetSubnet or SetToken just wrote.
	Update(ctx context.Context, c ConnectorInstall) error
	// SetToken writes the sealed token and its hash only.
	SetToken(ctx context.Context, id, token, hash string) error
	// SetSubnet writes the subnet column only, so a stale read cannot put back
	// what a move or a limits change just wrote.
	SetSubnet(ctx context.Context, id, subnet string) error
	Delete(ctx context.Context, id string) error
}

var connectorInstallsT = newTable("connector_installs", func(c *ConnectorInstall) []*string { return []*string{&c.Token} })

type connectorInstalls struct{ crud[ConnectorInstall] }

func (s connectorInstalls) Update(ctx context.Context, c ConnectorInstall) error {
	return affected(s.q.ExecContext(ctx, `UPDATE connector_installs SET label = ?, image = ?, digest = ?, source = ?,
		manifest = ?, node_id = ?, port = ?, memory_mb = ?, cpu_limit = ? WHERE id = ?`,
		c.Label, c.Image, c.Digest, c.Source, c.Manifest, c.NodeID, c.Port, c.MemoryMB, c.CPULimit, c.ID))
}

func (s connectorInstalls) SetToken(ctx context.Context, id, token, hash string) error {
	row := ConnectorInstall{ID: id, Token: token}
	if err := s.seal(&row); err != nil {
		return err
	}
	return affected(s.q.ExecContext(ctx, "UPDATE connector_installs SET token = ?, token_hash = ? WHERE id = ?", row.Token, hash, id))
}

func (s connectorInstalls) SetSubnet(ctx context.Context, id, subnet string) error {
	return affected(s.q.ExecContext(ctx, "UPDATE connector_installs SET subnet = ? WHERE id = ?", subnet, id))
}

func (s connectorInstalls) GetByTokenHash(ctx context.Context, hash string) (ConnectorInstall, error) {
	return s.one(ctx, "token_hash = ?", hash)
}

func (s connectorInstalls) ListByOrg(ctx context.Context, orgID string) ([]ConnectorInstall, error) {
	return s.many(ctx, "org_id = ? ORDER BY name", orgID)
}

func (s connectorInstalls) ListServer(ctx context.Context) ([]ConnectorInstall, error) {
	return s.many(ctx, "org_id IS NULL ORDER BY name")
}

func (s connectorInstalls) ListAll(ctx context.Context) ([]ConnectorInstall, error) {
	return s.many(ctx, "1 = 1 ORDER BY id")
}

func (s connectorInstalls) ListByNode(ctx context.Context, nodeID string) ([]ConnectorInstall, error) {
	return s.many(ctx, "node_id = ? ORDER BY id", nodeID)
}

// ConnectorGrant is one approved permission of an install.
type ConnectorGrant struct {
	InstallID  string `db:"install_id" json:"install_id"`
	Permission string `db:"permission" json:"permission"`
	Reason     string `db:"reason" json:"reason"`
}

type ConnectorGrantStore interface {
	// List is an install's grants by permission.
	List(ctx context.Context, installID string) ([]ConnectorGrant, error)
	// Set replaces an install's grants in one transaction.
	Set(ctx context.Context, installID string, grants []ConnectorGrant) error
}

type connectorGrants struct{ q querier }

func (s connectorGrants) List(ctx context.Context, installID string) ([]ConnectorGrant, error) {
	var rows []ConnectorGrant
	err := s.q.SelectContext(ctx, &rows,
		"SELECT install_id, permission, reason FROM connector_grants WHERE install_id = ? ORDER BY permission", installID)
	return rows, mapErr(err)
}

func (s connectorGrants) Set(ctx context.Context, installID string, grants []ConnectorGrant) error {
	return inTx(ctx, s.q, func(q querier) error {
		if _, err := q.ExecContext(ctx, "DELETE FROM connector_grants WHERE install_id = ?", installID); err != nil {
			return mapErr(err)
		}
		for _, g := range grants {
			if _, err := q.ExecContext(ctx,
				"INSERT INTO connector_grants (install_id, permission, reason) VALUES (?, ?, ?)",
				installID, g.Permission, g.Reason); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

// ConnectorKV is one entry of an install's storage box.
type ConnectorKV struct {
	InstallID string `db:"install_id" json:"install_id"`
	Key       string `db:"key" json:"key"`
	Value     []byte `db:"value" json:"value"`
	Size      int    `db:"size" json:"size"`
}

type ConnectorKVStore interface {
	// Get is ErrNotFound for a missing key.
	Get(ctx context.Context, installID, key string) (ConnectorKV, error)
	// Put writes or replaces one entry; Size is len(key)+len(value).
	Put(ctx context.Context, installID, key string, value []byte) error
	// PutWithin is Put that refuses, in the same statement, an entry that
	// takes the install over maxBytes (ErrBoxFull) or a new key beyond
	// maxKeys (ErrTooManyKeys).
	PutWithin(ctx context.Context, installID, key string, value []byte, maxBytes, maxKeys int) error
	// Delete of a missing key is not an error.
	Delete(ctx context.Context, installID, key string) error
	// List is the entries whose key starts with prefix, by key. Value is
	// not read: only the key and size are filled.
	List(ctx context.Context, installID, prefix string) ([]ConnectorKV, error)
	// Used is the bytes the install stores, leaving out one key (the one
	// about to be replaced).
	Used(ctx context.Context, installID, exceptKey string) (int, error)
}

type connectorKV struct{ q querier }

func (s connectorKV) Get(ctx context.Context, installID, key string) (ConnectorKV, error) {
	var r ConnectorKV
	err := s.q.GetContext(ctx, &r,
		"SELECT install_id, key, value, size FROM connector_kv WHERE install_id = ? AND key = ?", installID, key)
	return r, mapErr(err)
}

func (s connectorKV) Put(ctx context.Context, installID, key string, value []byte) error {
	if value == nil {
		value = []byte{}
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO connector_kv (install_id, key, value, size) VALUES (?, ?, ?, ?)
		ON CONFLICT (install_id, key) DO UPDATE SET value = excluded.value, size = excluded.size`,
		installID, key, value, len(key)+len(value))
	return mapErr(err)
}

// ErrBoxFull and ErrTooManyKeys are PutWithin's refusals.
var (
	ErrBoxFull     = errors.New("the storage box is full")
	ErrTooManyKeys = errors.New("the storage box has too many keys")
)

func (s connectorKV) PutWithin(ctx context.Context, installID, key string, value []byte, maxBytes, maxKeys int) error {
	if value == nil {
		value = []byte{}
	}
	size := len(key) + len(value)
	// A refusal is explained from one read of both counts; when that read
	// shows room (a delete landed in between) the write is tried once more.
	for range 2 {
		res, err := s.q.ExecContext(ctx, `INSERT INTO connector_kv (install_id, key, value, size)
		SELECT ?, ?, ?, ? WHERE
		(SELECT COALESCE(SUM(size), 0) FROM connector_kv WHERE install_id = ? AND key <> ?) + ? <= ?
		AND (EXISTS (SELECT 1 FROM connector_kv WHERE install_id = ? AND key = ?)
			OR (SELECT COUNT(*) FROM connector_kv WHERE install_id = ?) < ?)
		ON CONFLICT (install_id, key) DO UPDATE SET value = excluded.value, size = excluded.size`,
			installID, key, value, size, installID, key, size, maxBytes, installID, key, installID, maxKeys)
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		var c struct {
			Used   int  `db:"used"`
			Keys   int  `db:"keys"`
			Exists bool `db:"has"`
		}
		if err := s.q.GetContext(ctx, &c, `SELECT COALESCE(SUM(CASE WHEN key <> ? THEN size END), 0) AS used, COUNT(*) AS keys,
			COALESCE(MAX(key = ?), 0) AS has FROM connector_kv WHERE install_id = ?`, key, key, installID); err != nil {
			return mapErr(err)
		}
		if c.Used+size > maxBytes {
			return ErrBoxFull
		}
		if !c.Exists && c.Keys >= maxKeys {
			return ErrTooManyKeys
		}
	}
	return ErrBoxFull
}

func (s connectorKV) Delete(ctx context.Context, installID, key string) error {
	_, err := s.q.ExecContext(ctx, "DELETE FROM connector_kv WHERE install_id = ? AND key = ?", installID, key)
	return mapErr(err)
}

// List compares the prefix by substr, so no LIKE character needs escaping.
func (s connectorKV) List(ctx context.Context, installID, prefix string) ([]ConnectorKV, error) {
	var rows []ConnectorKV
	err := s.q.SelectContext(ctx, &rows, `SELECT install_id, key, size FROM connector_kv
		WHERE install_id = ? AND substr(key, 1, length(?)) = ? ORDER BY key`, installID, prefix, prefix)
	return rows, mapErr(err)
}

func (s connectorKV) Used(ctx context.Context, installID, exceptKey string) (int, error) {
	var n int
	err := s.q.GetContext(ctx, &n,
		"SELECT COALESCE(SUM(size), 0) FROM connector_kv WHERE install_id = ? AND key <> ?", installID, exceptKey)
	return n, mapErr(err)
}
