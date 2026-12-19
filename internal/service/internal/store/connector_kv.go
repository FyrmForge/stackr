package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
)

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
	// Snapshot reads authenticated values for only this installation.
	Snapshot(ctx context.Context, installID string) ([]ConnectorKV, error)
	// Restore replaces only this installation's box with its saved values.
	Restore(ctx context.Context, installID string, entries []ConnectorKV) error
}

type connectorKV struct {
	q   querier
	box *secrets.Box
}

const (
	connectorKVLegacy    = 0
	connectorKVEncrypted = 1
	connectorKVSweptKey  = "connector_kv_sealed_v1"
)

type connectorKVRow struct {
	ConnectorKV
	Encoding int `db:"encoding"`
}

// The install ID is length-prefixed so its boundary is unambiguous even
// if one of the two IDs contains the separator.
func connectorKVLabel(installID, key string) string {
	return "connector_kv:" + strconv.Itoa(len(installID)) + ":" + installID + key
}

func (r connectorKVRow) plaintext(box *secrets.Box) ([]byte, error) {
	if r.Encoding != connectorKVEncrypted {
		return nil, fmt.Errorf("connector storage: %w: unexpected encoding", secrets.ErrDecrypt)
	}
	value, err := box.DecryptBytes(r.Value, connectorKVLabel(r.InstallID, r.Key))
	if err != nil {
		return nil, fmt.Errorf("connector storage: %w", err)
	}
	if r.Size != len(r.Key)+len(value) {
		return nil, fmt.Errorf("connector storage: %w: incorrect value size", secrets.ErrDecrypt)
	}
	if value == nil {
		value = []byte{}
	}
	return value, nil
}

func (s connectorKV) Get(ctx context.Context, installID, key string) (ConnectorKV, error) {
	var r connectorKVRow
	if err := s.q.GetContext(ctx, &r,
		"SELECT install_id, key, value, size, encoding FROM connector_kv WHERE install_id = ? AND key = ?", installID, key); err != nil {
		return ConnectorKV{}, mapErr(err)
	}
	value, err := r.plaintext(s.box)
	if err != nil {
		return ConnectorKV{}, err
	}
	r.Value = value
	return r.ConnectorKV, nil
}

func (s connectorKV) Put(ctx context.Context, installID, key string, value []byte) error {
	sealed, err := s.box.EncryptBytes(value, connectorKVLabel(installID, key))
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `INSERT INTO connector_kv (install_id, key, value, size, encoding) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (install_id, key) DO UPDATE SET value = excluded.value, size = excluded.size, encoding = excluded.encoding`,
		installID, key, sealed, len(key)+len(value), connectorKVEncrypted)
	return mapErr(err)
}

// ErrBoxFull and ErrTooManyKeys are PutWithin's refusals.
var (
	ErrBoxFull     = errors.New("the storage box is full")
	ErrTooManyKeys = errors.New("the storage box has too many keys")
)

