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
5. **分阶段书源校验 SSE**：
   - `POST /api/v1/legado/sources/check` 按 Legado `CheckSourceService` 顺序执行域名、搜索、发现、详情、目录、正文校验，先清除原有失效分组标记（含 `失效` 或等于 `校验超时`），按失败阶段写入对应标记并更新 `respond_time`，绝不改写 `bookSourceComment`。
6. **书籍详情接口与搜索分组范围**：
   - 新增 `GET /api/v1/discover/book?source=&url=` 返回单书详情及入库状态（不抓目录）；`GET /api/v1/discover/search` 的 `scope` 参数改为按分隔符拆分匹配分组 token。

## 后果

- 客户端无需接触或拼装原始书源 JSON，所有管理、预览导入、校验和过滤逻辑均在服务端原子执行并受 SSRF/权限边界保护。
- 首次升级运行 Migration 00021 前必须先备份 `bookroom.db`；回滚迁移 `00021` 为 no-op，被清理的不兼容源需从备份恢复。
