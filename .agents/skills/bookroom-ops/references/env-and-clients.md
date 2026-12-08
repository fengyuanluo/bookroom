# BookRoom Environment, Reverse Proxy & Client Reference

Verified against `internal/config/config.go`, `cmd/bookroom/main.go`, `internal/httpapi/server.go`, `docs/operations.md`, and `docs/compatibility.md`.

## Runtime Environment Variables (`BOOKROOM_*`)

| Variable | Default | Purpose |
|---|---|---|
| `BOOKROOM_ADDR` | `:8080` | HTTP listen address |
| `BOOKROOM_DATA_DIR` | `./data` | Data root (`bookroom.db`, `jwt.key`, `storage.key`, `library/`, `covers/`, `objects/`, `tmp/`) |
| `BOOKROOM_PUBLIC_URL` | `""` | External base URL for signed URLs & OPDS links |
| `BOOKROOM_TRUSTED_PROXIES` | `""` | Comma-separated proxy IPs/CIDRs trusted for `X-Forwarded-Proto`/`Host` |
| `BOOKROOM_WEB_DIR` | `""` | Static `BookRoom-Reader` `out/` directory served at `/` with COOP/COEP |
| `BOOKROOM_JWT_SECRET` | auto (`DATA_DIR/jwt.key`) | `>=32` chars; rotating invalidates active access tokens |
| `BOOKROOM_STORAGE_SECRET` | auto (`DATA_DIR/storage.key`) | `>=32` chars; must differ from `JWT_SECRET` |
| `BOOKROOM_ACCESS_TTL` / `REFRESH_TTL` | `1h` / `720h` | JWT lifetimes |
| `BOOKROOM_ADMIN_USER` / `ADMIN_PASSWORD` | `""` | First-boot bootstrap admin (ignored once any user exists) |
| `BOOKROOM_CORS_ORIGINS` | `*` | Comma-separated CORS origins |
| `BOOKROOM_MAX_UPLOAD_BYTES` | `2147483648` | Upload byte limit (`2 GiB`; all non-upload requests capped at `32 MiB`) |
| `BOOKROOM_LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` | `debug\|info\|warn\|error`, `text\|json` |
| `BOOKROOM_PROXY_ALLOW_PRIVATE` | `false` | Allows RFC1918/ULA proxy targets; loopback, link-local, & CGNAT `100.64.0.0/10` stay blocked |
| `BOOKROOM_PROXY_ALLOW_INTERNAL_NAMES` | `false` | Allows resolving single-label or `.local`/`.lan`/`.internal` hostnames (`localhost` still blocked) |
| `BOOKROOM_PROXY_TRUSTED_HOSTS` | `""` | Comma-separated `host` or `host:port` bypass (startup rejects loopback/private/CGNAT/`localhost`; default ports `80/443`) |
| `BOOKROOM_IMPORT_HEADER_TIMEOUT` | `120s` | Per-hop response header timeout on `POST /api/v1/books/import` |
| `BOOKROOM_PAIR_SEARCH_URL` | `""` | Paired `bookroom-search` URL advertised in recommendations |
| `BOOKROOM_PAIR_SEARCH_ID` / `NAME` / `AUTH_MODE` / `ENABLED_BY_DEFAULT` | `bookroom-search` / `BookRoom Search` / auto / `true` | Controls paired source descriptor (`public\|token\|account\|delegated`) |
| `BOOKROOM_DELEGATED_SEARCH_SECRET` | `""` | `>=16` chars (distinct from JWT & storage secrets) for `aud="bookroom-search"` JWTs |
| `BOOKROOM_DELEGATED_SEARCH_TTL` | `15m` | Lifetime of delegated search JWTs |
| `BOOKROOM_RECOMMENDED_SEARCH_SOURCES` | `""` | JSON array of additional recommended external search sources |
| `BOOKROOM_SCRAPE_AUTO` / `SCRAPE_INTERVAL` | `true` / `2s` | Background exact-match metadata enrichment worker |

## Docker & Reverse Proxy Templates

### Docker (`Dockerfile`)

```bash
docker run -d --name bookroom -p 8080:8080 \
  -v /srv/bookroom:/data \
  -v /srv/bookroom-web/out:/web:ro \
  -e BOOKROOM_PUBLIC_URL=https://books.example.com \
  -e BOOKROOM_WEB_DIR=/web \
  -e BOOKROOM_ADMIN_USER=admin \
  -e BOOKROOM_ADMIN_PASSWORD='<set-via-secret>' \
  ghcr.io/fengyuanluo/bookroom:sha-<commit7>
```

> Use immutable `sha-<sha7>` tags when tracking `main` pushes (`nightly` tags only build on schedule/dispatch). Built-in housekeeping cleans `tmp/` older than `24h`, prunes expired `refresh_tokens` and `revoked_jtis`, and runs `PRAGMA optimize` hourly.

### Caddy (`flush_interval -1` + Preserving COOP/COEP)

