# BookRoom 外部搜索源开放协议规范（已退役）

> **状态：`410 Gone (Retired per ADR 0021)`**。本文档描述的 v1 外部搜索源接入、外源聚合搜索、NDJSON 流式代理与 Explore 透传协议已随 ADR 0015–0017 一并退役。旧服务端路由 `/api/search-source/proxy`、`/api/v1/search-sources/recommendations`、`/api/v1/search-sources/{sourceId}/token` 以及 `/api/opds/proxy`、`/api/kosync` 等跨域代理现统一返回 RFC 9457 `application/problem+json`（`status: 410`、`type: /problems/endpoint_retired`）。**现行方案**由服务端内置 Legado 3.x 书源引擎承担：`/api/v1/discover/*`（SSE 搜书、发现目录、详情、封面、入库）、`/api/v1/legado/*`（书源/订阅/替换规则管理与分阶段校验）与 `internal/searchrank` 4 桶排序（ADR 0021/0022）。下文仅保留作历史兼容参考，不再作为接入契约。

本文档定义兼容 BookRoom 多源搜索的外部服务端（社区自建服务、公开书库或闭源聚合搜索端）所需实现的 HTTP 接口契约与建议实践。

---

## 1. 最小兼容子集（标准 BookRoom 零改动即满足）

任何实现了以下只读与下载端点的服务端，均可直接作为外部搜索源被 BookRoom-Reader 接入：

### 1.1 鉴权（可选，公开源可省略）

- `POST /api/v1/auth/login`
  - 请求体：`{"username": "...", "password": "..."}`
  - 响应体（`200`）：`{"accessToken": "...", "refreshToken": "...", "expiresIn": 3600, "user": {...}}`
- `POST /api/v1/auth/refresh`
  - 请求体：`{"refreshToken": "..."}`
  - 响应体（`200`）：同上返回轮换后的新令牌对。

> [!NOTE]
> **匿名公开源**：若用户在客户端将该源设为匿名或留空用户名密码，客户端将跳过登录流程，直接无 `Authorization` 头请求 `/api/v1/books*`。公开源只需对未带凭据的只读请求放行即可；需要鉴权的源返回 `401 Unauthorized` 即可。

### 1.2 搜索与详情

- `GET /api/v1/books`
  - 常用查询参数：`q`（关键词）、`limit`（建议默认 20–50，最大 200）、`cursor`（分页游标）、`format`、`sort`、`order`、`workType`、`tag`、`stream`（可选 `1`，用于协商流式响应）。
  - 标准响应体（`200`，`application/json`）：
    ```json
    {
      "items": [ /* Book 对象数组 */ ],
      "total": 42,
      "nextCursor": "可选下一页游标"
    }
    ```
  - **NDJSON 流式搜索协商（可选）**：
    - 客户端发送 `Accept: application/x-ndjson, application/json;q=0.9` 与 `?stream=1`。未实现流式的标准 BookRoom 会忽略 `stream=1` 并正常返回 `application/json`，保持 100% 向后兼容。
    - 支持流式的聚合源应立即（`<50ms`）刷出响应头：
      - `Content-Type: application/x-ndjson; charset=utf-8`（代理亦兼容 `application/ndjson` 与 `text/event-stream`）
      - `Cache-Control: no-store, no-transform`
      - `X-Accel-Buffering: no`
      - 省略 `Content-Length`（使用 chunked 传输）
    - **帧类型（每行一个 UTF-8 JSON 对象，以 `\n` 分隔，严格 `camelCase`）**：
      - `start`：`{"type":"start","protocolVersion":1,"query":"...","sourcesTotal":N,"fastPhaseMs":1000}`
      - `batch`：`{"type":"batch","phase":"fast"|"slow","provider":"...","providerName":"...","sourcesDone":k,"sourcesTotal":N,"items":[Book,...]}` — 客户端按 `book.hash` 或 `workKey` 幂等合并更新，不重排已渲染列表。
      - `progress`：`{"type":"progress","provider":"...","providerName":"...","sourcesDone":k,"sourcesTotal":N}`
      - `warning`：`{"type":"warning","provider":"...","providerName":"...","code":"timeout|quota_exhausted|challenge_required|unsupported_browser_capability|session_expired|flood_wait|rate_limited|auth_required|upstream_error","message":"...","sourcesDone":k,"sourcesTotal":N}`
      - `ping`：`{"type":"ping","ts":1733456789}` — **心跳间隔必须 `< 30s`（推荐 `12s`）**，避免慢速聚合搜索触发 BookRoom 代理 `30s` 读空闲超时或上游网关超时。
      - `done`：`{"type":"done","sourcesDone":N,"sourcesTotal":N,"totalItems":M,"elapsedMs":T,"nextCursor":null}` — **必须发送的终止帧**；未收到 `done` 即 EOF 视为流被中断。
      - `error`：`{"type":"error","code":"...","message":"..."}` — 响应头发出后的致命错误帧。
