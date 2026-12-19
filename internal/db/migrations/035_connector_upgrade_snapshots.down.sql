CREATE TEMP TABLE connector_upgrade_downgrade_guard (
    snapshots INTEGER CHECK (snapshots = 0)
);
INSERT INTO connector_upgrade_downgrade_guard (snapshots)
SELECT 1 WHERE EXISTS (SELECT 1 FROM connector_upgrade_snapshots);
DROP TABLE connector_upgrade_downgrade_guard;

DROP TABLE connector_upgrade_snapshots;
DROP INDEX connector_lifecycle_results;
DROP INDEX connector_lifecycle_install_identity;
