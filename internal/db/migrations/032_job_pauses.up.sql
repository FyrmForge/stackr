ALTER TABLE jobs ADD COLUMN claims TEXT NOT NULL DEFAULT '[]';
ALTER TABLE jobs ADD COLUMN lane TEXT NOT NULL DEFAULT 'normal' CHECK (lane IN ('normal', 'system'));
ALTER TABLE jobs ADD COLUMN operation_id TEXT NOT NULL DEFAULT '';

CREATE TABLE job_pauses (
    resource     TEXT NOT NULL PRIMARY KEY CHECK (resource <> ''),
    operation_id TEXT NOT NULL CHECK (operation_id <> ''),
    phase        TEXT NOT NULL CHECK (phase <> ''),
    reason       TEXT NOT NULL,
    job_id       TEXT NOT NULL DEFAULT ''
);
