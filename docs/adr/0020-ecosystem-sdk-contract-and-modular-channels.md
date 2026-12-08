# 0020. 跨仓 SDK 契约单一真相源、三模与代签搜索鉴权及 BRS 渠道插件化

Status: implemented
Check: `make check-contract && make check-generated` (`bookroom-sdk/cmd/sync-openapi -check`, `BookRoom-Reader` `generate-bookroom-contract.mjs --check`, `go test ./internal/config/... ./internal/httpapi/...`)

在 [ADR 0004](0004-openapi-first-codegen.md)、[ADR 0015](0015-multi-source-search.md) 与 [ADR 0019](0019-modular-metadata-providers.md) 的基础上，消除 `bookroom-sdk`、`BookRoom`（SRV）、`bookroom-search`（BRS）与 `BookRoom-Reader`（CLI）四仓之间因手写副本导致的契约漂移（如 `detailUrl`/`detailPath`、27 个同名 Schema 分叉）、跨服务 JWT 串用漏洞、搜索聚合与排序逻辑多头实现，以及 BRS 内置渠道硬编码耦合问题。

## 决策

### 1. SDK 唯一共享契约与机械同步（`ARCH-004` / `ARCH-005`）

- **唯一共享底座**：在 `github.com/fengyuanluo/bookroom-sdk` 内维护内嵌 OpenAPI 3.0.3 规格 `schema/common.openapi.yaml`（`schema.CommonOpenAPIYAML`），并通过 `protocol/contract_test.go` 与 `protocol/*.go` 结构体/枚举做双向反射锁死。
- **机械同步与零漂移门禁**：通过纯标准库工具 `cmd/sync-openapi` 将共享 Schema（`Book`、`BookAlternate`、`BookPage`、`BookState`、`SubSource`、`Explore*`、`Problem`、`StreamFrame` 等）机械同步写入 `BookRoom` 与 `bookroom-search` 的单文件 `api/openapi.yaml`（保留各仓私有端点与 `BookSource` 等专有 Schema），保留离线内嵌编译能力，并将 `make check-contract` 纳入 `make check` 门禁。
- **客户端自动生成**：`BookRoom-Reader` 通过 `openapi-typescript`（`scripts/generate-bookroom-contract.mjs`）从统一 OpenAPI 规格生成 `src/services/bookroom/contract.gen.ts` 并纳入 `--check` 校验，淘汰手写 `ServerBook` 类型漂移（统一使用 `detailPath` 等规范字段）。

### 2. 三层身份语义与唯一算法单源

- **三层身份解耦**：
  - `Book.hash`（`^[A-Za-z0-9_-]{8,64}$`）：本服务内条目句柄（SRV 为 32 位 `partialMD5`，BRS 与社区源可为 `a_<16hex>` 候选句柄）。
  - `Book.verifiedPartialMd5`（`^[0-9a-f]{32}$`）：跨服务比对本地/馆藏物理文件去重的唯一权威 `hash.PartialMD5` 凭据。
  - `Book.workId`（`^wk_[0-9a-f]{32}$`）与 `protocol.ComputeWorkKey`：库内作品主键由 `workId` 标识；跨源合并键统一由 `bookroom-sdk/protocol.ComputeWorkKey` 计算（CLI 仅对本地未入库文件与非 BookRoom OPDS 源走对齐的本地兜底）。
- **单源打分与客户端实时自动重排**：相关性打分（`matchTier` / `score`）与简繁归一完全收归 `bookroom-sdk/relevance`，SRV/BRS 出网填充权威分值；CLI 删除自研重加权副本，改用纯函数 `streamReducer` 信任服务端 `matchTier`/`score` 执行全程实时自动重排（移除 `pendingRerank` 与滚动冻结条）。

### 3. 方案 A+ 推荐挂载、三模鉴权与独立密钥代签搜索凭证（`SEC-001`）

- **数据面严格解耦**：SRV 仅管理本地馆藏（`/api/v1/sources` 只返回 `id: "library"`）、同步、刮削与 SSRF 守卫透传代理，不在服务端混排外部搜索源。
- **三模鉴权 + 配对代签（`delegated`）**：`bookroom-sdk/provider.SourcePlugin` 与客户端统一支持 `public`（公开免密）、`token`（单一访问口令，降低社区轻量建源成本）、`account`（独立账密登录）与 `delegated`（主库配对代签搜索凭证）。
- **令牌物理隔离**：`BookRoom` 新增 `GET /api/v1/search-sources/recommendations` 与 `POST /api/v1/search-sources/{sourceId}/token`，使用独立环境变量 `BOOKROOM_DELEGATED_SEARCH_SECRET`（启动强制校验 `>= 16` 字节且禁止与 `BOOKROOM_JWT_SECRET`、`BOOKROOM_STORAGE_SECRET` 相同）签发短生命周期 HS256 JWT（`iss="bookroom"`、`aud="bookroom-search"`、`scope="search"`）；BRS 与社区 SDK 插件通过 `provider.VerifyDelegatedSearchToken` 校验，主库普通登录令牌或存储令牌访问 BRS 一律返回 `401`。

### 4. BRS 渠道按 ADR 0019 模式彻底插件化与 `sdkadapter` 一行挂载

- **自注册渠道插件包**：比照 [ADR 0019](0019-modular-metadata-providers.md)，`bookroom-search` 将内建渠道（`zlib`、`uaa`、`discuz`、`telegram` 等）拆分为独立自注册子包（`internal/catalog/channels/*`），由 `channels/all` 空白导入统一装配，清空集中配置硬编码；内置 `sdkadapter.Register` / `WrapPlugin` 支持一行代码将任意社区 `bookroom-sdk/provider.SourcePlugin` 直接挂载为 BRS 内建渠道。
- **诚实熔断与零伪装发现**：缺失必填凭据（如 `uaa`）或触发上游验证墙时，渠道进入带冷却期的暂停熔断状态并在 `/api/v1/sources` 如实暴露 `status`、`disabledReason`、`challengeKind` 与切分后的 `groups`（不做任何 CAPTCHA/PoW 绕过）；无交互式目录浏览能力的纯搜索渠道不出现在 `/api/v1/explore/catalog` 在线发现页。

## 考虑过的方案

- **四仓继续各自维护 `openapi.yaml` / `ServerBook` 副本并靠人工评审对齐**：每次新增枚举或重命名字段（如 `detailPath`）都会出现部分仓库漏改，已被审计实证不可持续。
- **主库 `BookRoom` 直接复用主账号 `BOOKROOM_JWT_SECRET` 签发搜索令牌**：一旦搜索端被攻破或共库密钥泄漏，主书库管理权限将同步沦陷；强制使用独立 `BOOKROOM_DELEGATED_SEARCH_SECRET` 并校验 `iss/aud/scope` 彻底消除跨服务令牌横向移动。
- **在客户端保留本地重打分算法并与服务端并行排序**：同一查询在服务端第 1 页与客户端流式汇总后的排序自相矛盾，且导致慢源到达时名次混乱。

## 后果

- 任何共享线协议字段变更只需修改 `bookroom-sdk/schema/common.openapi.yaml` 并执行同步与 `make generate` / `pnpm generate:api`，CI 自动拦截跨仓漂移。
- 社区开发者只需实现极简 `provider.SourcePlugin`，即可同时作为独立微服务运行（自带三模/代签鉴权与相关性排序）或一行接入 `bookroom-search`。
- 客户端首次登录配置了 `BOOKROOM_PAIR_SEARCH_URL` 与 `BOOKROOM_DELEGATED_SEARCH_SECRET` 的主书库后，即可一键免密挂载推荐的外部搜索服务。
