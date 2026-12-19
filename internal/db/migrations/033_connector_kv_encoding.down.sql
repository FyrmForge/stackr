CREATE TEMP TABLE connector_kv_downgrade_guard (
    encrypted_values INTEGER CHECK (encrypted_values = 0)
);
INSERT INTO connector_kv_downgrade_guard (encrypted_values)
SELECT 1 WHERE EXISTS (SELECT 1 FROM connector_kv WHERE encoding <> 0)
   OR (EXISTS (SELECT 1 FROM settings WHERE key = 'connector_kv_sealed_v1')
       AND EXISTS (SELECT 1 FROM connector_kv));
DROP TABLE connector_kv_downgrade_guard;

DELETE FROM settings WHERE key = 'connector_kv_sealed_v1';
DROP INDEX connector_kv_unsealed;
ALTER TABLE connector_kv DROP COLUMN encoding;
