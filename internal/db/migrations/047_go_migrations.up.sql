-- One row per Go migration whose whole Up returned nil (internal/db/migrate.go).
-- IF NOT EXISTS: migrate-force 46 runs this file again.
CREATE TABLE IF NOT EXISTS go_migrations (
    version INTEGER PRIMARY KEY,
    done_at DATETIME NOT NULL
);
