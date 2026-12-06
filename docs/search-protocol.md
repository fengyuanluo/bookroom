# BookRoom 外部搜索源开放协议规范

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
  - 常用查询参数：`q`（关键词）、`limit`（建议默认 20–50，最大 200）、`cursor`（分页游标）、`format`、`sort`、`order`、`workType`、`tag`。
  - 响应体（`200`）：
    ```json
    {
      "items": [ /* Book 对象数组 */ ],
      "total": 42,
      "nextCursor": "可选下一页游标"
    }
    ```
- `GET /api/v1/books/{id}`
  - `{id}` 在标准 BookRoom 中为 32 位小写十六进制 `partialMD5`；外部聚合搜索端可使用任意 `[A-Za-z0-9._-]+` 字符构成的不透明 ID。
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

标准 `Book` 字段（`hash`, `format`, `size`, `title`, `authors`, `tags`, `workType`, `hasCover`, `lockedFields`, `addedAt`, `updatedAt`, `state` 等，以及可选的 `series`, `seriesIndex`, `description`, `publisher`, `published`, `language`, `isbn`, `webnovel`）保持不变。外部源可额外附带：

- `source`（可选）：标识当前记录来自聚合端内部的哪个子源：
  ```json
  {
    "id": "site_a",
    "name": "书源A"
  }
  ```
- `alternates`（可选）：随搜索结果或详情一同返回的同作品候选版本数组（`BookAlternate[]`）：
  ```json
  [
    {
      "id": "ext-1001",
      "sourceId": "site_b",
      "sourceName": "书源B",
      "hash": "可选32位hex或外部ID",
      "format": "EPUB",
      "size": 1234567,
      "title": "可选覆盖书名",
      "authors": ["可选覆盖作者"],
      "quality": "精校版",
      "filePath": "/api/v1/books/ext-1001/file?source=site_b",
      "coverPath": "/api/v1/books/ext-1001/cover?source=site_b",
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

1. 外部列表或详情返回的 `Book.hash` / `BookAlternate.hash` 可以是真实 `partialMD5`，也可以是外部源的不透明标识（路径白名单允许 `[A-Za-z0-9._-]+`，禁止 `..` 与路径分隔符）。
2. 当用户把书导入主 BookRoom 书库时，主 BookRoom 服务端始终以文件内容实算的 32 位 `partialMD5` 作为权威 `Book.hash`；对于 TXT 等无内嵌元数据的格式，外部源在列表/详情中提供的 `title`、`authors`、`description`、`tags`、`series`、`seriesIndex`、`isbn`、`workType`、`webnovel` 与封面会随导入请求同步写入主书库。
3. `filePath` 与 `coverPath` 应为相对外部源 `serverUrl` 的路径（可附带查询参数）；若需返回外部 CDN/OSS 地址，推荐由 `/api/v1/books/{id}/file` 返回 `301`/`302`/`307` 重定向。

---

## 4. 302 重定向、流式透传与 CORS 建议

- **302 与流式下载**：
  - 主 BookRoom 代拉（`POST /api/v1/books/import`）和 Web 代理（`POST /api/search-source/proxy`）均最多跟随 5 跳 `301/302/303/307/308`。
  - **注意**：跨域重定向时，代理与代拉端会自动剥离 `Authorization`、`X-Upstream-Authorization`、`Cookie` 与自定义请求头，并**拒绝带凭据的 `https -> http` 降级重定向**；请确保 CDN/OSS 下载链接要么使用预签名 URL（不依赖 `Authorization`），要么同域使用 HTTPS。
  - 返回二进制电子书时务必设置准确的 `Content-Type`（如 `application/epub+zip`、`application/pdf`、`text/plain; charset=utf-8`）与 `Content-Disposition`；返回 `text/html` 登录页或报错页会被主服务端拒绝入库（`415`）。
- **CORS 建议（面向桌面/浏览器直连）**：
  - 若外部源希望允许浏览器客户端直接访问（不经过主服务端代理），建议配置：
    - `Access-Control-Allow-Origin`: 允许的客户端来源（或 `*`）
    - `Access-Control-Allow-Methods`: `GET, POST, OPTIONS`
    - `Access-Control-Allow-Headers`: `Authorization, Content-Type, Accept, Range`
    - `Access-Control-Expose-Headers`: `Content-Length, Content-Range, Content-Disposition, ETag`
  - 若外部源未开启 CORS，BookRoom-Reader Web 端会自动通过主服务端的 `POST /api/search-source/proxy` 转发请求，并在响应中通过 `X-Proxy-Upstream-Status` 保留上游状态码（含 `401` 与 `206`）。
