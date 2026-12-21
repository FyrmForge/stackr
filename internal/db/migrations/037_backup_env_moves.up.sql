ALTER TABLE env_moves ADD COLUMN format INTEGER NOT NULL DEFAULT 1 CHECK (format IN (1, 2));
ALTER TABLE env_moves ADD COLUMN operation TEXT NOT NULL DEFAULT '{}' CHECK (json_type(operation) = 'object');
CREATE UNIQUE INDEX env_moves_one_backup_move ON env_moves (env_id)
    WHERE format = 2 AND finished_at IS NULL;
