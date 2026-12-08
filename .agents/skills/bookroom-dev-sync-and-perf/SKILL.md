---
name: bookroom-dev-sync-and-perf
description: Maintain BookRoom Readest/KOSync sync invariants, auth session security, 20k-book relevance search performance, scrape provider BaseProvider/netutil plugins, and pure fuzz targets. Activate when touching internal/readest, internal/kosync, internal/auth, internal/library search/grouping/thumbs, internal/proxy, or internal/scrape.
---

# BookRoom Sync, Security, Search Performance & Scrape Invariants

Changes in `readest`, `kosync`, `auth`, `library`, `proxy`, or `scrape` affect cross-client wire compatibility and O(N) scalability. Follow these hard invariants before editing.

## 1. Readest & KOSync Compatibility Invariants

- **Strict Upstream Parity (`v0.12.26`)**: Keep `internal/readest/merge.go` 1:1 with Readest `pages/api/sync.ts` (`#7664`, `#8023`, `#8095`). Do NOT fork `mergeReplicaRows` or `mergeVocab` unilaterally to fix upstream CRDT defects (`TestPropertyMergeVocabSemilatticeLaws` & `TestPropertyMergeReplicaRowsConfluence` in `crdt_property_test.go` stay skipped per `INV-1.5(a)`/`INV-1.6`; keep `mergeBookAt` `INV-1.1`/`1.2` property tests green).
- **Clock Skew Clamping (`INV-1.2`)**: All incoming `/api/sync` timestamps pass through `clampFutureMs` / `clampOptionalFutureMs` (`now + 60_000ms` via `float64` comparison before `int64` cast in `internal/readest/convert.go:47`).
- **Work-Scoped Shelf/Status Sync (`SyncWorkStateTx`)**: On `/api/sync` push, deduplicate touched `work_id`s and call `SyncWorkStateTx` so shelf & readingStatus stay synchronized across live `books` rows in the same work while keeping `progress`/notes/stats per file.
- **KOSync Anti-Regression (`INV-1.7 Part A`, `internal/kosync/kosync.go:149,187`)**: Mirror XPointers with `math.Max(1, math.Round(pct*total))` and guard backward rewinds cleanly so short books (`total < 50`) never lock out same-device small forward advances or deliberate backward page flips.

## 2. Auth, Storage & Network Security Invariants

- **Session Revocation (`INV-3.2`, `internal/auth/auth.go`)**: `Login` MUST re-check user existence and `token_version` inside the write transaction before issuing tokens. `LogoutSession` / `RevokeAccessToken` persist JTIs into `revoked_jtis` (migration `00011`); `RevokeAll` / `SetPassword` bump `users.token_version`.
- **Argon2id & `GOMEMLIMIT`**: Leave `auth.ConfigureMemoryLimit(0.5, ...)` and `argon2Sem` (`max(1, min(4, memLimitMiB/160))`) intact (`memlimit.go`).
- **SSRF & Redirect Safety (`bookroom-sdk/netutil`)**: Both `internal/proxy/proxy.go` (`doWithRedirects`, `dialGuard`, `trustGuard`) and `internal/scrape/client.go` delegate to `bookroom-sdk/netutil`. Preserve CGNAT (`100.64.0.0/10`) / loopback / link-local blocking and cross-origin header stripping (`X-Goog-Api-Key`, `Authorization`, `Referer`, `Cookie`).

## 3. Search Performance & Relevance Invariants

- **3-Step `listRelevance` (`internal/library/explore.go:263`)**:
  1. Single slim 9-col probe scan `ORDER BY w.created_at DESC, w.id DESC LIMIT 2001` (skips `user_work_states` JOIN when user shelf/status filters are empty; `works_norm_title` / `works_norm_author` via migration `00012`).
  2. When `> 2000` hits, run split `UNION ALL` indexed arms with unary `+w.created_at DESC, +w.id DESC` (preventing planner index mis-selection) + backfill from `probeRows[:2000]`, scoring via `Service.scorer.PrepareQuery` / `ScorePrepared` + `Store.QueryRead`.
  3. Slice the winning page (`<= 50`) and bulk-hydrate `works` + `files[]` + `user_work_states`.
- **NEVER feed `works.norm_title` into `bookroom-sdk/relevance`**: Pass raw `works.title` (`relevanceCandFromFields(r.title, ...)` at `explore.go:381`). `norm_title` strips punctuation/bracket signals needed by `relevance` buckets!
- **Allocation Gate**: Every change touching `library/explore.go`, `query.go`, or `sdk/relevance` MUST pass `TestListRelevanceAllocationBudget` (`<= 33,000` allocs/op, `<= 3.1 MB`/op on `2,200` works) AND `make bench` (20k works).

## 4. Metadata Providers (`scrape.BaseProvider`) & Fuzzers

- **Adding/Updating Providers**: Embed `scrape.BaseProvider` (`internal/scrape/base.go`), call `scrape.NewBase` + `RegisterSimple` or `RegisterConfigured`, preserve `EnvLookupFunc(cfg)` legacy fallback (`registry.go:114`), expose `Base` (or `Endpoint` + `SetBaseURL`) + `c *scrape.HTTPClient` + `<pkg>.New(...)` shims for tests, never import `internal/library` (`arch_test.go`).
- **Fuzz Regression (`5` pure targets)**: Smoke-run all 5 fuzzers (`FuzzValidateAndParseEPUB`, `FuzzValidateAndParseCBZ`, `FuzzValidateAndParseCBR`, `FuzzSafeObjectKeyName`, `FuzzKosyncPureParsers`) after parser or path changes.

## Reference Checklist

See [`./references/invariants-and-benchmarks.md`](./references/invariants-and-benchmarks.md) for exact command flags, allocation limits, `BaseProvider` scaffold, and fuzz target commands.
