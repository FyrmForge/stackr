-- Operators imported from a YAML file: one row per operator, its immutable
-- revisions, the orgs it is shared with, and the slots its slices hold.
-- Every statement here is IF NOT EXISTS, so the step runs again after a
-- crash. The columns added to existing tables are in m049.go: SQLite has
-- no ADD COLUMN IF NOT EXISTS.
CREATE TABLE IF NOT EXISTS operators (
    id                  TEXT     PRIMARY KEY,
    name                TEXT     NOT NULL UNIQUE,
    label               TEXT     NOT NULL,
    current_revision_id TEXT     REFERENCES operator_revisions (id),
    all_orgs            INTEGER  NOT NULL DEFAULT 0,
    created_at          DATETIME NOT NULL,
    updated_at          DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS operator_revisions (
    id           TEXT     PRIMARY KEY,
    operator_id  TEXT     NOT NULL REFERENCES operators (id) ON DELETE CASCADE,
    number       INTEGER  NOT NULL,
    contract     INTEGER  NOT NULL,
    hash         TEXT     NOT NULL,
    version      TEXT     NOT NULL,
    image_digest TEXT     NOT NULL,
    source       TEXT     NOT NULL,
    yaml         TEXT     NOT NULL,
    approved_by  TEXT     NOT NULL,
    created_at   DATETIME NOT NULL,
    UNIQUE (operator_id, number)
);

-- A revision is what was reviewed; a change is a new revision.
CREATE TRIGGER IF NOT EXISTS operator_revisions_immutable
BEFORE UPDATE ON operator_revisions
BEGIN
    SELECT RAISE(ABORT, 'operator revisions are immutable');
END;

CREATE TABLE IF NOT EXISTS operator_orgs (
    operator_id TEXT NOT NULL REFERENCES operators (id) ON DELETE CASCADE,
    org_id      TEXT NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    PRIMARY KEY (operator_id, org_id)
);

-- A slot is a number an instance's slices hold. A new id each time a slot
-- is taken, so a released and retaken slot is a new row.
CREATE TABLE IF NOT EXISTS operated_slots (
    id          TEXT     PRIMARY KEY,
    instance_id TEXT     NOT NULL REFERENCES operated_instances (id) ON DELETE CASCADE,
    slot        INTEGER  NOT NULL,
    db_name     TEXT     NOT NULL,
    created_at  DATETIME NOT NULL,
    UNIQUE (instance_id, slot),
    UNIQUE (instance_id, db_name)
);
