# 致谢与第三方许可（Acknowledgments）

BookRoom 服务端采用 `AGPL-3.0-or-later` 许可发布（详见 [LICENSE](LICENSE)）。

> **洁净室实现声明**：`internal/scrape/providers/*` 下的全部 Go 元数据 Provider 均基于各上游开放文档或公开 API 契约洁净室独立编写，未复制任何上游开源项目的源代码或非公开前端密钥。

## 生态上游与参考项目

BookRoom 的协议兼容设计、数据模型、同步规则及元数据源调研参考或对接了下列开源项目与公开规范：

| 项目 | 仓库 / 地址 | 许可证 | 与 BookRoom 的关系 |
|---|---|---|---|
| **Readest** | [readest/readest](https://github.com/readest/readest) | `AGPL-3.0` | 客户端硬分叉上游；BookRoom 兼容其 `/api/sync`（`merge.go` 逐函数对照 v0.12.26）、`/api/sync/replicas`、`/api/sync/vocabulary` 与 `/api/storage` 云同步契约 |
| **KOReader** | [koreader/koreader](https://github.com/koreader/koreader) | `AGPL-3.0` | `partialMD5` 文档指纹算法与 `readest.koplugin` 客户端接入基准 |
| **koreader-sync-server** | [koreader/koreader-sync-server](https://github.com/koreader/koreader-sync-server) | `AGPL-3.0` | 原生 `/kosync` 同步协议线格式基准 |
| **BookLore** | [booklore-app/booklore](https://github.com/booklore-app/booklore) | `AGPL-3.0` | 多元数据源选型与架构参考（Open Library、Google Books、Hardcover、RanobeDB、Comic Vine、Douban、Lubimyczytać） |
| **Grimmory** | [grimmory-tools/grimmory](https://github.com/grimmory-tools/grimmory) | `AGPL-3.0` | Apple Books（`itunes.apple.com`）与 Google Books 请求头传参（`X-Goog-Api-Key`）调研参考 |
| **BookOrbit** | [bookorbit/bookorbit](https://github.com/bookorbit/bookorbit) | `AGPL-3.0` | 模块化元数据源结构及 RanobeDB、MangaBaka、J-Novel Club、Libris、FantLab、Lubimyczytać 等源生态参考 |
| **bookorbit-metadata-providers** | [bookorbit/bookorbit-metadata-providers](https://github.com/bookorbit/bookorbit-metadata-providers) | `MIT` | 外置元数据源协议与扩展源清单调研参考 |
| **Calibre-Web** | [janeczku/calibre-web](https://github.com/janeczku/calibre-web) | `GPL-3.0` | 传统书目元数据源（Comic Vine、Google Books、Douban、Lubimyczytać）接入参考 |
| **Calibre-Web-Automated** | [crocodilestick/Calibre-Web-Automated](https://github.com/crocodilestick/Calibre-Web-Automated) | `GPL-3.0` | IBDB、DNB（德意志国家图书馆 SRU）、LitRes、Hardcover 等元数据源调研参考 |
| **Komf** | [Snd-R/komf](https://github.com/Snd-R/komf) | `MIT` | 漫画与轻小说元数据源契约参考（Bangumi、MangaBaka、AniList、MangaDex、MangaUpdates、Comic Vine） |
| **Tencent / WeChatReading** | [Tencent/WeChatReading](https://github.com/Tencent/WeChatReading) | `Apache-2.0` | 微信读书官方 Agent API（`i.weread.qq.com/api/agent/gateway`）公开契约参考 |
| **bookroom-sdk** | [fengyuanluo/bookroom-sdk](https://github.com/fengyuanluo/bookroom-sdk) | `Apache-2.0` | 跨服务端共享的统一线协议（`protocol`）、6 列弹性网格（`explore`）与中英文相关性排序（`relevance`） |
| **Legado** | [gedoor/legado](https://github.com/gedoor/legado) | `GPL-3.0` | 书源 / 替换规则 / 规则订阅数据格式、分组语义、导入预览与分阶段书源校验基准 |
| **阅读Sigma (legado-E)** | [Luoyacheng/legado-E](https://github.com/Luoyacheng/legado-E) | `GPL-3.0` | 书源管理排序/筛选/分组管理、导入选项、校验失效分组标记与发现/详情工作流对齐参考 |

## 核心 Go 开源依赖

BookRoom 服务端直接依赖下列开源 Go 模块（完整传递依赖见 [go.mod](go.mod)）：

| 模块 | 许可证 | 用途 |
|---|---|---|
| `github.com/gin-gonic/gin` | `MIT` | HTTP 路由与中间件框架 |
| `github.com/gin-contrib/cors` | `MIT` | CORS 跨域响应头中间件 |
| `github.com/gin-contrib/requestid` | `MIT` | `X-Request-ID` 请求追踪 |
| `github.com/samber/slog-gin` | `MIT` | 基于 `log/slog` 的结构化请求日志 |
| `github.com/getkin/kin-openapi` | `MIT` | OpenAPI 3 规格解析与请求校验中间件 |
| `github.com/oapi-codegen/oapi-codegen/v2` / `gin-middleware` / `runtime` | `Apache-2.0` | OpenAPI 3 Strict Server 代码生成与运行时 |
| `modernc.org/sqlite` | `BSD-3-Clause`（SQLite 核心为 `Public Domain`） | 无 cgo 纯 Go SQLite 驱动 |
| `github.com/pressly/goose/v3` | `MIT` | 数据库 schema 版本迁移 |
| `code.dny.dev/ssrf` | `MIT` | 拨号期 SSRF 防护（拦截回环、链路本地与私网地址） |
| `github.com/alexedwards/argon2id` | `MIT` | Argon2id 密码哈希 |
| `github.com/golang-jwt/jwt/v5` | `MIT` | HS256 JWT 访问令牌与存储签名令牌 |
| `github.com/google/uuid` | `BSD-3-Clause` | UUID 生成 |
| `github.com/caarlos0/env/v11` | `MIT` | `BOOKROOM_*` 环境变量绑定 |
| `github.com/PuerkitoBio/goquery` | `BSD-3-Clause` | HTML/XML 文档解析 |
| `github.com/pdfcpu/pdfcpu` | `Apache-2.0` | PDF 元数据与页数提取 |
| `github.com/nwaples/rardecode/v2` | `BSD-2-Clause` | CBR（RAR）漫画归档元数据读取 |
| `golang.org/x/sync` / `golang.org/x/time` | `BSD-3-Clause` | `singleflight` 去重与每源令牌桶限流 |
| `github.com/stretchr/testify` | `MIT` | 测试断言与辅助套件 |

## 元数据源与开放书目平台（28 个）

使用外部元数据源时，请遵守各服务商的使用条款、速率限制与署名要求；需凭据的源必须由管理员自行申请并配置环境变量。

| ID | 名称 | 官方文档 / 平台 | 风险等级 | 凭据与条款 / 许可说明 |
|---|---|---|---|---|
| `googlebooks` | Google Books | [Google Books API](https://developers.google.com/books/docs/v1/using) | `official` | 需自备 `BOOKROOM_GOOGLE_BOOKS_KEY`（请求头 `X-Goog-Api-Key` 传入）；受 Google API 条款约束 |
| `openlibrary` | Open Library | [Open Library API](https://openlibrary.org/developers/api) | `official` | Internet Archive 开放书目；建议配置 `BOOKROOM_OPENLIBRARY_CONTACT` 联系邮箱 |
| `applebooks` | Apple Books | [iTunes Search API](https://developer.apple.com/library/archive/documentation/AudioVideo/Conceptual/iTuneSearchAPI/index.html) | `official` | 免 Key；支持 `country` 商店区域配置 |
| `ibdb` | IBDB | [ibdb.dev](https://ibdb.dev) | `community` | 免 Key 社区开放书目 API |
| `hardcover` | Hardcover | [Hardcover API](https://docs.hardcover.app/api/getting-started/) | `official` | 需个人令牌 `BOOKROOM_HARDCOVER_TOKEN`；遵守 Hardcover API 速率与个人使用条款 |
| `isbndb` | ISBNdb | [ISBNdb API v2](https://isbndb.com/apidocs/v2) | `official` | 需商业订阅 Key `BOOKROOM_ISBNDB_KEY`；受 ISBNdb 服务协议约束 |
| `xiaoshuohub` | 小说汇 xiaoshuohub | [xiaoshuohub API](https://api.xiaoshuohub.com) | `official` | 匿名 200 次/天；配置 `BOOKROOM_XIAOSHUOHUB_APP_KEY` / `_SECRET` 提升至 1000 次/滚动 24 小时 |
| `weread` | 微信读书 WeRead | [WeRead](https://weread.qq.com) | `official` | 需个人 `wrk-` 令牌 `BOOKROOM_WEREAD_TOKEN`；仅限授权个人查询 |
| `bangumi` | 番组计划 Bangumi | [Bangumi API](https://bangumi.github.io/api/) | `official` | 公开 v0 API（可选 `BOOKROOM_BANGUMI_TOKEN`）；遵循规范 `User-Agent` |
| `ranobedb` | RanobeDB | [RanobeDB API](https://ranobedb.org/api/v0) | `official` | 开放轻小说数据库 API |
| `mangabaka` | MangaBaka | [MangaBaka API](https://api.mangabaka.org/docs) | `official` | 开放漫画与轻小说聚合 API |
| `anilist` | AniList | [AniList API v2](https://anilist.gitbook.io/anilist-apiv2-docs/) | `official` | 公开 GraphQL API；遵守官方限流（默认 1.5 req/s） |
| `openbd` | openBD | [openBD](https://openbd.jp/) | `official` | 日本开放出版书目（ONIX JSON），免费免 Key |
| `ndl` | 国立国会図書館 NDL Search | [NDL Search API](https://ndlsearch.ndl.go.jp/help/api/specifications) | `official` | 日本国立国会图书馆 SRU XML API；需严格限制 1 req/s |
| `mangadex` | MangaDex | [MangaDex API](https://api.mangadex.org/docs/) | `official` | 公开 v5 API；遵守 MangaDex API 使用条款与署名规则 |
| `mangaupdates` | MangaUpdates | [MangaUpdates API](https://api.mangaupdates.com/v1/docs) | `official` | 公开 REST API v1 |
| `jnovelclub` | J-Novel Club | [J-Novel Club Labs](https://labs.j-novel.club/) | `official` | 公开目录 API（`?format=json`） |
| `comicvine` | Comic Vine | [Comic Vine API](https://comicvine.gamespot.com/api/documentation) | `official` | 需自备 `BOOKROOM_COMICVINE_KEY`（200 req/hr 限额）；不得使用他人硬编码 Key |
| `crossref` | Crossref | [Crossref REST API](https://api.crossref.org/swagger-ui/index.html) | `official` | 开放学术元数据；建议填写 `BOOKROOM_CROSSREF_CONTACT` 进入 Polite Pool |
| `openalex` | OpenAlex | [OpenAlex Docs](https://docs.openalex.org/) | `official` | 元数据以 **`CC0`** 开放发布；建议配置免费 `BOOKROOM_OPENALEX_API_KEY` 与 `BOOKROOM_OPENALEX_CONTACT` |
| `dnb` | Deutsche Nationalbibliothek (DNB) | [DNB SRU](https://www.dnb.de/EN/Professionell/Metadatendienste/Datenbezug/SRU/sru_node.html) | `official` | 德国国家图书馆公开 SRU MARC21-XML 目录服务 |
| `libris` | Libris (Kungliga biblioteket) | [Libris xsearch](https://libris.kb.se/help/xsearch_eng.jsp) | `official` | 瑞典国家图书馆公开 xsearch JSON 目录 |
| `wikidata` | Wikidata | [Wikidata API](https://www.wikidata.org/w/api.php) | `community` | 结构化数据以 **`CC0`** 发布；封面来自 Wikimedia Commons |
| `wikisource` | Wikisource | [MediaWiki API](https://www.mediawiki.org/wiki/API:Main_page) | `community` | 文本与摘要遵循 **`CC BY-SA 4.0`** 或公有领域许可 |
| `fantlab` | FantLab (Лаборатория Фантастики) | [FantLab API](https://api.fantlab.ru/) | `community` | 俄语科幻奇幻书目社区开放 API |
| `litres` | LitRes (Литрес) | [LitRes](https://www.litres.ru/) | `official` | 公开目录搜索接口 |
| `douban` | 豆瓣读书 (opt-in) | [豆瓣读书](https://book.douban.com) | `scraping` | 网页 HTML 解析，默认关闭；受反爬机制与《豆瓣使用协议》限制，启用风险由管理员自负 |
| `lubimyczytac` | Lubimyczytać.pl (opt-in) | [Lubimyczytać](https://lubimyczytac.pl/) | `scraping` | 网页 HTML 解析，默认关闭；结构变化可能导致解析失效，启用风险由管理员自负 |
