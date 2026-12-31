# AGENTS.md — BookRoom

Go + Gin + SQLite 纯 API 书库服务端，兼容 Readest、KOSync 与 OPDS 1.2，内置 Legado 3.x 引擎。先读 `docs/architecture.md`、`docs/adr/0021-slim-v2-architecture.md` 与 `GLOSSARY.md`。
> 全局规则、保密边界与派代理规则见全局 `AGENTS.md`，此处不重复。

## 核心结构
- `internal/{httpapi,library,readest,kosync,scrape,legado}`。
- **生成物（禁手改）**：`internal/api/api.gen.go` 与 `internal/store/db/*`；改 `api/openapi.yaml`（只向后兼容新增）或 SQL 后跑 `make generate`。

## 本仓硬规矩
1. **分层与协议（`internal/arch_test.go`）**：handler 仅传 `rc(ctx)`（`ginCtx(` 限 `internal/httpapi`）；服务返 `apperr`；`internal/model` 零 Gin/API 依赖；`internal/scrape/providers/*` 禁引 store/httpapi/legado/library。Readest（`internal/readest/merge.go` 对齐 `v0.12.26`）/KOSync/OPDS 线格式不可破。
2. **安全与隔离**：不可信 Legado 规则只在 `legado-worker` 子进程跑，受信源由 `BOOKROOM_TRUSTED_SOURCE_HOSTS` 放行；外联经 `internal/netutil` 防 SSRF；同 `partialMD5` 冲突返 `409`；封面默认 `Cache-Control: private`；28 源密钥仅用环境变量（禁入库）。
3. **性能与规范**：`listRelevance` 只传 `works.title`（禁传 `works.norm_title`），改查询须过 `TestListRelevanceAllocationBudget` 与 `make bench`。新决策写 `docs/adr/`，术语同步 `GLOSSARY.md`。

## 三档验证命令
- **第 1 档（本机，`<10` 秒）**：`make test-fast`（定向：`PKG=./internal/library RUN=TestX`）；日常禁 `-race`。
- **第 2 档（提交前，`<60` 秒）**：`make check`（`lint` + `check-drift` + `check-generated` + `test-fast`）。
- **第 3 档（热沙盒，改并发或发版前）**：`sandboxctl run --sync . -- "make test-full"`（单次 `-race` + 静态构建）。

## 仓库内置技能（`.agents/skills/`）
| 技能 | 何时打开 |
|---|---|
| `bookroom-library` / `bookroom-ops` | REST API、CLI 运维、环境变量、28 源与客户端接入 |
| `bookroom-dev-api-and-db` | OpenAPI、`make generate`、`arch_test`、goose/sqlc |
| `bookroom-dev-sync-and-perf` | Readest/KOSync、认证、`listRelevance` 性能、刮削/Legado 隔离 |
| `bookroom-ecosystem-release` | 契约发布、金向量与外部客户端契约零漂移检查 |
