-- name: ListProviderStates :many
SELECT * FROM provider_state ORDER BY provider ASC;

-- name: GetProviderState :one
SELECT * FROM provider_state WHERE provider = ?;

-- name: SetProviderPausedUntil :exec
INSERT INTO provider_state (provider, paused_until, updated_at) VALUES (?, ?, ?)
ON CONFLICT (provider) DO UPDATE SET
  paused_until = excluded.paused_until,
  updated_at = excluded.updated_at;

-- name: UpsertProviderConfig :exec
INSERT INTO provider_state (provider, enabled, priority, rate_limit, settings_json, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (provider) DO UPDATE SET
  enabled = excluded.enabled,
  priority = excluded.priority,
  rate_limit = excluded.rate_limit,
  settings_json = excluded.settings_json,
  updated_at = excluded.updated_at;

-- name: ClearProviderPause :exec
UPDATE provider_state SET paused_until = 0, last_error = '', updated_at = ? WHERE provider = ?;

-- name: SetProviderLastError :exec
INSERT INTO provider_state (provider, last_error, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (provider) DO UPDATE SET
  last_error = excluded.last_error,
  updated_at = excluded.updated_at;

-- name: UpdateProviderPriority :exec
INSERT INTO provider_state (provider, priority, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (provider) DO UPDATE SET
  priority = excluded.priority,
  updated_at = excluded.updated_at;
