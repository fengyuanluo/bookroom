# ADR 0022: 对齐阅读Sigma（legado-E）的书源管理、导入预览、分阶段校验与不兼容源清理

- **状态**：已接受
- **日期**：2026-12-12

## 背景

BookRoom 服务端已内置 Legado 书源与替换规则引擎，但管理接口原先只支持全量导出、无预览直接导入、基础分页与单源冒烟测试，无法支撑前端对齐 [阅读Sigma (legado-E)](https://github.com/Luoyacheng/legado-E) 的书源管理（多维排序/快速筛选/分组管理/多选批量/勾选预览导入/分阶段校验写失效分组）、替换规则管理与书籍详情页。

此外，BookRoom 服务端只支持纯文本与下载文件类书源（`bookSourceType` 为 `0` 或 `3`），且不提供无头浏览器 / WebView。此前音频/图片/视频类及依赖 WebView（`webView`、`webJs`、`sourceRegex`、`startBrowser`、`getVerificationCode` 等）的书源虽可能在执行期报错，却仍会进入或滞留在书源库中。

## 决策

1. **书源摘要查询与排序/筛选列物化（Migration 00020）**：
   - 在 `legado_sources` 表新增物化列 `has_login_url` 与 `weight`，使 `GET /api/v1/legado/sources/summary` 无需逐行 `json_extract` 即可支持 `group`（按 `[,;，；]` 拆分精确匹配分组 token）、`filter`（`enabled`/`disabled`/`needLogin`/`noGroup`/`enabledExplore`/`disabledExplore`）、`sort`（`manual`/`smart`/`name`/`url`/`respondTime`/`updateTime`/`enabled`）与 `order`（`asc`/`desc`）。
2. **多选批量、分组管理与按选导出**：
   - 新增 `/api/v1/legado/sources/{export,groups,groups/rename,groups/remove,batch}` 与 `/api/v1/legado/replace-rules/{export,groups,groups/rename,groups/remove,batch}`，均为管理员专用。
3. **两阶段导入（Preview + Commit）与自动跳过不兼容源**：
   - 新增 `/import/preview`（接受粘贴文本、文件内容或服务端经隔离 worker SSRF 守卫拉取的 URL）与 `/import/commit`（支持 `customGroup`/`appendGroup`/`keepName`/`keepGroup`/`keepEnabled`，保留已有 `customOrder`，手动导入强制 `isTrusted=false`）。
   - `domain.DetectBrowserFeatureInSourceJSON` 在导入预览、直接导入与规则订阅同步三个入口统一过滤音频/图片/视频类及 WebView/浏览器依赖书源，不在入库后再禁用。
4. **一次性存量不兼容书源清理（Migration 00021）**：
   - 通过 Goose Go 迁移 `00021` 在事务内扫描存量 `legado_sources`，删除 `book_source_type NOT IN (0, 3)` 或命中 `DetectBrowserFeatureInSourceJSON` 的书源及其 `legado_book_vars` / 冲突记录，并输出结构化删除计数日志。
5. **分阶段书源校验 SSE、并发控制与模式**：
   - `POST /api/v1/legado/sources/check` 按 Legado `CheckSourceService` 顺序覆盖域名、搜索、发现、详情、目录、正文阶段；先清除原有失效分组标记（含 `失效` 或等于 `校验超时`），按失败阶段写入对应标记并更新 `respond_time`，绝不改写 `bookSourceComment`。默认 `keyword="我的"`，`timeoutSeconds` 默认 180（`10..600`），`ids` 最多 5000。
   - **并发控制**：源级并发由 `BOOKROOM_LEGADO_CHECK_CONCURRENCY`（默认 16，钳制 `1..32`）控制，并与 `legado-worker` 可用槽位动态协调（为普通搜索/导入预留槽位）；同批请求可选 `concurrency` 覆盖。按上游 origin host 增加 per-host 并发信号量（`BOOKROOM_LEGADO_CHECK_HOST_CONCURRENCY`，默认 3，钳制 `1..16`），防止镜像站被并发探活触发 429；域名探活按 origin host 做 `singleflight` 合并并改走轻量 `probe_domain` RPC（`HEAD` 降级 `GET Range: bytes=0-0`，SSRF-guarded `internal/netutil`）。静态 `ExploreURL` 直接解析 `ParseStaticExploreKinds`，不触发 `ExploreKinds` worker RPC。
   - **模式（`mode`）**：请求可选 `mode` 枚举，默认 `deep`：
     - `deep`：完整阶段链（域名 → 搜索/发现 → 详情/目录/正文），Search 与 Discovery 两条链在源内并行执行并确定性合并失效标记。
     - `quick`：跳过 Discovery 与 Content（仅校验 Search + Info + Toc），启用单源快败与默认 host 熔断（`hostFailThreshold` 默认 3，连续网络失败后同 host 后续源直接标 `网站失效`）。
     - `search_only`：仅校验 Search 阶段。
   - **分阶段预算**：总预算受 `checkCtx`（`timeoutSeconds` 或可选 `totalBudgetSeconds` `0..3600` 上限）约束；各子阶段独立超时：Domain `3s`、Search `15s`、ExploreKinds `10s`、Explore `15s`、Info `10s`、Toc `15s`、Content `10s`，均不得超过总预算。`done` 事件新增可选 `truncated`、`remaining` 与 `failedPersist`。
   - **SSE 心跳与取消**：`/api/v1/legado/sources/check` 加入长操作超时延展（30m）并清除/延长写截止；流式期间每 **12 秒**发送注释心跳 `: keepalive\n\n`，所有 `Write`/`Flush` 检查错误，写失败立即取消剩余校验；客户端断连取消 `rctx` 后不再发送误导性 `done`。校验期间提供只读值拷贝选项跳过逐 RPC 的 `OnStateChange` 写库，结果通过批量事务（`UpdateSourceCheckResults`，失败计入 `done.failedPersist`）落库。
   - 搜索与发现链的空 `bookURL` 不再静默跳过：按阶段写入 `搜索失效`/`发现失效`；`checkCategory=false && checkContent=true` 时仍拉取目录首章执行正文校验；错误分类优先使用 `*legado.UpstreamProblem`、`legado.ErrUnsupportedBrowser`、`netutil.IsBlocked` 与 `context.DeadlineExceeded/Canceled`。
6. **书籍详情接口与搜索分组范围**：
   - 新增 `GET /api/v1/discover/book?source=&url=` 返回单书详情及入库状态（不抓目录）；`GET /api/v1/discover/search` 的 `scope` 参数改为按分隔符拆分匹配分组 token。

## 后果

- 客户端无需接触或拼装原始书源 JSON，所有管理、预览导入、校验和过滤逻辑均在服务端原子执行并受 SSRF/权限边界保护。
- 大数据量书源校验不再因硬编码 4 并发或单源阻塞拖垮整体：per-host 限流、host 熔断、分阶段预算与 12 秒 SSE 心跳保证连接可存活、结果可截断并如实汇报。
- 首次升级运行 Migration 00021 前必须先备份 `bookroom.db`；回滚迁移 `00021` 为 no-op，被清理的不兼容源需从备份恢复。
