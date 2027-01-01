-- Connector catalog lists: the built-in FyrmForge list and the ones an admin
-- adds by https address. body keeps the last good copy, error says why the
-- last read failed. The built-in row's address comes from the build, so its
-- url stays empty. IF NOT EXISTS and OR IGNORE: the file runs again on
-- migrate-force.
CREATE TABLE IF NOT EXISTS catalog_lists (
    id         TEXT      PRIMARY KEY,
    url        TEXT      NOT NULL UNIQUE,
    name       TEXT      NOT NULL,
    enabled    INTEGER   NOT NULL DEFAULT 1,
    body       TEXT      NOT NULL DEFAULT '',
    fetched_at TIMESTAMP,
    tried_at   TIMESTAMP,
    error      TEXT      NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL
);

INSERT OR IGNORE INTO catalog_lists (id, url, name, enabled, body, created_at)
VALUES ('default', '', 'FyrmForge', 1, '', CURRENT_TIMESTAMP);
