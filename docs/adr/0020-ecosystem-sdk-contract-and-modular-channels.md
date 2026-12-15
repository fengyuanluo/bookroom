# 0020. 跨仓 SDK 契约单一真相源、三模与代签搜索鉴权及 BRS 渠道插件化

Status: superseded by [ADR 0021](0021-slim-v2-architecture.md)
Check: retired (`410 Gone (Retired per ADR 0021)`; shared cross-repo SDK archived, `internal/arch_test.go` forbids re-introduction; `bookroom-search` modular channels governed by `channels/arch_test.go`)

在 [ADR 0004](0004-openapi-first-codegen.md)、[ADR 0015](0015-multi-source-search.md) 与 [ADR 0019](0019-modular-metadata-providers.md) 的基础上，消除旧共享 SDK、BookRoom（SRV）、`bookroom-search`（BRS）与 `BookRoom-Reader`（CLI）四仓之间因手写副本导致的契约漂移（如 `detailUrl`/`detailPath`、27 个同名 Schema 分叉）、跨服务 JWT 串用漏洞、搜索聚合与排序逻辑多头实现，以及 BRS 内置渠道硬编码耦合问题。上述四仓共享与代签设计已按 ADR 0021 退役。

## 决策（历史记录，已由 ADR 0021 取代）

### 1. SDK 唯一共享契约与机械同步（`ARCH-004` / `ARCH-005`）

- **唯一共享底座**：历史方案曾在零第三方依赖的跨仓共享 SDK 内维护内嵌 OpenAPI 3.0.3 规格 `schema/common.openapi.yaml`，并通过反射锁死协议结构体/枚举。ADR 0021 已归档该 SDK，现行唯一 Server HTTP 契约真相源为本仓 `api/openapi.yaml`。
- **机械同步与零漂移门禁**：旧 `cmd/sync-openapi` 同步流程与对应检查目标已随 SDK 归档移除；现行门禁为 `make generate`、`make check-generated`、`make check-drift` 与 `make check`。
- **客户端自动生成**：`BookRoom-Reader` 通过 `openapi-typescript`（`scripts/generate-bookroom-contract.mjs`）直接从 BookRoom 单份 `api/openapi.yaml` 生成 `src/services/bookroom/contract.gen.ts` 并纳入 `--check` 校验。

### 2. 三层身份语义与唯一算法单源

- **三层身份解耦**：
  - `Book.hash`（`^[A-Za-z0-9_-]{8,64}$`）：本服务内条目句柄（SRV 为 32 位 `partialMD5`，旧 BRS 与社区源可为 `a_<16hex>` 候选句柄）。
  - `Book.verifiedPartialMd5`（`^[0-9a-f]{32}$`）：跨服务比对本地/馆藏物理文件去重的唯一权威 `PartialMD5` 凭据。
  - `Book.workId`（`^wk_[0-9a-f]{32}$`）与 WorkKey：库内作品主键由 `workId` 标识；跨源合并键由现行 `internal/searchrank.ComputeWorkKey` 计算。
- **单源打分与客户端实时自动重排**：相关性打分与简繁归一历史收归旧共享 SDK 的 `relevance`，ADR 0021 后统一收敛至 `internal/searchrank`；BRS 与外部插件已退役。

### 3. 方案 A+ 推荐挂载、三模鉴权与独立密钥代签搜索凭证（`SEC-001`，已退役）

- **数据面严格解耦**：历史方案中 SRV 仅管理本地馆藏（`/api/v1/sources` 只返回 `id: "library"`）、同步、刮削与 SSRF 守卫代理，不在服务端混排外部搜索源。
- **三模鉴权 + 配对代签（`delegated`）**：旧共享 SDK 与客户端曾支持 `public`、`token`、`account` 与 `delegated` 四类外部搜索源鉴权；ADR 0021 已移除服务端推荐挂载与代签搜索凭证路由（请求返回 `410 Gone`），由内置 Legado 3.x 书源引擎取代。
- **令牌物理隔离**：历史方案曾使用独立环境变量签发 `aud="bookroom-search"` 的短生命周期 HS256 搜索 JWT，并要求与登录/存储密钥隔离；该变量与端点已随 ADR 0021 移除。

### 4. BRS 渠道按 ADR 0019 模式彻底插件化与一行挂载

- **自注册渠道插件包**：`bookroom-search` 将内建渠道（`zlib`、`uaa`、`discuz`、`telegram` 等）拆分为独立自注册子包（`internal/catalog/channels/*`），由 `channels/all` 空白导入统一装配，清空集中配置硬编码；该仓已按 ADR 0021 收敛为模块化单向书源转发器，仅保留 7 槽位渠道插件并导出标准 Legado `BookSource` JSON。
- **诚实熔断与零伪装发现**：缺失必填凭据或触发上游验证墙时，渠道进入带冷却期的暂停熔断状态并如实暴露状态字段（不做任何 CAPTCHA/PoW 绕过）。

## 考虑过的方案

- **四仓继续各自维护 `openapi.yaml` / `ServerBook` 副本并靠人工评审对齐**：每次新增枚举或重命名字段都会出现部分仓库漏改，已被审计实证不可持续。
- **主库直接复用主账号密钥签发搜索令牌**：一旦搜索端被攻破或共库密钥泄漏，主库权限将同步沦陷；历史方案因此引入独立密钥与 `iss/aud/scope` 校验，ADR 0021 最终选择彻底移除跨服务搜索代签。
- **在客户端保留本地重打分算法并与服务端并行排序**：同一查询在服务端第 1 页与客户端流式汇总后的排序自相矛盾，且导致慢源到达时名次混乱。

## 后果

- ADR 0021 之后：任何共享线协议字段变更只需修改本仓 `api/openapi.yaml` 并执行 `make generate`，客户端契约通过 `generate-bookroom-contract.mjs --check` 校验零漂移。
- `bookroom-search` 不再内置聚合引擎，仅作为模块化单向 Legado 书源转发器存在；社区插件与代签鉴权全部退役。
- 服务端不再挂载推荐外部搜索源，发现与搜书统一由 `/api/v1/discover/*` 与 Legado 书源承担。
