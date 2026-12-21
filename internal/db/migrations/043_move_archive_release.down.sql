-- The move operation would retain its release record after the run lost its
-- release time. An older schema cannot represent that retention decision.
CREATE TEMP TABLE move_archive_release_downgrade_guard (
    released_archives INTEGER CHECK (released_archives = 0)
);
INSERT INTO move_archive_release_downgrade_guard (released_archives)
SELECT 1 WHERE EXISTS (SELECT 1 FROM backup_runs WHERE move_released_at IS NOT NULL);
DROP TABLE move_archive_release_downgrade_guard;

ALTER TABLE backup_runs DROP COLUMN move_released_at;
