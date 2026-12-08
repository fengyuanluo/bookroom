# 多源搜索与外部源入库协议（方案 A+ 数据面解耦）

Status: implemented
Check: `go test ./internal/proxy/... ./internal/httpapi/...` (`POST /api/v1/books/import`, `POST /api/search-source/proxy`, `GET /api/v1/search-sources/recommendations`, `POST /api/v1/search-sources/{sourceId}/token`)

> **架构收敛说明（方案 A+，`ARCH-013/014`）**：最初的“方案 B”已演进定型为**方案 A+（数据面严格解耦 + 控制面推荐挂载）**，详见 [ADR 0020](0020-ecosystem-sdk-contract-and-modular-channels.md)。`BookRoom`（SRV）只负责本地馆藏、同步、刮削与安全透传代理/代拉入库，**绝不在服务端聚合或混排外部搜索源结果**；所有多源并发搜索与跨源排序均在客户端及独立外部搜索端（`bookroom-search` 或社区 `bookroom-sdk/provider` 服务）完成。同时主库可通过 `/api/v1/search-sources/recommendations` 与 `/{sourceId}/token` 下发推荐外部搜索源并代签专用搜索凭证。

支持用户手动添加或由主库推荐挂载多个兼容 BookRoom API 的外部搜索源（他人 BookRoom、免登录公开库或第三方聚合搜索端），在客户端并发搜索、详情页换源，并通过主 BookRoom 服务端流式代拉入库或自动降级中转。

## 决策

### 1. 协议统一与方案 B 极简扩展

- 外部搜索源直接复用 BookRoom 原生协议族（`/api/v1/auth/login`、`/api/v1/auth/refresh`、`/api/v1/books`、`/api/v1/books/{hash}`、`/api/v1/books/{hash}/cover`、`/api/v1/books/{hash}/file`），公开源允许不带凭据匿名访问。
- **方案 B 扩展**：标准 BookRoom 的搜索层只呈现顶层源，不在搜索页展开聚合端内部细分源；聚合搜索端可在 `Book` 上可选附带 `source` 与 `alternates` 字段，并可选实现 `GET /api/v1/books/{id}/sources` 供详情页按需换源。`Book` 的新字段不进入 OpenAPI `required` 列表，标准 BookRoom 不强制注册 `/sources` 路由（返回 `404` 由客户端静默忽略），保证 100% 向后兼容。
- 跨设备同步源配置通过 Readest `ReplicaKind` 新增 `search_source` 完成（仅同步源配置及加密后的长期账密，严禁同步单次轮换的 `accessToken`/`refreshToken`）。

### 2. 主服务端代拉入库与自动降级策略

- **主路径（`POST /api/v1/books/import`）**：主 BookRoom 服务端在 `singleflight` 去重下经 `code.dny.dev/ssrf` 拨号守卫流式拉取外部文件并计算权威 `partialMD5` 入库。移动/Web 端加入书架无需经历客户端中转流量，且外部源永不接触主库凭据。
- **自动降级**：仅当 `POST /api/v1/books/import` 返回 `404`（旧服务端）、`422 /problems/ssrf-blocked`（内网或局域网受限源）、`502 /problems/upstream`、`504 /problems/upstream-timeout` 或网络不可达，以及当前远程非 BookRoom 时，客户端自动降级为客户端下载文件并实算 `partialMD5` 后上传或导入当前远程。`400`/`409`/`413`/`415` 直接向用户报错，不触发降级。
- **按需物化与墓碑复活**：遵循 ADR 0014，`import` 入库后通过 `library.Service.EnsureUserBook`（持有哈希分片锁）为当前用户物化 `books` 行；即使未指定 `shelf`（`materialize: true`），也会物化同步行以便 Readest 同步。若该书此前被用户删除（存在 `deleted_at` 墓碑），则以严格递增时钟 `max(now, UpdatedAt+1, DeletedAt+1)` 复活并刷新书库元数据与封面；`CBR` 仍按 ADR 0012 跳过个人状态物化。

### 3. 外部源元数据与封面同步

- 外部搜索源（尤其是 TXT 等无内嵌元数据的格式）携带的结构化元数据（书名、作者、简介、标签、系列、ISBN、`workType`、`webnovel`）与封面在入库时不能被文件名启发式解析覆盖：
  - **新入库（`created == true`）**：优先写入搜索端提供的非空元数据字段，缺失字段由文件内嵌 `Parse()` 补齐；封面优先采用文件内嵌封面，无内嵌封面时直接落盘外部提供的封面（`import` 经 SSRF 守卫拉取 `coverUrl`，`POST /api/v1/books` 通过可选 `metadata`/`cover` 表单字段接收）。
  - **主库已存在同 `partialMD5`（`created == false`）**：保护主库已有和已锁定字段，仅对当前为空且未锁定的字段执行 `applyFill` 补空。
- 由此同时满足 ADR 0006（已有非空字段不被后续自动刮削覆盖）与客户端降级上传的元数据无损传递。

### 4. Web 跨域代理与安全边界

- 新增 `POST /api/search-source/proxy` 为 Readest Web 端提供严格路径白名单的跨域转发，全程走 `internal/proxy` SSRF 拨号守卫（`trustedHosts` 兼容可选 `host:port`），最多跟随 5 跳重定向并在跨域跳转时剥离 `Authorization`、`X-Upstream-Authorization`、`Cookie` 与自定义头，禁止携带凭据的 `https -> http` 降级。
- 与 `/api/opds/proxy` 把上游 `401` 改写为 `403` 不同，`POST /api/search-source/proxy` 原样透传上游 `401` 并附加 `X-Proxy-Upstream-Status` 响应头（同时剥离 `Set-Cookie` 与 `WWW-Authenticate`），使客户端能严格区分主账号 JWT 失效与外部源凭据失效。
- `import` 与 `proxy` 均强制 `MaxUpload` 字节上限与按段读空闲超时（防范慢速攻击同时不误杀大书下载），并在日志与错误详情中剥离 URL Query/Userinfo。

## 考虑过的方案

- **仅在客户端下载后调用 `POST /api/v1/books` 上传**：在 Web 与移动端上会造成双倍文件流量，大文件易受内存与超时限制。
- **在标准 BookRoom 上强制新增多源聚合与 `/sources` 逻辑**：标准自托管书库无需承担外部聚合语义，将扩展保持为可选字段和可选端点最为轻量。
- **代理把外部源 `401` 统一改写为 `403`**：客户端无法判断是需要刷新外部源会话还是无权限访问，透传 `401` + `X-Proxy-Upstream-Status` 语义最明确。

## 后果

- 任何标准 BookRoom 实例无需任何配置即可作为他人的外部搜索源；社区或闭源搜索端只需实现最小兼容子集即可接入生态。
- 外部源返回的文件必须通过基础格式与容器校验（拒绝 HTML 伪装、校验 EPUB ZIP/`META-INF/container.xml`、PDF `%PDF-` 魔数及 ZIP 条目上限），保证共享书库文件完整性。
- 需要保持 `Book`、`ImportBookRequest`、`SearchSourceProxyRequest` 与 `ReplicaKind` 在 `api/openapi.yaml` 中的向后兼容演化。