func (s connectorKV) PutWithin(ctx context.Context, installID, key string, value []byte, maxBytes, maxKeys int) error {
	sealed, err := s.box.EncryptBytes(value, connectorKVLabel(installID, key))
	if err != nil {
		return err
	}
	size := len(key) + len(value)
	// A refusal is explained from one read of both counts; when that read
	// shows room (a delete landed in between) the write is tried once more.
	for range 2 {
		res, err := s.q.ExecContext(ctx, `INSERT INTO connector_kv (install_id, key, value, size, encoding)
		SELECT ?, ?, ?, ?, ? WHERE
		(SELECT COALESCE(SUM(size), 0) FROM connector_kv WHERE install_id = ? AND key <> ?) + ? <= ?
		AND (EXISTS (SELECT 1 FROM connector_kv WHERE install_id = ? AND key = ?)
			OR (SELECT COUNT(*) FROM connector_kv WHERE install_id = ?) < ?)
		ON CONFLICT (install_id, key) DO UPDATE SET value = excluded.value, size = excluded.size, encoding = excluded.encoding`,
			installID, key, sealed, size, connectorKVEncrypted, installID, key, size, maxBytes, installID, key, installID, maxKeys)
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

func (s connectorKV) Snapshot(ctx context.Context, installID string) ([]ConnectorKV, error) {
	var rows []connectorKVRow
	if err := s.q.SelectContext(ctx, &rows, `SELECT install_id, key, value, size, encoding FROM connector_kv
		WHERE install_id = ? ORDER BY key`, installID); err != nil {
		return nil, mapErr(err)
	}
	entries := make([]ConnectorKV, 0, len(rows))
	for _, row := range rows {
		value, err := row.plaintext(s.box)
		if err != nil {
			return nil, err
		}
		row.Value = value
		entries = append(entries, row.ConnectorKV)
	}
	return entries, nil
}

func (s connectorKV) Restore(ctx context.Context, installID string, entries []ConnectorKV) error {
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.InstallID != installID || seen[entry.Key] || entry.Size != len(entry.Key)+len(entry.Value) {
			return errs.Conflictf("The storage snapshot does not match this connector installation.")
		}
		seen[entry.Key] = true
	}
	return inTx(ctx, s.q, func(q querier) error {
		if _, err := q.ExecContext(ctx, `DELETE FROM connector_kv WHERE install_id = ?`, installID); err != nil {
			return mapErr(err)
		}
		tx := connectorKV{q, s.box}
		for _, entry := range entries {
			if err := tx.Put(ctx, installID, entry.Key, entry.Value); err != nil {
				return err
			}
		}
		return nil
	})
}

// SealConnectorKV converts pre-033 rows before connector requests can use
// the store. Call only after verifying the database's master key. The
// transaction commits every conversion and the completion marker together.
func (s *Store) SealConnectorKV(ctx context.Context) error {
	return inTx(ctx, s.db, func(q querier) error {
		if _, done, err := (settings{q, s.box}).Get(ctx, connectorKVSweptKey); err != nil {
			return err
		} else if done {
			var legacy bool
			if err := q.GetContext(ctx, &legacy, `SELECT EXISTS (SELECT 1 FROM connector_kv WHERE encoding = 0)`); err != nil {
				return mapErr(err)
			}
			if legacy {
				return fmt.Errorf("connector storage: %w: legacy value after storage migration", secrets.ErrDecrypt)
			}
			return nil
		}
		return resealConnectorKV(ctx, q, s.box, s.box)
	})
}

// VerifyConnectorKV authenticates all rows in the restored database without
// changing them. Ordinary reads authenticate each value before returning it.
func (s *Store) VerifyConnectorKV(ctx context.Context) error {
	return inTx(ctx, s.db, func(q querier) error {
		return walkConnectorKV(ctx, q, func(row connectorKVRow) error {
			_, err := row.plaintext(s.box)
			return err
		})
	})
}

func resealConnectorKV(ctx context.Context, q querier, old, next *secrets.Box) error {
	kvSettings := settings{q, next}
	_, done, err := kvSettings.Get(ctx, connectorKVSweptKey)
	if err != nil {
		return err
	}
	if err := walkConnectorKV(ctx, q, func(row connectorKVRow) error {
		value := row.Value
		if !done && row.Encoding == connectorKVLegacy {
			if row.Size != len(row.Key)+len(value) {
				return fmt.Errorf("connector storage: %w: incorrect legacy value size", secrets.ErrDecrypt)
			}
		} else {
			plain, err := row.plaintext(old)
			if err != nil {
				return err
			}
			if old == next {
				return nil
			}
			value = plain
		}
		sealed, err := next.EncryptBytes(value, connectorKVLabel(row.InstallID, row.Key))
		if err != nil {
			return err
		}
		return affected(q.ExecContext(ctx, `UPDATE connector_kv SET value = ?, encoding = ? WHERE install_id = ? AND key = ?`,
			sealed, connectorKVEncrypted, row.InstallID, row.Key))
	}); err != nil {
		return err
	}
	return kvSettings.Set(ctx, connectorKVSweptKey, "1")
}

// Walk bounded batches so a rotation or migration can cover the whole table
// in one transaction without keeping all installations' values in memory.
func walkConnectorKV(ctx context.Context, q querier, visit func(connectorKVRow) error) error {
	const query = `SELECT install_id, key, value, size, encoding FROM connector_kv`
	const order = ` ORDER BY install_id, key LIMIT 16`
	var rows []connectorKVRow
	if err := q.SelectContext(ctx, &rows, query+order); err != nil {
		return mapErr(err)
	}
	for len(rows) > 0 {
		for _, row := range rows {
			if err := visit(row); err != nil {
				return err
			}
		}
		last := rows[len(rows)-1]
		rows = nil
		if err := q.SelectContext(ctx, &rows, query+` WHERE (install_id, key) > (?, ?)`+order, last.InstallID, last.Key); err != nil {
			return mapErr(err)
		}
	}
	return nil
}
