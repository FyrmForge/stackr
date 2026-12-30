-- One row per Go migration whose whole Up returned nil (internal/db/migrate.go).
-- IF NOT EXISTS: migrate-force 46 runs this file again.
CREATE TABLE IF NOT EXISTS go_migrations (
    version INTEGER PRIMARY KEY,
    done_at DATETIME NOT NULL
);

-- Data left on an instance by on_remove: keep, found again by the address of
-- the slice that held it. Not by environment id: a deleted and recreated env
-- finds its data. org_id has no foreign key on purpose: the record outlives
-- the org as long as the database does, so nobody else is handed its name.
CREATE TABLE IF NOT EXISTS kept_slices (
    id          TEXT     PRIMARY KEY,
    instance_id TEXT     NOT NULL REFERENCES operated_instances (id) ON DELETE CASCADE,
    org_id      TEXT     NOT NULL,
    stack_slug  TEXT     NOT NULL,
    env_slug    TEXT     NOT NULL,
    slice_slug  TEXT     NOT NULL,
    db_name     TEXT     NOT NULL,
    created_at  DATETIME NOT NULL,
    UNIQUE (instance_id, db_name)
);
