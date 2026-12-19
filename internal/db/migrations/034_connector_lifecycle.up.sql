-- Keep lifecycle history after the connector install and its KV are removed.
-- The service validates the install and acquires its queue pause when creating a run.
CREATE TABLE connector_lifecycle_runs (
    id                TEXT NOT NULL PRIMARY KEY,
    install_id        TEXT NOT NULL,
    version           INTEGER NOT NULL CHECK (version > 0),
    stage             TEXT NOT NULL CHECK (stage IN ('install', 'upgrade', 'remove')),
    image             TEXT NOT NULL,
    image_digest      TEXT NOT NULL CHECK (image_digest <> ''),
    manifest          TEXT NOT NULL,
    source_version    TEXT NOT NULL,
    target_version    TEXT NOT NULL,
    settings_revision TEXT NOT NULL,
    actor_id          TEXT NOT NULL,
    actor_key_id      TEXT NOT NULL,
    status            TEXT NOT NULL CHECK (status IN ('pending', 'queued', 'running', 'ready', 'attention', 'done', 'abandoned')),
    generation        INTEGER NOT NULL CHECK (generation > 0),
    steps             TEXT NOT NULL CHECK (json_type(steps) = 'array'),
    attempts          TEXT NOT NULL CHECK (json_type(attempts) = 'array'),
    error             TEXT NOT NULL,
    created_at        DATETIME NOT NULL,
    updated_at        DATETIME NOT NULL,
    finished_at       DATETIME,
    CHECK ((status IN ('done', 'abandoned')) = (finished_at IS NOT NULL))
);

CREATE UNIQUE INDEX connector_lifecycle_one_open ON connector_lifecycle_runs (install_id) WHERE finished_at IS NULL;
