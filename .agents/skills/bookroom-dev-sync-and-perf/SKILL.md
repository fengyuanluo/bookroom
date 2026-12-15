---
name: bookroom-dev-sync-and-perf
description: Maintain BookRoom Readest/KOSync sync invariants, auth session security, 20k-book relevance search performance, scrape provider BaseProvider/netutil plugins, Legado worker isolation, and pure fuzz targets. Activate when touching internal/readest, internal/kosync, internal/auth, internal/library search/grouping/thumbs, internal/legado, internal/legadoworker, internal/netutil, internal/searchrank, or internal/scrape.
---

# BookRoom Sync, Security, Search Performance & Scrape Invariants

Changes in `readest`, `kosync`, `auth`, `library`, `scrape`, `legado`, `legadoworker`, `netutil`, or `searchrank` affect cross-client wire compatibility, sandbox safety, and O(N) scalability. Follow these hard invariants before editing.

## 1. Readest & KOSync Compatibility Invariants

- **Strict Upstream Parity (`v0.12.26`)**: Keep `internal/readest/merge.go` 1:1 with Readest `pages/api/sync.ts` (`#7664`, `#8023`, `#8095`). Do NOT fork `mergeReplicaRows` or `mergeVocab` unilaterally to fix upstream CRDT defects (`TestPropertyMergeVocabSemilatticeLaws` & `TestPropertyMergeReplicaRowsConfluence` in `crdt_property_test.go` stay skipped per `INV-1.5(a)`/`INV-1.6`; keep `mergeBookAt` `INV-1.1`/`1.2` property tests green).
- **Clock Skew Clamping (`INV-1.2`)**: All incoming `/api/sync` timestamps pass through `clampFutureMs` / `clampOptionalFutureMs` (`now + 60_000ms` via `float64` comparison before `int64` cast in `internal/readest/convert.go`).
- **Work-Scoped Shelf/Status Sync (`SyncWorkStateTx`)**: On `/api/sync` push, deduplicate touched `work_id`s and call `SyncWorkStateTx` so shelf & readingStatus stay synchronized across live `books` rows in the same work while keeping `progress`/notes/stats per file.
- **KOSync Anti-Regression (`INV-1.7 Part A`, `internal/kosync/kosync.go`)**: Mirror XPointers with `math.Max(1, math.Round(pct*total))` and guard backward rewinds cleanly so short books (`total < 50`) never lock out same-device small forward advances or deliberate backward page flips. Stale `kosync_links` rows must be deleted before re-saving a fresh link.

## 2. Auth, Storage & Network Security Invariants

- **Session Revocation (`INV-3.2`, `internal/auth/auth.go`)**: `Login` MUST re-check user existence and `token_version` inside the write transaction before issuing tokens. `LogoutSession` / `RevokeAccessToken` persist JTIs into `revoked_jtis` (migration `00011`); `RevokeAll` / `SetPassword` bump `users.token_version`. If the JTI revocation cache is saturated and the DB lookup fails, fail closed.
- **Argon2id & `GOMEMLIMIT`**: Leave `auth.ConfigureMemoryLimit(0.5, ...)` and `argon2Sem` (`max(1, min(4, memLimitMiB/160))`) intact (`memlimit.go`).
- **SSRF & Redirect Safety (`internal/netutil`)**: `internal/scrape/client.go`, `internal/legado/fetcher`, the import fetcher, and Legado cover fetch all rely on `internal/netutil` policy/redirect helpers. Preserve CGNAT (`100.64.0.0/10`) / loopback / link-local blocking, 5-hop redirect cap, refusal of credentialed `https -> http` downgrades, and cross-origin stripping (`X-Goog-Api-Key`, `Authorization`, `Referer`, `Cookie`, `X-Upstream-Authorization`). Only `BOOKROOM_TRUSTED_SOURCE_HOSTS` may whitelist internal targets for trusted sources.
- **Legado isolation (ADR 0021/0022)**: Untrusted rules/scripts run only in the `legado-worker` child process (`GOMEMLIMIT`, 50ms `/proc/<pid>/statm` RSS SIGKILL watchdog, `oom_score_adj=1000`). `internal/legado` must not import `httpapi`/`library`/`serial`/`readest`; WebView-dependent sources are rejected (`422 unsupported_browser_capability`). Old server-side proxy routes return `410 Gone` and must not be resurrected.

## 3. Search Performance & Relevance Invariants

- **3-Step `listRelevance` (`internal/library/explore.go`)**:
  1. Single slim 9-col probe scan `ORDER BY w.created_at DESC, w.id DESC LIMIT 2001` (skips `user_work_states` JOIN when user shelf/status filters are empty; `works_norm_title` / `works_norm_author` via migration `00012`).
  2. When `> 2000` hits, run split `UNION ALL` indexed arms with unary `+w.created_at DESC, +w.id DESC` (preventing planner index mis-selection) + backfill from `probeRows[:2000]`, scoring via `internal/searchrank` `PrepareQuery` / `ScorePrepared` + `Store.QueryRead`.
  3. Slice the winning page (`<= 50`) and bulk-hydrate `works` + `files[]` + `user_work_states`.
- **NEVER feed `works.norm_title` into `internal/searchrank`**: Pass raw `works.title` (`relevanceCandFromFields(r.title, ...)`). `norm_title` strips punctuation/bracket signals needed by `searchrank` buckets (4 = exact title/author/ISBN, 3 = prefix/tag, 2 = contains, 1 = other).
- **Allocation Gate**: Every change touching `library/explore.go`, `query.go`, or `internal/searchrank` MUST pass `TestListRelevanceAllocationBudget` (`<= 33,000` allocs/op, `<= 3.1 MB`/op on `2,200` works) AND `make bench` (20k works).
- **Discovery search**: `GET /api/v1/discover/search` uses `internal/searchrank.MergeAndRank` for both library and Legado deltas; keep per-source delta events bounded and never accumulate O(n²) slices.

## 4. Metadata Providers (`scrape.BaseProvider`) & Fuzzers

- **Adding/Updating Providers**: Embed `scrape.BaseProvider` (`internal/scrape/base.go`), call `scrape.NewBase` + `RegisterSimple` or `RegisterConfigured`, preserve `EnvLookupFunc(cfg)` legacy fallback (`registry.go`), expose `Base` (or `Endpoint` + `SetBaseURL`) + `c *scrape.HTTPClient` + `<pkg>.New(...)` shims for tests, and never import `internal/library`, `internal/store`, `internal/httpapi`, or `internal/legado` (`arch_test.go`). Scrape metadata search runs at `searchConcurrency = 8` with per-provider 8s / total 15s budgets and priority rank weight capped at 4 points.
- **Fuzz Regression (`5` pure targets)**: Smoke-run all 5 fuzzers (`FuzzValidateAndParseEPUB`, `FuzzValidateAndParseCBZ`, `FuzzValidateAndParseCBR`, `FuzzSafeObjectKeyName`, `FuzzKosyncPureParsers`) after parser or path changes.

## Reference Checklist

See [`./references/invariants-and-benchmarks.md`](./references/invariants-and-benchmarks.md) for exact command flags, allocation limits, `BaseProvider` scaffold, and fuzz target commands.
