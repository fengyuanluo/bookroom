---
name: bookroom-dev-api-and-db
description: Implement or modify BookRoom HTTP endpoints, OpenAPI specs, domain services, SQLite goose migrations, sqlc queries, and E2E tests. Activate when editing api/openapi.yaml, internal/httpapi, internal/model, or internal/store.
---

# BookRoom API, Domain Model & SQLite Development

Every HTTP contract starts in `api/openapi.yaml` and compiles down through `oapi-codegen` and `sqlc` into strictly decoupled layers guarded by `internal/arch_test.go`.

## Step-by-Step Workflow

1. **Sync or edit the OpenAPI SSoT (`api/openapi.yaml`)**:
   - Make backward-compatible additions only (existing Readest `/api/sync*`, `/api/storage/*`, `/auth/v1/*`, `/kosync/*`, `/opds*` wire formats are frozen to client expectations).
   - If touching shared protocol schemas (`Book`, `BookPage`, `Explore*`, `SearchWarning`, `SubSource*`), edit `../bookroom-sdk/schema/common.openapi.yaml` FIRST, then run `sync-openapi` (`make check-contract` uses `-exclude StreamFrame`).
2. **Update schema & SQL queries (`internal/store/`)**:
   - Add goose migration `internal/store/migrations/000NN_slug.sql` with `-- +goose Up` and `-- +goose Down`. Store timestamps as UTC millisecond integers (`int64`). Never use `INSERT OR REPLACE`.
   - Add queries in `internal/store/queries/*.sql` (`:one` / `:many` / `:exec` / `:execrows`). Never mix `?` and `sqlc.arg(...)` inside one query.
3. **Regenerate code**:
   - Run `make generate` (`go generate ./internal/api` + `sqlc generate`). **Never hand-edit** `internal/api/api.gen.go` or `internal/store/db/*`.
4. **Implement domain logic (`internal/<service>`) & strict boundaries**:
   - Keep `internal/model` **100% free** of `internal/api`, Gin, and `internal/store`.
   - Service methods take `ctx context.Context` (never `*gin.Context`) and return typed `apperr.Error` (HTTP status + stable `/problems/<code>`) — never write HTTP responses inside services.
   - Use `st.Tx` (single-connection `BEGIN IMMEDIATE` write pool) for multi-step mutations, `st.WQ` for single writes, `st.Q` / `st.QueryRead` (256-entry prepared cache) for reads.
5. **Implement thin transport & E2E tests (`internal/httpapi/`)**:
   - Map `internal/model` <-> `internal/api` inside `internal/httpapi/mapper_model.go` using direct struct conversions where fields match (`mapPtr`, `mapPtrEnum`, `cloneSlicePtr`), keeping defensive slice/map copies.
   - Handlers always pass `rc(ctx)` (never Gin context) and `currentUser(ctx)`, returning `fileResponse` (Range/ETag) or `passthrough` for upstream streams.
   - Add E2E tests using `newEnv(t, ...)` + `e.call` + `e.expect` with `httptest` fakes for external services.
6. **Verify**:
   - Run `make check` (`vet`, `gofmt`, `check-contract`, `check-generated`, `go test -race -count=1 ./...`) — includes `internal/arch_test.go`.

## Detailed Patterns

See [`./references/openapi-sqlc-patterns.md`](./references/openapi-sqlc-patterns.md) for codegen configs, `arch_test.go` boundaries, `mapper_model.go` layout alignment rules, and SQLite pool/Tx idioms.
