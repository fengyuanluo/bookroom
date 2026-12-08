-- name: BumpUserTokenVersion :execrows
UPDATE users SET token_version = token_version + 1, updated_at = ? WHERE id = ?;

-- name: SetUserPasswordAndBumpTokenVersion :execrows
UPDATE users SET password_hash = ?, token_version = token_version + 1, updated_at = ? WHERE id = ?;

-- name: InsertRefreshTokenWithJTI :exec
INSERT INTO refresh_tokens (token_hash, user_id, expires_at, created_at, access_jti, access_expires_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: TakeRefreshTokenForLogout :one
DELETE FROM refresh_tokens WHERE token_hash = ? RETURNING user_id, expires_at, access_jti, access_expires_at;
