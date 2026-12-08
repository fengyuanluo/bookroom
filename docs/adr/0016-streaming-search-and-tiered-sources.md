# 0016. 流式多源搜索、分层候选与安全导入加固

Status: implemented
Check: `go test ./internal/proxy/... ./internal/httpapi/...` (`Proxy.SearchSource` stream passthrough, `ImportBook` singleflight + `BOOKROOM_IMPORT_HEADER_TIMEOUT`)

在 ADR 0015（方案 A+）的多源搜索与代拉入库基础上，针对外部聚合搜索源（如 `bookroom-search` 等独立搜索端）补充流式搜索**代理零缓冲透传**、分层候选扩展字段以及主服务端导入路径的可靠性与隔离保证。按方案 A+ 边界，BookRoom 主库仅在 `POST /api/search-source/proxy` 中透传外部 NDJSON 流，自身绝不在服务端执行多源聚合搜索。

## 决策

### 1. NDJSON 流式搜索协议与代理零缓冲透传

- **向后兼容协商**：客户端在 `GET /api/v1/books` 上发送 `Accept: application/x-ndjson, application/json;q=0.9` 与 `?stream=1`。未实现流式的标准 BookRoom 实例忽略该参数并继续返回 `application/json`；支持流式的聚合端返回 `application/x-ndjson; charset=utf-8`（逐行发送 `start`、`batch`、`progress`、`warning`、`<30s` 心跳 `ping`、终止 `done` 或 `error` 帧）。
- **代理流式转发**：`internal/proxy.Proxy.SearchSource` 识别 `application/x-ndjson`、`application/ndjson` 与 `text/event-stream` 响应，标记 `Response.Stream = true`，设置 `X-Accel-Buffering: no` 与 `Cache-Control: no-store, no-transform`，并移除 `Content-Length`。`httpapi` 的 `passthrough.write` 在 `WriteHeader` 后立即执行 `http.ResponseController.Flush()`，并在每个 8 KiB 分块写入后刷新，避免反向代理或 Go 缓冲导致首包卡顿。
- **MIME 白名单扩展**：`safeMIME` 补充放行 `application/x-ndjson`、`application/ndjson`、`text/event-stream`、`application/vnd.comicbook+zip`、`application/x-cbz`、`text/markdown`、`application/x-mobipocket-ebook`、`application/vnd.amazon.ebook`、`application/vnd.amazon.mobi8-ebook`、`application/x-fictionbook+xml` 与 `application/x-zip-compressed-fb2`；`allowedHeaders` 放行 `X-Accel-Buffering`。

### 2. 流式截断保护

- 在 `passthrough.write` 中，一旦 `WriteHeader` 已经发出，若上游 `Body.Read` 返回非 `io.EOF` 错误（例如上游超时、连接中断或章节封装失败），立即触发 `panic(http.ErrAbortHandler)`（由 `Server.recovery` 原样向上抛出给 `net/http`），中止 HTTP/TCP 响应流，防止客户端收到伪造的正常 EOF 而保存截断文件；下游写入失败（`w.Write` 返回错误）则正常返回错误退出。

### 3. 导入超时、状态码语义、凭据隔离与竞态消除

- **可配置的导入响应头超时**：新增 `BOOKROOM_IMPORT_HEADER_TIMEOUT`（默认 `120s`），仅作用于 `FetchBookStream` 的单跳响应头等待（其它代理接口维持 30s 上限），避免外部源在线打包 EPUB/CBZ 或检索网盘时在 30s 处误报 `504`。
- **确定性非 2xx 状态透传**：`FetchBookStream` 不再把上游 `404`、`409`、`410`、`415`、`422`、`429`、`503` 统一折叠为 `502`，而是保留匹配状态码、`Retry-After` 响应头与脱敏后的错误详情（剥离内网 URL、查询参数与凭据），`502`/`504` 严格保留给传输失败、超时或上游 5xx 网关故障；`api/openapi.yaml` 同步补充 `importBook` 的 `404`/`410`/`429`/`503` 响应定义。
- **按鉴权作用域隔离 `singleflight`**：`ImportBook` 的 `singleflight` 键除 `(url, expectedHash)` 外，追加规范化鉴权头（`Authorization`、`X-Upstream-Authorization`、`Cookie`、`X-Api-Key`）的 SHA-256 摘要，防止不同用户或不同外部凭据复用同一受保护下载或共享同一报错结果。
- **消除封面与刮削唤醒竞态**：`library.IngestOptions` 增加 `DeferScrapeWake` 与 `Service.WakeScrape()`。当 `ImportBook` 携带 `coverUrl` 时，先跳过入库末尾的立即唤醒，待 `fetchAndAttachCover` 落盘后再显式唤醒刮削工作协程。
- **TXT 内容校验**：`library.ValidateBookFile` 对 `TXT` 增加空文件/纯空白内容与 HTML/Cloudflare 质询插页检测，命中即返回 `415`。

### 4. 分层候选可选字段

- 在 `api/openapi.yaml` 的 `BookAlternate` 与 `Book` 中以向后兼容的可选字段增加 `tier`（`cached|file|online`）、`cached`、`sourceKind`（`text|manga|file|catalog`）、`quota`、`availableFormats`、`chapterCount`、`latestChapter`、`wordCount` 与 `verifiedPartialMd5`，均不进入 `required`。

## 考虑过的方案

- **通过 `http.Transport.ResponseHeaderTimeout` 全局调大到 120s**：会让普通 OPDS/CORS 代理也承受过长头等待；改为单跳定时器控制，既保持 30s 通用上限，又允许测试与配置独立调整 `ImportHeaderTimeout`。
- **把上游所有 4xx/5xx 一律映射为 `502`**：客户端无法区分资源不存在、格式无效、限流退避与真正可降级的网关故障，容易触发无意义的重试或重复扣减外部配额。
- **按 `ImportBook` 的主库用户 ID 隔离 `singleflight`**：同一公开源并发导入时无法跨用户去重；按外部请求鉴权头哈希隔离既保证匿名/同凭据合并下载，又彻底隔离多租户凭据。

## 后果

- 标准 BookRoom 与旧客户端零感知兼容；聚合搜索端可无缓冲推送实时批次并清晰表达配额与缓存层级。
- 截断的代理流会被明确中止而非静默成功；无效 TXT 拦截页与上游限流语义均可准确触达客户端。
