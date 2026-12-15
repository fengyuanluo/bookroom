---
name: bookroom-dev-api-and-db
description: Implement or modify BookRoom HTTP endpoints, OpenAPI specs, domain services, SQLite goose migrations, sqlc queries, and E2E tests. Activate when editing api/openapi.yaml, internal/httpapi, internal/model, or internal/store.
---

# BookRoom API, Domain Model & SQLite Development

Every HTTP contract starts in `api/openapi.yaml` (the single source of truth after ADR 0021) and compiles down through `oapi-codegen` and `sqlc` into strictly decoupled layers guarded by `internal/arch_test.go`.

## Step-by-Step Workflow

1. **Edit the single OpenAPI SSoT (`api/openapi.yaml`)**:
   - Make backward-compatible additions only (existing Readest `/api/sync*`, `/api/storage/*`, `/auth/v1/*`, `/kosync/*`, `/opds*` wire formats are frozen to client expectations).
   - The former cross-repo shared Go SDK is archived per ADR 0021; do not sync schemas with another Go repository. Modify `api/openapi.yaml` directly in this repo and verify the external Reader contract separately with `generate-bookroom-contract.mjs --check` when relevant.
2. **Update schema & SQL queries (`internal/store/`)**:
   - Add goose migration `internal/store/migrations/000NN_slug.sql` (or a Go migration like `cleanup_unsupported_legado_sources.go`) with proper Up/Down. Store timestamps as UTC millisecond integers (`int64`). Never use `INSERT OR REPLACE`.
   - Add queries in `internal/store/queries/*.sql` (`:one` / `:many` / `:exec` / `:execrows`). Never mix `?` and `sqlc.arg(...)` inside one query.
3. **Regenerate code**:
   - Run `make generate` (`go generate ./internal/api` + `sqlc generate`). **Never hand-edit** `internal/api/api.gen.go` or `internal/store/db/*`.
   - `make check-generated` is a read-only drift check; it backs up generated files, regenerates, diffs, and restores.
4. **Implement domain logic (`internal/<service>`) & strict boundaries**:
   - Keep `internal/model` **100% free** of `internal/api`, Gin, and `internal/store`.
   - Service methods take `ctx context.Context` (never `*gin.Context`) and return typed `apperr.Error` (HTTP status + stable `/problems/<code>`) — never write HTTP responses inside services.
   - Respect the strict service DAG enforced by `internal/arch_test.go`: no reverse imports between sibling services or into `internal/httpapi`; providers under `internal/scrape/providers/*` must not import `internal/store`, `internal/httpapi`, `internal/legado`, or `internal/library`.
   - Use `st.Tx` (single-connection `BEGIN IMMEDIATE` write pool) for multi-step mutations, `st.WQ` for single writes, `st.Q` / `st.QueryRead` (256-entry prepared cache) for reads.
5. **Implement thin transport & E2E tests (`internal/httpapi/`)**:
   - Map `internal/model` <-> `internal/api` inside `internal/httpapi/mapper_model.go` using direct struct conversions where fields match (`mapPtr`, `mapPtrEnum`, `cloneSlicePtr`), keeping defensive slice/map copies.
   - Handlers always pass `rc(ctx)` (never Gin context) and `currentUser(ctx)`, returning `fileResponse` (Range/ETag) or `passthrough` for upstream streams. The `ginCtx(` helper is allowed only inside `internal/httpapi`.
   - Add E2E tests using `newEnv(t, ...)` + `e.call` + `e.expect` with `httptest` fakes for external services.
   - Retired routes and the archived proxy package must stay gone; old proxy/delegated search routes return `410 Gone (Retired per ADR 0021)`.
6. **Verify**:
   - Run `make check` (`vet`, `gofmt`, `check-drift`, read-only `check-generated`, `go test -race -count=1 ./...`) — includes `internal/arch_test.go`.

## Detailed Patterns

See [`./references/openapi-sqlc-patterns.md`](./references/openapi-sqlc-patterns.md) for codegen configs, `arch_test.go` boundaries, `mapper_model.go` layout alignment rules, and SQLite pool/Tx idioms.
