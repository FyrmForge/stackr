package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func TestConnectorKVMigrationRollsBackAndRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	mustNil(t, s.ConnectorInstalls.Create(ctx, store.ConnectorInstall{ID: "one", TokenHash: "one", CreatedAt: t0}))
	plain := append([]byte("enc2:"), 0, 255, 128)
	// Cross a batch boundary before the failing row to check the entire
	// conversion rolls back. These inserts use the legacy encoding default.
	for i := range 17 {
		key := fmt.Sprintf("state-%02d", i)
		_, err := s.DB().Exec(`INSERT INTO connector_kv (install_id, key, value, size) VALUES ('one', ?, ?, ?)`,
			key, plain, len(key)+len(plain))
		mustNil(t, err)
	}
	_, err := s.DB().Exec(`INSERT INTO connector_kv (install_id, key, value, size) VALUES ('one', 'zz', X'', 3)`)
	mustNil(t, err)
	if _, err := s.ConnectorKV.Get(ctx, "one", "state-00"); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("legacy value read before migration: %v", err)
	}
	if err := s.SealConnectorKV(ctx); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("conversion with an invalid size: %v", err)
	}
	var count int
	mustNil(t, s.DB().Get(&count, `SELECT COUNT(*) FROM connector_kv WHERE encoding <> 0`))
	if count != 0 {
		t.Fatalf("conversion committed %d rows on failure", count)
	}
	_, err = s.DB().Exec(`UPDATE connector_kv SET size = 2 WHERE key = 'zz'`)
	mustNil(t, err)
	mustNil(t, s.SealConnectorKV(ctx))
	mustNil(t, s.VerifyConnectorKV(ctx))
	got, err := s.ConnectorKV.Get(ctx, "one", "state-00")
	if err != nil || !bytes.Equal(got.Value, plain) || got.Size != len("state-00")+len(plain) {
		t.Fatalf("binary value or plaintext quota changed: size=%d err=%v", got.Size, err)
	}
	var before, after []byte
	mustNil(t, s.DB().Get(&before, `SELECT value FROM connector_kv WHERE key = 'state-00' AND encoding = 1`))
	if bytes.Equal(before, plain) {
		t.Fatal("value remained plaintext")
	}
	mustNil(t, s.SealConnectorKV(ctx))
	mustNil(t, s.DB().Get(&after, `SELECT value FROM connector_kv WHERE key = 'state-00' AND encoding = 1`))
	if !bytes.Equal(before, after) {
		t.Fatal("a second migration rewrote a sealed value")
	}
	got, err = s.ConnectorKV.Get(ctx, "one", "zz")
	if err != nil || got.Value == nil || len(got.Value) != 0 {
		t.Fatalf("empty value did not round-trip: %v", err)
	}
	_, err = s.DB().Exec(`UPDATE connector_kv SET encoding = 0 WHERE key = 'state-00'`)
	mustNil(t, err)
	if err := s.SealConnectorKV(ctx); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("conversion accepted a reset row marker: %v", err)
	}
}

func TestConnectorKVAuthenticatesInstallAndKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	for _, id := range []string{"one", "two"} {
		mustNil(t, s.ConnectorInstalls.Create(ctx, store.ConnectorInstall{ID: id, TokenHash: id, CreatedAt: t0}))
	}
	value := []byte{0, 255}
	mustNil(t, s.ConnectorKV.PutWithin(ctx, "one", "one", value, 5, 1))
	if err := s.ConnectorKV.PutWithin(ctx, "one", "one", value, 4, 1); !errors.Is(err, store.ErrBoxFull) {
		t.Fatalf("plaintext byte limit error = %v", err)
	}
	if err := s.ConnectorKV.PutWithin(ctx, "one", "two", value, 10, 1); !errors.Is(err, store.ErrTooManyKeys) {
		t.Fatalf("key limit error = %v", err)
	}
	mustNil(t, s.ConnectorKV.Put(ctx, "one", "two", value))
	mustNil(t, s.ConnectorKV.Put(ctx, "two", "one", value))
	mustNil(t, s.ConnectorKV.Put(ctx, "two", "nil", nil))
	mustNil(t, s.VerifyConnectorKV(ctx))
	var sealed []byte
	mustNil(t, s.DB().Get(&sealed, `SELECT value FROM connector_kv WHERE install_id = 'one' AND key = 'one'`))
	for _, row := range []struct{ installID, key string }{{"one", "two"}, {"two", "one"}, {"two", "nil"}} {
		ciphertext := sealed
		if row.key == "nil" {
			ciphertext = []byte{}
		}
		_, err := s.DB().Exec(`UPDATE connector_kv SET value = ? WHERE install_id = ? AND key = ?`, ciphertext, row.installID, row.key)
		mustNil(t, err)
		got, err := s.ConnectorKV.Get(ctx, row.installID, row.key)
		if !errors.Is(err, secrets.ErrDecrypt) || got.Value != nil {
			t.Errorf("tampered %s/%s did not fail closed: %v", row.installID, row.key, err)
		}
	}
	if err := s.VerifyConnectorKV(ctx); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("restore check accepted tampered values: %v", err)
	}
}
