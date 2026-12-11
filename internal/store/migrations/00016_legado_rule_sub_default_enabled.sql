-- +goose Up
ALTER TABLE legado_rule_subs ADD COLUMN default_enabled INTEGER NOT NULL DEFAULT 1;

-- +goose Down
ALTER TABLE legado_rule_subs DROP COLUMN default_enabled;