- `GET /api/v1/books/{id}`
  - `{id}` 在标准 BookRoom 中为 32 位小写十六进制 `partialMD5`；外部聚合搜索端可使用符合 `^[A-Za-z0-9._-]+$`（不含 `.` 与 `..`）的不透明 ID，推荐新聚合端使用不含点号的 `^[A-Za-z0-9_-]{8,64}$`（如 `a_<16hex>`、`w_<16hex>`）。
  - 响应体（`200`）：单个 `Book` 对象。

### 1.3 封面与文件下载

- `GET /api/v1/books/{id}/cover`
  - 返回 `image/jpeg`、`image/png`、`image/webp` 或 `image/gif`（无封面返回 `404`）。
- `GET /api/v1/books/{id}/file`
  - 返回电子书原始文件字节流，**推荐支持 HTTP `Range` / `206 Partial Content`** 与标准 `Content-Disposition` 文件名（或通过 `302` 重定向到对象存储/CDN）。

---

## 2. 方案 B 可选聚合扩展

若外部搜索端本身聚合了多个上游书源或同一作品的多格式/多质量版本，可在保持完全向下兼容的前提下返回以下可选字段或端点：

### 2.1 `Book` 可选字段

标准 `Book` 字段（`hash`, `format`, `size`, `title`, `authors`, `tags`, `workType`, `hasCover`, `lockedFields`, `addedAt`, `updatedAt`, `state` 等，以及可选的 `series`, `seriesIndex`, `description`, `publisher`, `published`, `language`, `isbn`, `webnovel`）保持不变。

当标准 BookRoom 实例作为搜索源被接入时，每个 `Book` 代表一部聚合后的作品，并额外携带：

- `workId`（可选 `^wk_[0-9a-f]{32}$`）：标准 BookRoom 书库的作品标识（支持只读详情 `GET /api/v1/works/{workId}`）。
- `files`（可选 `BookFile[]`）：同一作品在标准 BookRoom 书库内托管的全部物理文件列表（按生效主版本优先排序，每项含 `hash`、`format`、`size`、`isPrimary`、`isPinned`、`addedAt` 及可选 `pageCount`、`originalFilename`、`progress`、`lastReadAt`），客户端可直接按 `/api/v1/books/{file.hash}/file` 切换或下载任意格式版本。
- `state.lastReadHash`（可选 `BookHash`）：标识作品级 `state.progress` / `state.lastReadAt` 来自哪个具体格式文件。

外部聚合搜索端可额外附带：

- `source`（可选）：标识当前记录来自聚合端内部的哪个子源：
  ```json
  {
    "id": "site_a",
    "name": "书源A"
  }
  ```
- 分层候选扩展字段（均可选，不进入 `required`，同时适用于 `BookAlternate` 与主候选 `Book`）：
  - `tier`（可选）：`"cached" | "file" | "online"`，表示候选版本在聚合端处于已缓存成品、文件直链还是在线抓取源。
  - `cached`（可选 `boolean`）：是否已命中聚合端本地文件缓存。
  - `sourceKind`（可选）：`"text" | "manga" | "file" | "catalog"`。
  - `quota`（可选对象）：`{"cost": 1, "remaining": 9, "limit": 10, "resetAt": "...", "label": "每日限额"}`。
  - `availableFormats`（可选 `string[]`）：同一在线源支持按需动态封装的格式列表（如 `["txt", "epub"]`，客户端会在下载 URL 后附带 `?format=`）。**标准 BookRoom 主库绝不填充此字段**，主库已托管的多格式物理文件一律通过 `files` 返回。
  - `chapterCount`（可选 `integer`）、`latestChapter`（可选 `string`）、`wordCount`（可选 `integer` int64）。
  - `verifiedPartialMd5`（可选 `string`）：聚合端已实算并缓存的真实 32 位 `partialMD5`（不替代不透明 `id`/`hash`）。
- `alternates`（可选）：随搜索结果或详情一同返回的同作品候选版本数组（`BookAlternate[]`）：
  ```json
  [
    {
      "id": "a_0123456789abcdef",
      "sourceId": "site_b",
      "sourceName": "书源B",
      "hash": "a_0123456789abcdef",
      "format": "EPUB",
      "size": 1234567,
      "title": "可选覆盖书名",
      "authors": ["可选覆盖作者"],
      "quality": "精校版",
      "tier": "file",
      "cached": false,
      "sourceKind": "catalog",
      "quota": {"cost": 1, "remaining": 9, "limit": 10},
      "availableFormats": ["epub"],
      "filePath": "/api/v1/books/a_0123456789abcdef/file?source=site_b",
      "coverPath": "/api/v1/books/a_0123456789abcdef/cover?source=site_b",
      "directDownload": false
    }
  ]
  ```

### 2.2 按需换源端点（可选）

