CREATE TABLE ingress_cutovers (
    host        TEXT      PRIMARY KEY,
    direction   TEXT      NOT NULL CHECK (direction IN ('to_private', 'to_public')),
    step        TEXT      NOT NULL CHECK (step IN ('routes', 'records', 'split', 'retire', 'done')),
    generation  TEXT      NOT NULL DEFAULT '',
    acks        TEXT      NOT NULL DEFAULT '[]',
    report      TEXT      NOT NULL DEFAULT '',
    error       TEXT      NOT NULL DEFAULT '',
    started_at  DATETIME  NOT NULL,
    updated_at  DATETIME  NOT NULL
);
