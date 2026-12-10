# 0021. BookRoom v2 极简架构：全兼容 Legado 书源、独立 Next.js Web 容器与模块化单向书源转发

Status: implemented
Supersedes: [ADR 0010](0010-isolated-remotes.md), [ADR 0015](0015-multi-source-search.md), [ADR 0016](0016-streaming-search-and-tiered-sources.md), [ADR 0017](0017-unified-online-library-explore-protocol.md), [ADR 0020](0020-ecosystem-sdk-contract-and-modular-channels.md)
Amends: [ADR 0002](0002-content-addressed-library.md), [ADR 0009](0009-client-hard-fork.md)
Retains: [ADR 0004](0004-openapi-first-codegen.md), [ADR 0018](0018-multi-format-works.md), [ADR 0019](0019-modular-metadata-providers.md)
Check: `go test -race -count=1 ./...` (`internal/arch_test.go`, `internal/legado/corpus_test.go`, `internal/legadoworker`, `internal/serial`, `internal/packager`) + `bookroom-search` `go test -race ./...` (`arch_test.go`) + `BookRoom-Reader` `pnpm check:api && pnpm exec tsc --noEmit && pnpm build-web && pnpm build-tauri`

## 背景

在 v1 演进过程中，四仓同步协议（`bookroom-sdk`）、服务端反向代理（`internal/proxy`）、客户端多远程隔离（ADR 0010）以及客户端侧多源聚合搜索（ADR 0015/0016/0017）带来显著复杂度与冗余代码：
- 修改共享 Schema 必须同步发版四个仓库；
- `bookroom-search` 内承载了完整的搜索编排、SQLite 会话游标、桥接层和本地 Legado 引擎，与主服务端职责重叠加剧；
- `BookRoom-Reader` 为了隔离多个远程与聚合外部书源，侵入约 30 个上游 Readest 文件，失去平滑同步上游的能力。

## 决策

### 1. 三仓边界清晰化与 `bookroom-sdk` 归档
- **归档 `bookroom-sdk` 与旧 `BookSearch`（`:3007`）**：取消跨仓共享 Go SDK，由 `BookRoom/api/openapi.yaml` 作为唯一的 Server HTTP 契约真相源（保留 ADR 0004 的 `oapi-codegen` 与 `GetSwagger()` 鉴权，客户端 `generate-bookroom-contract.mjs` 仅读取 Server 单份规格）。`internal/arch_test.go` 机械禁止重新引入 `bookroom-sdk` 或 `internal/proxy`。
- **`BookRoom-Search` 纯化为模块化单向书源转发器**：删除编排器、会话游标、打包器、桥接与内置 Legado 引擎，只保留凭据池/配额/签到调度、消费方只读令牌（`consumer_tokens`）与 7 槽位渠道插件架构（`channels/<family>/` + `arch_test.go`）。4 个渠道族（`uaa`、`zlib`、`discuz`[3 站]、`telegram`[2 机器人]）通过 `GET /sources.json?token=<consumer>` 导出 7 条标准 Legado 3.x `BookSource` JSON，任何外部 Legado App 与 `BookRoom-Server` 均可直接订阅。

### 2. `BookRoom-Server` 全兼容三分支 Legado 文本书源与子进程隔离
- **三分支文本书源全兼容**（`LegadoTeam/legado`、`HapeLee/legado-with-MD3`、`Luoyacheng/legado-E`）：仅支持文本章节源（`bookSourceType=0`）与文本文件源（`bookSourceType=3`），明确拒绝 `webView`（返回 RFC 9457 `422 unsupported_browser_capability`）。内置纯 Go ZIP/RAR/7z 解压与 GBK/Big5/UTF-16 自动转码（`internal/packager`），内置 `mainJs`（`search`/`getBookInfo`/`getChapters`/`getContent`/`getContentBatch`/`loginUi`）、5 种上游标准 `ExploreKind` + `FlexChildStyle`、完整 `RuleSub`（`type=0/1/3`、`js`、定时刷新）与 `ReplaceRule`（RE2 快速路径 + 50ms `regexp2` 回退）。
- **独立隔离 `legado-worker` 子进程**：所有不可信规则与 Goja 脚本均在子进程 `bookroom legado-worker` 中执行，主进程通过 stdin/stdout NDJSON 通信并实施 `GOMEMLIMIT` + 50ms `statm` RSS 硬看门狗（`SIGKILL` + 自动重启）+ `oom_score_adj=1000`，确保规则异常或内存攻击不影响主进程 SQLite 与同步服务。
- **SSRF 精确白名单与上游错误透传**：全局保持 `AllowLoopback=false`、`AllowPrivate=false`，仅对标记为受信 `RuleSub` 的书源精确放行 `BOOKROOM_TRUSTED_SOURCE_HOSTS`；并将受信源返回的 `application/problem+json`（如 `session_expired`、`quota_exhausted`）透传至客户端。
- **SSE 全源并发搜书与统一相关性排序**：`GET /api/v1/discover/search` 以 SSE 逐源流式返回，库内搜索与全源搜书共用 `internal/searchrank` 4 桶排序与 CJK 归一。

