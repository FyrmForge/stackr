-- Forgot password: one row per reset link the panel mailed. hash is the
-- SHA-256 of the token; the token is only in the mail.
CREATE TABLE password_resets (
    id          TEXT      PRIMARY KEY,
    user_id     TEXT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    hash        TEXT      NOT NULL UNIQUE,
    created_at  DATETIME  NOT NULL,
    expires_at  DATETIME  NOT NULL,
    used_at     DATETIME
);

-- One SMTP connector per server: the panel's mail goes through one.
CREATE UNIQUE INDEX connectors_server_smtp ON connectors (kind) WHERE org_id IS NULL AND kind = 'smtp';
