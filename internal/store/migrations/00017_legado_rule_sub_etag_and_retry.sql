-- +goose Up
ALTER TABLE legado_rule_subs ADD COLUMN etag TEXT NOT NULL DEFAULT '';
ALTER TABLE legado_rule_subs ADD COLUMN body_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE legado_rule_subs ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
ALTER TABLE legado_rule_subs ADD COLUMN fail_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE legado_rule_subs ADD COLUMN next_retry_at INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE legado_rule_subs DROP COLUMN next_retry_at;
ALTER TABLE legado_rule_subs DROP COLUMN fail_count;
ALTER TABLE legado_rule_subs DROP COLUMN last_error;
ALTER TABLE legado_rule_subs DROP COLUMN body_sha256;
ALTER TABLE legado_rule_subs DROP COLUMN etag;
