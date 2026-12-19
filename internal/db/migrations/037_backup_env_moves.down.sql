-- A legacy runner could replay an unfinished backup move with the old
-- transfer protocol. Abort downgrade while any such record is active.
CREATE TEMP TABLE backup_move_downgrade_guard (active INTEGER CHECK (active = 0));
INSERT INTO backup_move_downgrade_guard SELECT COUNT(*) FROM env_moves
    WHERE format = 2 AND finished_at IS NULL;
DROP TABLE backup_move_downgrade_guard;
DROP INDEX env_moves_one_backup_move;
ALTER TABLE env_moves DROP COLUMN operation;
ALTER TABLE env_moves DROP COLUMN format;
