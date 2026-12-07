-- +goose Up
ALTER TABLE provider_state ADD COLUMN enabled INTEGER;
ALTER TABLE provider_state ADD COLUMN priority INTEGER;
ALTER TABLE provider_state ADD COLUMN rate_limit REAL;
ALTER TABLE provider_state ADD COLUMN settings_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE provider_state ADD COLUMN last_error TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE provider_state DROP COLUMN last_error;
ALTER TABLE provider_state DROP COLUMN settings_json;
ALTER TABLE provider_state DROP COLUMN rate_limit;
ALTER TABLE provider_state DROP COLUMN priority;
ALTER TABLE provider_state DROP COLUMN enabled;
