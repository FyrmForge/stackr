-- The panel converts encoding 0 to authenticated binary ciphertext (1)
-- after verifying the master key. The row marker is independent of value bytes.
ALTER TABLE connector_kv ADD COLUMN encoding INTEGER NOT NULL DEFAULT 0 CHECK (encoding IN (0, 1));
CREATE INDEX connector_kv_unsealed ON connector_kv (install_id, key) WHERE encoding = 0;