### 3. 连载 EPUB3 版本化与内容寻址兼容（修订 ADR 0002）
- 保持 ADR 0002 的内容寻址磁盘布局（`library/<hash[:2]>/<hash>/`）与“既有文件字节永不原地修改”原则不变。
- 新增 `goose` 增量迁移 `00013_legado_and_serial_versions.sql`：固化每章正文于 `serial_chapters`，新增 `book_versions(work_id, old_hash, new_hash)` 追踪版本链。
- 章节源选择 **EPUB3 入库**时，采用确定性打包（固定 `dc:identifier`、`chapter-NNNNNN.xhtml` 命名），增量追更仅追加新章、旧章字节恒定，先落盘 `fsync` 新文件再在 SQLite 事务中原子切换并记录旧哈希墓碑，保证 Readest 通过 `meta_hash` 继承进度且既有批注 CFI 锚点不漂移；更新净化规则后旧章默认不回改，显式「全量重抓重排」（`POST /api/v1/works/:workId/rescrape`）须用户确认。
- 章节源选择 **TXT 入库**时严格作为一次性静态快照，不建连载追踪、不显示「检查追更」。

### 4. 客户端极简瘦身与独立 Next.js Web 容器（修订 ADR 0009）
- **删除多远程隔离与客户端搜索聚合**：移除 `services/remote.ts`、`services/search/*`、`searchSourceStore`、多书库切换 UI 等 ~2.6 万行冗余代码，将 20 余个上游文件还原回 Readest `4a2a7b43b` 基线。
- **保留 `/` 为纯粹 Readest 书架，新增 `/discover` 与 `/sources`**：`/discover` 置顶展示 `BookRoom 书库 (library)` 并平铺各 Legado 书源 5 类发现控件、SSE 搜书与入库弹窗；封面经同源代理 `GET /api/v1/discover/cover` 拉取（规避全站 `COEP: require-corp` 拦截）并通过引用计数回收 Blob URL。
- **Web 独立 Next.js `standalone` 容器 + 同域分流**：移除 `BookRoom-Server` 内的 `internal/proxy` 与 `BOOKROOM_WEB_DIR`（旧代理与 `/api/v1/search-sources/*` 路由返回 `410 Gone` + `problem+json` 过渡）。Web 端由独立 `bookroom-client`（`BUILD_STANDALONE=true`）运行，保留上游 `middleware.ts` 的 COOP/COEP 隔离与 6 个第三方跨域代理（默认开关关闭返回 404，开启后通过 `HttpOnly; SameSite=Lax; Path=/api` Cookie 经 `/api/v1/me` 10s 缓存鉴权）。
- **硬安全红线**：Go API **绝不接受 Cookie 鉴权**（仅认 `Authorization: Bearer` / OPDS Basic / KOSync `x-auth-key`），杜绝同源 CSRF。Caddy 在 `br.599520.xyz` 显式路由 `/api/v1/*`、`/api/sync*`、`/api/storage/*`、`/auth/v1/*`、`/kosync/*`、`/opds/*`、`/healthz`、`/openapi.json` 至 Go，仅对精确路径 `/opds` 按 `Sec-Fetch-Dest: document` / `RSC: 1` / `Next-Router-Prefetch` / `_rsc` 分流至 Next.js。
