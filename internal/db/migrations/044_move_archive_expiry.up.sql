ALTER TABLE backup_runs ADD COLUMN move_expiry_env TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_runs ADD COLUMN move_expiry_scope TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_runs ADD COLUMN move_expiry_prefix TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_runs ADD COLUMN move_expiry_location TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_runs ADD COLUMN move_delete_after DATETIME;
ALTER TABLE backup_runs ADD COLUMN move_deleted_at DATETIME;
CREATE INDEX backup_runs_move_expiry ON backup_runs (move_delete_after)
WHERE move_delete_after IS NOT NULL AND move_deleted_at IS NULL;
