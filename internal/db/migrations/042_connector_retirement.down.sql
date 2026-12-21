CREATE TEMP TABLE connector_retirement_downgrade_guard (
    retained_accounts INTEGER CHECK (retained_accounts = 0)
);
INSERT INTO connector_retirement_downgrade_guard (retained_accounts)
SELECT 1 WHERE EXISTS (SELECT 1 FROM connectors WHERE removal_state = 'removed');
DROP TABLE connector_retirement_downgrade_guard;

ALTER TABLE connectors DROP COLUMN removal_state;
