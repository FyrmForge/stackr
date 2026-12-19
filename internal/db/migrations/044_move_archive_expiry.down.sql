-- Downgrading must not lose pending deletion decisions or completed tombstones.
CREATE TEMP TABLE move_archive_expiry_downgrade_guard (scheduled INTEGER CHECK (scheduled = 0));
INSERT INTO move_archive_expiry_downgrade_guard SELECT 1
WHERE EXISTS (SELECT 1 FROM backup_runs WHERE move_delete_after IS NOT NULL);
DROP TABLE move_archive_expiry_downgrade_guard;
DROP INDEX backup_runs_move_expiry;
ALTER TABLE backup_runs DROP COLUMN move_deleted_at;
ALTER TABLE backup_runs DROP COLUMN move_delete_after;
ALTER TABLE backup_runs DROP COLUMN move_expiry_location;
ALTER TABLE backup_runs DROP COLUMN move_expiry_prefix;
ALTER TABLE backup_runs DROP COLUMN move_expiry_scope;
ALTER TABLE backup_runs DROP COLUMN move_expiry_env;