- `GET /api/v1/books/{id}/sources`
  - 当列表阶段不想提前拉取全部候选版本时，客户端在用户打开作品详情页后异步探测此接口：
  - 响应体（`200`）：
    ```json
    {
      "items": [ /* BookAlternate 对象数组 */ ]
    }
    ```
  - **标准 BookRoom 服务端不提供此路由**（自动返回 `404`），客户端会静默忽略 `404` 并仅展示已有来源。

---

## 3. ID、Hash 与入库对齐语义

1. 外部列表或详情返回的 `Book.hash` / `BookAlternate.hash` 可以是真实 `partialMD5`，也可以是外部源的不透明标识（代理路径校验要求符合 `^[A-Za-z0-9._-]+$` 并禁止 `.`、`..` 与路径分隔符；新聚合端推荐统一采用 `^[A-Za-z0-9_-]{8,64}$`，避免 `:`、`/`、`%`、`.`）。
2. 当用户把书导入主 BookRoom 书库时，主 BookRoom 服务端始终以文件内容实算的 32 位 `partialMD5` 作为权威 `Book.hash`；对于 TXT 等无内嵌元数据的格式，外部源在列表/详情中提供的 `title`、`authors`、`description`、`tags`、`series`、`seriesIndex`、`isbn`、`workType`、`webnovel` 与封面会随导入请求同步写入主书库。
3. `filePath` 与 `coverPath` 应为相对外部源 `serverUrl` 的路径（可附带查询参数）；若需返回外部 CDN/OSS 地址，推荐由 `/api/v1/books/{id}/file` 返回 `301`/`302`/`307` 重定向。

---

## 4. 302 重定向、流式透传与 CORS 建议

- **302 与流式下载**：
  - 主 BookRoom 代拉（`POST /api/v1/books/import`）最多跟随 5 跳 `301/302/303/307/308`；旧 Web 搜索源代理（`POST /api/search-source/proxy`）已退役并返回 `410 Gone (Retired per ADR 0021)`。
  - **代拉超时与确定性状态透传**：`POST /api/v1/books/import` 默认响应头等待超时为 `120s`（可通过 `BOOKROOM_IMPORT_HEADER_TIMEOUT` 调整），以兼容需要现场打包章节或检索网盘的外部聚合端；上游返回的确定性错误 `404`、`409`、`410`、`415`、`422`、`429`、`503`（含 `Retry-After` 头与脱敏后的 `detail`）会按原状态码以 RFC 9457 `application/problem+json` 透传给客户端，而 `502`/`504` 仅保留给传输失败、超时或上游 5xx 网关错误。
  - **注意**：跨域重定向时，代理与代拉端会自动剥离 `Authorization`、`X-Upstream-Authorization`、`Cookie` 与自定义请求头，并**拒绝带凭据的 `https -> http` 降级重定向**；请确保 CDN/OSS 下载链接要么使用预签名 URL（不依赖 `Authorization`），要么同域使用 HTTPS。
  - 返回二进制电子书或文本时务必设置准确的 `Content-Type`（代理白名单放行 `application/epub+zip`、`application/pdf`、`application/vnd.comicbook+zip`、`application/x-cbz`、`application/x-mobipocket-ebook`、`application/vnd.amazon.ebook`、`application/vnd.amazon.mobi8-ebook`、`application/x-fictionbook+xml`、`application/x-zip-compressed-fb2`、`text/plain`、`text/markdown` 及流式 `application/x-ndjson`、`application/ndjson`、`text/event-stream`）与 `Content-Disposition`；返回空文件、纯空白 TXT 或 `text/html`（含 Cloudflare 质询页）会被主服务端拒绝入库（`415`）。
  - 代理流式透传（`application/x-ndjson` / `application/ndjson` / `text/event-stream`）会立即刷新响应头并逐块 `Flush`，若上游在响应头发出后发生非 `EOF` 读取中断（截断下载），代理将通过 `http.ErrAbortHandler` 中止连接，避免下游收到虚假的干净 `EOF`。
- **CORS 建议（面向桌面/浏览器直连）**：
  - 若外部源希望允许浏览器客户端直接访问（不经过主服务端代理），建议配置：
    - `Access-Control-Allow-Origin`: 允许的客户端来源（或 `*`）
    - `Access-Control-Allow-Methods`: `GET, POST, OPTIONS`
    - `Access-Control-Allow-Headers`: `Authorization, Content-Type, Accept, Range`
    - `Access-Control-Expose-Headers`: `Content-Length, Content-Range, Content-Disposition, ETag`
  - 旧方案中 BookRoom-Reader Web 端曾通过主服务端 `POST /api/search-source/proxy` 转发只读与发现请求；该路由及旧多源聚合协议已退役并返回 `410 Gone (Retired per ADR 0021)`。现行 Web 容器与 Legado 发现搜索（`/api/v1/discover/*`）不依赖此代理协议。
