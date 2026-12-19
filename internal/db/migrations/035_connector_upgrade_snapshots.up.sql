CREATE UNIQUE INDEX connector_lifecycle_install_identity ON connector_lifecycle_runs (id, install_id);
CREATE INDEX connector_lifecycle_results ON connector_lifecycle_runs (install_id, stage, status);

CREATE TABLE connector_upgrade_snapshots (
    run_id     TEXT NOT NULL PRIMARY KEY,
    install_id TEXT NOT NULL REFERENCES connector_installs (id) ON DELETE CASCADE,
    data       BLOB NOT NULL,
    created_at DATETIME NOT NULL,
    FOREIGN KEY (run_id, install_id) REFERENCES connector_lifecycle_runs (id, install_id) ON DELETE CASCADE
);
