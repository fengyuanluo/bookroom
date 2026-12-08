-- +goose Up
CREATE TABLE revoked_jtis (
    jti        TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL
);

CREATE INDEX idx_revoked_jtis_expires ON revoked_jtis (expires_at);

-- +goose Down
DROP INDEX IF EXISTS idx_revoked_jtis_expires;
DROP TABLE IF EXISTS revoked_jtis;