```caddyfile
books.example.com {
  reverse_proxy 127.0.0.1:8080 {
    flush_interval -1
  }
}
```

Ensure upstream/global Caddy headers do NOT strip `Cross-Origin-Opener-Policy` or `Cross-Origin-Embedder-Policy` emitted by `BOOKROOM_WEB_DIR` or reject valid CLI requests based on `User-Agent`. Server request deadlines raise to `30m` for upload, import, file download, and proxy paths (vs `60s` default); set `proxy_read_timeout 1800s;` / `proxy_send_timeout 1800s;` / `proxy_request_buffering off;` on nginx.

## Backups

1. Run `bookroom backup /backup/bookroom-$(date +%F).db` (safe online under WAL via `VACUUM INTO`).
2. Sync `${BOOKROOM_DATA_DIR}/{library,covers,objects,jwt.key,storage.key}` alongside the DB snapshot (`library/<h[:2]>/<h>/<h>.<ext>` files are immutable).
3. Restore with the process stopped: replace `bookroom.db`, delete stale `-wal`/`-shm`, and restore directories.

## Metadata Providers (28 Built-in)

Toggle/tuning variables (`BOOKROOM_<ID>_ENABLED`, `settings` keys, and env-only URL/credential overrides):

- **Require credentials (env-only)**: `BOOKROOM_GOOGLE_BOOKS_KEY`, `BOOKROOM_HARDCOVER_TOKEN`, `BOOKROOM_ISBNDB_KEY`, `BOOKROOM_COMICVINE_KEY`, `BOOKROOM_WEREAD_TOKEN`.
- **Optional credentials (env-only)**: `BOOKROOM_BANGUMI_TOKEN`, `BOOKROOM_OPENALEX_API_KEY`, `BOOKROOM_XIAOSHUOHUB_APP_KEY`, `BOOKROOM_XIAOSHUOHUB_APP_SECRET`.
- **Upstream URL overrides (env-only)**: `BOOKROOM_BANGUMI_URL`, `BOOKROOM_NDL_URL`, `BOOKROOM_OPENBD_URL`, `BOOKROOM_RANOBEDB_URL`, `BOOKROOM_WEREAD_URL`, `BOOKROOM_XIAOSHUOHUB_URL`.
- **Runtime settings (`PATCH /api/v1/metadata/providers/{id}`)**: `applebooks.country` (2-letter lowercase ISO, `BOOKROOM_APPLEBOOKS_COUNTRY`), `wikisource.language` (`BOOKROOM_WIKISOURCE_LANGUAGE`), `contact` (`openlibrary`, `crossref`, `openalex`; `openlibrary` rises from `1` to `3 req/s` when contact is set), plus `enabled`, `priority` (`1..10000`), `rateLimit` (`(0, 50]`).
- **Standard toggles (`false` default unless noted)**: `openlibrary` (`true`), `applebooks` (`true`), `ibdb` (`true`), `xiaoshuohub` (`true`), `weread` (`true`), `bangumi` (`true`), `ranobedb` (`true`), `mangabaka` (`true`), `anilist` (`true`), `openbd` (`true`); off by default: `ndl`, `mangadex`, `mangaupdates`, `jnovelclub`, `crossref`, `openalex`, `dnb`, `libris`, `wikidata`, `wikisource`, `fantlab`, `litres`, and high-risk scrapers `douban` (`0.33 req/s`) / `lubimyczytac`.
- Verify live connectivity cleanly with `POST /api/v1/metadata/providers/{id}/test` and reset cooldowns with `DELETE /api/v1/metadata/providers/{id}/pause`.

## Connected Client Setup

- **BookRoom Reader Web**: Point `BOOKROOM_WEB_DIR` at `apps/readest-app/out/` (built via `pnpm build-web`).
- **BookRoom Reader Desktop/Android**: Set `NEXT_PUBLIC_API_BASE_URL` / server endpoint to `BOOKROOM_PUBLIC_URL`; web CORS proxies send `Authorization: Bearer` plus `X-Upstream-Authorization` (for Hardcover/OPDS) or `x-notion-token`.
- **`readest.koplugin` (KOReader)**: Set `supabase_url` to `<BOOKROOM_PUBLIC_URL>` (any dummy `supabase_anon_key` accepted), `base_url` in `readest-sync-api.json` to `<BOOKROOM_PUBLIC_URL>/api`, and authenticate with username/email + account password (`/auth/v1//token` double-slash quirks supported). Note: integer `409` on file upload means an irreversible integrity conflict—do not retry.
- **Native KOSync (KOReader / CrossPoint)**: Server `<BOOKROOM_PUBLIC_URL>/kosync`; username = BookRoom username; password = minted **device key** (`POST /api/v1/devices`). Use Binary (`partialMD5`) matching; EPUB XPointers mirror automatically with Readest.
- **OPDS 1.2**: Feed `<BOOKROOM_PUBLIC_URL>/opds`; HTTP Basic Auth with username + password or device key (`25` works/page, Range acquisitions, `?v=&w=` covers).
