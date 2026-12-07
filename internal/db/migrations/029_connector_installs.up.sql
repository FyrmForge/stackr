-- Installed connectors (package 2). An install is a connector somebody else
-- wrote, run as one container. org_id NULL = server level. token is sealed;
-- token_hash is what the lookup by token uses. node_id has no foreign key,
-- like every other node reference.
CREATE TABLE connector_installs (
    id          TEXT      PRIMARY KEY,
    org_id      TEXT      REFERENCES orgs (id) ON DELETE CASCADE,
    name        TEXT      NOT NULL,
    label       TEXT      NOT NULL,
    image       TEXT      NOT NULL,
    digest      TEXT      NOT NULL,
    source      TEXT      NOT NULL DEFAULT '',
    manifest    TEXT      NOT NULL,
    node_id     TEXT      NOT NULL,
    port        INTEGER   NOT NULL,
    memory_mb   INTEGER   NOT NULL,
    cpu_limit   REAL      NOT NULL,
    subnet      TEXT      NOT NULL DEFAULT '',
    token       TEXT      NOT NULL,
    token_hash  TEXT      NOT NULL UNIQUE,
    created_at  DATETIME  NOT NULL
);
CREATE INDEX connector_installs_node ON connector_installs (node_id);

-- One row per approved permission.
CREATE TABLE connector_grants (
    install_id  TEXT  NOT NULL REFERENCES connector_installs (id) ON DELETE CASCADE,
    permission  TEXT  NOT NULL,
    reason      TEXT  NOT NULL,
    PRIMARY KEY (install_id, permission)
);

-- The storage box: size is the length of the key plus the value, in bytes.
CREATE TABLE connector_kv (
    install_id  TEXT     NOT NULL REFERENCES connector_installs (id) ON DELETE CASCADE,
    key         TEXT     NOT NULL,
    value       BLOB     NOT NULL,
    size        INTEGER  NOT NULL,
    PRIMARY KEY (install_id, key)
);
