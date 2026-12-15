---
name: bookroom-ops
description: Deploy, configure, operate, and troubleshoot a BookRoom server and its connected clients (BookRoom Reader Web/Tauri, readest.koplugin, KOReader KOSync, and OPDS 1.2). Activate when managing Docker/binary runtime, BOOKROOM_* environment variables, reverse proxies, backups, memory limits, Legado worker, or 28 metadata providers.
---

# BookRoom Deployment & Operations (Consumer / Operator)

BookRoom runs as a single pure-Go API binary (`CGO_ENABLED=0`, WAL SQLite, zero external services) serving `/api/v1`, Readest/KOSync/OPDS protocols, Legado 3.x discovery/source management, and background metadata scraping. It does **not** serve Web static files after ADR 0021; BookRoom Reader Web runs as a separate Next.js `standalone` container with same-domain reverse-proxy routing.

## Core CLI Subcommands (`cmd/bookroom/main.go`)

```bash
bookroom [serve]                               # Default server (reads BOOKROOM_* env)
bookroom import [-user NAME] [-shelf PATH] DIR # Recursive import; hardlinks same-FS, skips hidden
bookroom user add [-admin] [-email ADDR] NAME  # Reads password from $BOOKROOM_PASSWORD or stdin
bookroom user passwd NAME                      # Updates password & bumps token_version
bookroom user list                             # Prints id, username, admin, createdAt
bookroom backup /path/to/backup.db             # Live WAL snapshot via VACUUM INTO (must not exist)
bookroom version                               # Build version string
bookroom legado-worker                         # Internal isolated worker subprocess (spawned by serve)
```

## Critical Deployment Invariants

1. **Secret isolation (`BOOKROOM_JWT_SECRET`, `BOOKROOM_STORAGE_SECRET`)**:
   - Never reuse secrets between `JWT_SECRET` (login/refresh) and `STORAGE_SECRET` (30m `/api/storage/objects/{token}`). Startup rejects colliding secrets; empty values auto-generate `DATA_DIR/jwt.key` and `DATA_DIR/storage.key`.
2. **Reverse proxy headers & timeouts (`30m` long-op boundary)**:
   - Always configure `BOOKROOM_PUBLIC_URL` (or `BOOKROOM_TRUSTED_PROXIES` + `X-Forwarded-Proto`/`Host`) so signed storage URLs and OPDS links emit the public origin.
   - Long operations (`POST /api/v1/books`, `/api/storage/objects/{token}`, `/api/v1/books/import`, `/api/v1/discover/import`, `GET /api/v1/discover/search`, `POST /api/v1/legado/sources/check`, serial check-update/rescrape, rule-sub refresh, book downloads) extend read/write deadlines to `30m`; other routes default to `60s`. Set nginx `proxy_read_timeout 1800s`, `proxy_send_timeout 1800s`, `proxy_request_buffering off`; Caddy `flush_interval -1` for SSE/NDJSON (discovery search, source check, streamed import). Source check sends a `: keepalive` heartbeat every 12s; client disconnect/write failure cancels work.
   - Web container run (ADR 0021): keep `Cross-Origin-Opener-Policy: same-origin` and `Cross-Origin-Embedder-Policy: require-corp` on the Next.js responses (needed for Readest WASM `SharedArrayBuffer`); route `/api/v1/*`, `/api/sync*`, `/api/storage/*`, `/auth/v1/*`, `/kosync/*`, `/opds/*`, `/healthz`, `/openapi.json` to BookRoom Go.
3. **Legado worker isolation**:
   - `legado-worker` runs untrusted rules/Goja scripts with `BOOKROOM_LEGADO_MEM_LIMIT_MIB` (soft `GOMEMLIMIT`, default 384, clamp 64..4096), `BOOKROOM_LEGADO_HARD_RSS_MIB` (50ms statm RSS SIGKILL watchdog, default 512, clamp 128..8192, > soft limit), and in-flight RPC ceiling `BOOKROOM_LEGADO_MAX_CONCURRENCY` (default 32, clamp 16..64).
   - `BOOKROOM_TRUSTED_SOURCE_HOSTS` is an exact host/host:port allowlist for `is_trusted` sources/subscriptions only; everything else stays under `internal/netutil` SSRF blocking (`AllowLoopback=false`, `AllowPrivate=false`).
4. **Discovery & source-check concurrency**:
   - Discovery search: `BOOKROOM_DISCOVER_SEARCH_CONCURRENCY` (default 16, clamp 1..16), `BOOKROOM_DISCOVER_SEARCH_TIMEOUT` (default 10m), `BOOKROOM_DISCOVER_SEARCH_PER_SOURCE_TIMEOUT` (default 30s), `BOOKROOM_DISCOVER_SEARCH_MAX_SOURCES` (default 0 = no cap).
   - Discover import: `BOOKROOM_DISCOVER_IMPORT_CONCURRENCY` (default 16, clamp 1..64).
   - Source check: `BOOKROOM_LEGADO_CHECK_CONCURRENCY` (default 16, clamp 1..32, coordinated with worker free slots), `BOOKROOM_LEGADO_CHECK_HOST_CONCURRENCY` (default 3, clamp 1..16 per origin host); request modes `deep`/`quick`/`search_only` and per-stage budgets.
5. **Memory & Argon2id concurrency guard (`internal/auth/memlimit.go`)**:
   - If `GOMEMLIMIT` is unset, `open()` sets a 50% cgroup/host RAM soft limit (`>= 128 MiB`). Argon2id hashing concurrency caps at `max(1, min(4, MemLimitMiB()/160))` to prevent OOM under concurrent logins.
6. **Metadata providers (28 built-in) & secret handling**:
   - Credential vars (`*_KEY`, `*_TOKEN`, `*_APP_SECRET`) and upstream URL overrides (`BOOKROOM_*_URL`) are env-only; SQLite rejects secret patches (`400`) and force-enabling unconfigured auth sources (`409`). Probe safely via `POST /api/v1/metadata/providers/{id}/test` without touching live cooldowns.
7. **Retired routes**: old server-side cross-domain proxies and recommended search-source routes return `410 Gone (Retired per ADR 0021)`; do not try to re-enable or route traffic through them.

## Reference Details

See [`./references/env-and-clients.md`](./references/env-and-clients.md) for the complete `BOOKROOM_*` variable catalog, Caddy/nginx/Docker configs, 28-provider matrix, and KOReader / OPDS / BookRoom Reader setup checklists.
