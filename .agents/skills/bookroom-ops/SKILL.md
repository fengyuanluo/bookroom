---
name: bookroom-ops
description: Deploy, configure, operate, and troubleshoot a BookRoom server and its connected clients (BookRoom Reader Web/Tauri, readest.koplugin, KOReader KOSync, and OPDS 1.2). Activate when managing Docker/binary runtime, BOOKROOM_* environment variables, reverse proxies, backups, memory limits, or 28 metadata providers.
---

# BookRoom Deployment & Operations (Consumer / Operator)

BookRoom runs as a single pure-Go binary (`CGO_ENABLED=0`, WAL SQLite, zero external services) serving the API, Readest/KOSync/OPDS protocols, background metadata scraper, and optional static `BOOKROOM_WEB_DIR`.

## Core CLI Subcommands (`cmd/bookroom/main.go`)

```bash
bookroom [serve]                               # Default server (reads BOOKROOM_* env)
bookroom import [-user NAME] [-shelf PATH] DIR # Recursive import; hardlinks same-FS, skips hidden
bookroom user add [-admin] [-email ADDR] NAME  # Reads password from $BOOKROOM_PASSWORD or stdin
bookroom user passwd NAME                      # Updates password & bumps token_version
bookroom user list                             # Prints id, username, admin, createdAt
bookroom backup /path/to/backup.db             # Live WAL snapshot via VACUUM INTO (must not exist)
bookroom version                               # Build version string
```

## Critical Deployment Invariants

1. **Three-way secret isolation (`BOOKROOM_JWT_SECRET`, `STORAGE_SECRET`, `DELEGATED_SEARCH_SECRET`)**:
   - Never reuse secrets across `JWT_SECRET` (login/refresh), `STORAGE_SECRET` (30m `/api/storage/objects/{token}`), and `DELEGATED_SEARCH_SECRET` (HS256 `iss="bookroom"`, `aud="bookroom-search"`, `scope="search"`). Startup rejects colliding secrets.
2. **Reverse proxy headers & timeouts (`30m` long-op boundary)**:
   - Always configure `BOOKROOM_PUBLIC_URL` (or `BOOKROOM_TRUSTED_PROXIES` + `X-Forwarded-Proto`/`Host`) so signed storage URLs and OPDS links emit the public origin.
   - When serving `BOOKROOM_WEB_DIR`, NEVER strip `Cross-Origin-Opener-Policy: same-origin` or `Cross-Origin-Embedder-Policy: require-corp` (required for Readest Turso/SQLite WASM `SharedArrayBuffer` workers).
   - Proxy NDJSON search streams cleanly with **Caddy `flush_interval -1`** (or nginx `proxy_buffering off`), and allow `30m` (`1800s`) for long uploads, imports, proxies, and book downloads (`internal/httpapi/server.go:310`; Range resumes beyond 30m).
3. **Static web cache headers (`BOOKROOM_WEB_DIR`)**:
   - Non-HTML files under `/_next/static/*` serve `Cache-Control: public, max-age=31536000, immutable`; HTML entries, `sw.js`, and `manifest.json` serve `no-cache`.
4. **Memory & Argon2id concurrency guard (`internal/auth/memlimit.go`)**:
   - If `GOMEMLIMIT` is unset, `open()` sets a 50% cgroup/host RAM soft limit (`>= 128 MiB`). Argon2id hashing concurrency caps at `max(1, min(4, MemLimitMiB()/160))` to prevent OOM under concurrent logins.
5. **Metadata providers (28 built-in) & secret handling**:
   - Credential vars (`*_KEY`, `*_TOKEN`, `*_APP_SECRET`) and upstream URL overrides (`BOOKROOM_*_URL`) are env-only; SQLite rejects secret patches (`400`) and force-enabling unconfigured auth sources (`409`). Probe safely via `POST /api/v1/metadata/providers/{id}/test` without touching live cooldowns.

## Reference Details

See [`./references/env-and-clients.md`](./references/env-and-clients.md) for the complete `BOOKROOM_*` variable catalog, Caddy/nginx/Docker configs, 28-provider matrix, and KOReader / OPDS / BookRoom Reader setup checklists.
