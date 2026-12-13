# 运维

## 运行

```bash
# 二进制
make build
BOOKROOM_DATA_DIR=/srv/bookroom BOOKROOM_PUBLIC_URL=https://books.example.com ./bin/bookroom serve

# 容器（数据在 /data，进程以 nonroot 运行）
docker run -d --name bookroom -p 8080:8080 -v /srv/bookroom:/data \
  -e BOOKROOM_PUBLIC_URL=https://books.example.com \
  -e BOOKROOM_ADMIN_USER=admin -e BOOKROOM_ADMIN_PASSWORD='…' bookroom
```

首次启动且库里没有任何账号时，`BOOKROOM_ADMIN_USER`/`BOOKROOM_ADMIN_PASSWORD` 会创建管理员；之后这两个变量不再起作用。也可以用命令建号（见下文）。`SIGINT`/`SIGTERM` 会优雅关闭，最多等待 20 秒。

## 命令

| 命令 | 作用 |
|---|---|
| `bookroom serve` | 启动服务（默认命令） |
| `bookroom import [-user 名] [-shelf 路径] 文件或目录…` | 递归导入支持的格式，跳过隐藏文件；同盘时硬链接，否则复制；已在书库的跳过；`-shelf` 需配合 `-user` |
| `bookroom user add [-admin] [-email 地址] 名` | 建号，密码取 `BOOKROOM_PASSWORD` 或标准输入 |
| `bookroom user passwd 名` | 改密码（同时作废该用户所有刷新令牌） |
| `bookroom user list` | 列出账号 |
| `bookroom backup 文件` | 在线备份数据库（`VACUUM INTO`），目标文件不能已存在 |
| `bookroom version` | 版本 |

命令和服务共用同一套环境变量，可以在服务运行时执行（SQLite WAL 允许）。

## 配置

全部来自环境变量，前缀 `BOOKROOM_`。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ADDR` | `:8080` | 监听地址 |
| `DATA_DIR` | `./data` | 数据目录，自动创建 |
| `PUBLIC_URL` | 空 | 外部访问地址，用于签名下载链接和 OPDS 绝对链接；为空时取请求的 Host（仅当配置 `TRUSTED_PROXIES` 且来源 IP 命中时采信 `X-Forwarded-Proto/Host`） |
| `TRUSTED_PROXIES` | 空 | 逗号分隔的可信反向代理 IP 或 CIDR（如 `127.0.0.1,10.0.0.0/8`）；未配置时不采信 `X-Forwarded-Proto/Host` |
| `WEB_DIR` | 空 | BookRoom Reader（Readest 分叉）Web 静态导出目录（`pnpm build-web` 产出的 `out/`）；设置后在 `/` 提供，无扩展名的未知路径回退到 `index.html`，带扩展名的缺失文件返回 404。`/_next/static/*`（非 HTML）带 `Cache-Control: public, max-age=31536000, immutable`，HTML 入口、`sw.js`、`manifest.json` 等非哈希路径带 `no-cache`。所有文件带 `Cross-Origin-Opener-Policy: same-origin` 与 `Cross-Origin-Embedder-Policy: require-corp`（书内与书库搜索依赖 SharedArrayBuffer），反向代理不能去掉这两个头 |
| `JWT_SECRET` | 自动生成 | ≥32 字符；为空时生成并保存到 `DATA_DIR/jwt.key`。更换会让所有访问令牌失效 |
| `STORAGE_SECRET` | 自动生成 | ≥32 字符，必须与 `JWT_SECRET` 不同；为空时生成并保存到 `DATA_DIR/storage.key`，专门签发 `/api/storage` 下载/上传能力令牌 |
| `ACCESS_TTL` | `1h` | 访问令牌有效期 |
| `REFRESH_TTL` | `720h` | 刷新令牌有效期 |
| `ADMIN_USER` / `ADMIN_PASSWORD` | 空 | 首次启动时的管理员 |
| `CORS_ORIGINS` | `*` | 逗号分隔的允许来源 |
| `MAX_UPLOAD_BYTES` | `2147483648` | 单个上传上限 |
| `LOG_LEVEL` | `info` | `debug`/`info`/`warn`/`error` |
| `LOG_FORMAT` | `text` | `text` 或 `json` |
| `PROXY_ALLOW_PRIVATE` | `false` | 仅允许代理访问 RFC 1918 / ULA 私网地址（局域网里的 Komga、Calibre 等）；回环、链路本地与 CGNAT（`100.64.0.0/10`）始终禁止 |
| `PROXY_ALLOW_INTERNAL_NAMES` | `false` | 允许代理解析单标签主机名或 `.local`/`.lan`/`.internal` 等内网后缀（`localhost` 仍始终禁止） |
| `PROXY_TRUSTED_HOSTS` | 空 | 逗号分隔的 `host` 或 `host:port`（启动校验禁止回环、链路本地、CGNAT、私网 IP 及 `localhost`；未写端口时默认仅放行 `80`/`443`），代理访问命中项时跳过私网与端口限制，但仍阻止回环/链路本地 |
| `IMPORT_HEADER_TIMEOUT` | `120s` | `POST /api/v1/books/import` 等待外部源返回响应头的单跳超时 |
| `DISCOVER_IMPORT_CONCURRENCY` | `16` | `POST /api/v1/discover/import` 每本书并行抓取章节的协程上限，钳制 `1..64`；与 `LEGADO_MAX_CONCURRENCY` 配合可保证导入期间仍有余量响应搜索/发现 |
| `LEGADO_MAX_CONCURRENCY` | `32` | `legado-worker` 子进程同时在途 RPC 上限，钳制 `16..64`；默认 16 路导入时仍保留 16 个槽位处理并发搜索、分类浏览与书籍详情 |
| `DELEGATED_SEARCH_SECRET` | 空 | ≥16 字符，必须与 `JWT_SECRET` 和 `STORAGE_SECRET` 不同；用于为推荐外部搜索源（如 `bookroom-search`）签发专用 HS256 搜索 JWT（`iss="bookroom"`, `aud="bookroom-search"`, `scope="search"`） |
| `DELEGATED_SEARCH_TTL` | `15m` | 代签搜索 JWT 有效期 |
| `PAIR_SEARCH_URL` | 空 | 方案 A+ 一键推荐挂载的配对外部搜索服务 URL（如 `https://bs.example.com`）；配合 `PAIR_SEARCH_ID`（默认 `bookroom-search`）、`PAIR_SEARCH_NAME`（默认 `BookRoom Search`）、`PAIR_SEARCH_AUTH_MODE`（`public`/`token`/`account`/`delegated`）、`PAIR_SEARCH_ENABLED_BY_DEFAULT`（默认 `true`）使用 |
| `RECOMMENDED_SEARCH_SOURCES` | 空 | JSON 数组形式的自定义推荐外部搜索源列表，会与 `PAIR_SEARCH_*` 合并由 `GET /api/v1/search-sources/recommendations` 下发 |
| `SCRAPE_AUTO` | `true` | 入库后自动补缺元数据 |
| `SCRAPE_INTERVAL` | `2s` | 两个刮削任务之间的间隔 |

其余 28 个元数据源各自支持独立的 `BOOKROOM_*` 环境变量（见下文 [元数据源矩阵](#元数据源28-个)）。密钥型变量（`*_KEY` / `*_TOKEN` / `*_APP_SECRET`）**仅从环境变量读取**，不会写入 SQLite 或在 API 中回显。

## 数据目录

```
DATA_DIR/
├── bookroom.db (+ -wal, -shm)   全部元数据与同步数据
├── jwt.key                      自动生成的签名密钥
├── library/ab/<哈希>/<哈希>.epub 书文件，入库后不再改动
├── covers/ab/<哈希>.jpg          封面
├── objects/<用户ID>/…            Readest 每用户对象（字体、纹理等）
└── tmp/                         上传暂存，超过 24 小时自动清理
```

## 备份与恢复

1. `bookroom backup /backup/bookroom-$(date +%F).db`（服务运行中也一致）。
2. 同时备份 `library/`、`covers/`、`objects/` 和 `jwt.key`（文件只增不改，rsync 增量即可）。

恢复：停服务，把备份的数据库放回 `DATA_DIR/bookroom.db` 并删除旧的 `-wal`/`-shm`，再放回各目录。数据库与文件的时间点不一致时，库里有、磁盘上没有的书下载会 404，磁盘上多出来的文件无害。

## 反向代理

签名链接、OPDS 链接需要知道外部地址：推荐直接设置 `BOOKROOM_PUBLIC_URL`，或同时配置 `BOOKROOM_TRUSTED_PROXIES`（例如 `127.0.0.1`）并让代理传 `X-Forwarded-Proto`/`X-Forwarded-Host`。上传与大文件下载的单个长操作（`POST /api/v1/books`、`/api/storage/objects/{token}`、`POST /api/v1/books/import`、`GET /api/v1/books/{hash}/file`、`GET /opds/books/{hash}/file` 与跨域代理）的读写超时固定延展至 **30 分钟（30m）**（其余路由默认 `WriteTimeout` 为 `60s`）；单次完整传输若超过 30 分钟，客户端可利用下载端点原生支持的 HTTP `Range` 续传。反代侧需同步放开请求体与超时上限，例如 nginx：

```nginx
server {
  server_name books.example.com;
  client_max_body_size 2g;
  location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_request_buffering off;
    proxy_read_timeout 1800s;
    proxy_send_timeout 1800s;
  }
}
```

## 元数据源（28 个）

- **自动补缺规则**：后台 `autoFill` 按当前生效优先级顺序遍历已启用且支持目标 `workType` 的源，只在精确匹配时写入空且未锁定的字段：非网文作品（`published` / `comic` / `document`）按 ISBN 精确匹配，网文（无 ISBN）按书名 + 作者在支持 `webnovel` 的源上精确匹配，核心缺口（简介、出版社、语言、作者、封面）补齐后提前结束。其余情况用 `POST /api/v1/books/{hash}/metadata/search` 查看候选、`…/apply` 手动应用。
- **冷却与重试**：某个源返回 429 或配额将尽时，它会被暂停到配额窗口滚动之后；连不上时暂停 10 分钟（`GET /api/v1/metadata/providers` 的 `pausedUntil`），脱敏错误记录在 `lastError`。依赖它的任务改期等待，不计入重试次数；管理员可通过 `DELETE /api/v1/metadata/providers/{providerId}/pause` 立即解除冷却。失败任务指数退避重试，5 次后标记失败；`POST /api/v1/books/{hash}/metadata/refresh` 可重新排队。
- **运行时调优与诊断**：管理员可通过 `PATCH /api/v1/metadata/providers/{providerId}` 修改 `enabled`、`priority`（`1..10000`）、`rateLimit`（`(0, 50]`）和非密钥 `settings`（单值长度 `<= 512`；`applebooks.country` 限两位小写字母，`wikisource.language` 限合法语言子域标签；所有 `BOOKROOM_*_URL` 上游地址仅支持环境变量设置，不开放运行时 `baseUrl` 修改；传 `null` 清除 SQLite 覆写恢复默认；向 `settings` 写密钥返 `400`，未配必填凭据强开返 `409`），通过 `PUT /api/v1/metadata/providers/order` 按 `10, 20, ...` 批量重排优先级，并通过 `POST /api/v1/metadata/providers/{providerId}/test` 构造一次性独立实例做隔离探活与结构化诊断（不写入书库，也不污染线上实例的冷却状态或 `pausedUntil`）。
- **ISBN 能力边界**：`ranobedb`、`bangumi`、`wikidata` 与 `litres` 的上游搜索接口不索引 ISBN（`capabilities.isbn` 为 `false`），仅用于手动按书名/作者检索，不参与出版物 ISBN 自动精确匹配；对未声明 ISBN 能力的源，手动搜索时也不会因候选未返回 ISBN 被扣分。

### 全量元数据源配置表

下表按默认优先级（`DefaultPriority`，越小越优先）升序排列；`默认开关` 为未配置任何运行期覆写时的初始状态（注：`googlebooks`、`hardcover`、`isbndb`、`comicvine` 与 `weread` 需先设置必填密钥环境变量才会实际激活）。

| ID | 默认优先级 | 默认开关 | 限速 (req/s) | 作品类型 (`workTypes`) | 风险等级 | 开关 / 非密钥设置环境变量（括号内为 `settings` 键） | 凭据 / 密钥环境变量（只读注入） |
|---|---|---|---|---|---|---|---|
| `googlebooks` | `10` | `true`（需 Key） | `1` | `published` | `official` | — | `BOOKROOM_GOOGLE_BOOKS_KEY`（必填） |
| `openlibrary` | `20` | `true` | `1` | `published` | `official` | `BOOKROOM_OPENLIBRARY_ENABLED`；`BOOKROOM_OPENLIBRARY_CONTACT`（`contact`，填邮箱升至 3 req/s） | — |
| `applebooks` | `30` | `true` | `2` | `published` | `official` | `BOOKROOM_APPLEBOOKS_ENABLED`；`BOOKROOM_APPLEBOOKS_COUNTRY`（`country`，默认 `us`） | — |
| `ibdb` | `40` | `true` | `2` | `published` | `community` | `BOOKROOM_IBDB_ENABLED` | — |
| `hardcover` | `50` | `true`（需 Token） | `1` | `published` | `official` | — | `BOOKROOM_HARDCOVER_TOKEN`（必填） |
| `isbndb` | `60` | `true`（需 Key） | `1` | `published` | `official` | — | `BOOKROOM_ISBNDB_KEY`（必填） |
| `xiaoshuohub` | `100` | `true` | `2` | `webnovel` | `official` | `BOOKROOM_XIAOSHUOHUB_ENABLED`；`BOOKROOM_XIAOSHUOHUB_URL`（仅环境变量，默认 `https://api.xiaoshuohub.com`） | `BOOKROOM_XIAOSHUOHUB_APP_KEY`、`BOOKROOM_XIAOSHUOHUB_APP_SECRET`（可选） |
| `weread` | `110` | `true`（需 Token） | `1` | `published`, `webnovel` | `official` | `BOOKROOM_WEREAD_ENABLED`；`BOOKROOM_WEREAD_URL`（仅环境变量，默认 `https://i.weread.qq.com`） | `BOOKROOM_WEREAD_TOKEN`（必填） |
| `bangumi` | `120` | `true` | `2` | `published`, `comic` | `official` | `BOOKROOM_BANGUMI_ENABLED`；`BOOKROOM_BANGUMI_URL`（仅环境变量，默认 `https://api.bgm.tv`；无 ISBN 搜索能力） | `BOOKROOM_BANGUMI_TOKEN`（可选） |
| `ranobedb` | `130` | `true` | `2` | `published` | `official` | `BOOKROOM_RANOBEDB_ENABLED`；`BOOKROOM_RANOBEDB_URL`（仅环境变量，默认 `https://ranobedb.org`；无 ISBN 搜索能力） | — |
| `mangabaka` | `140` | `true` | `2` | `comic`, `published` | `official` | `BOOKROOM_MANGABAKA_ENABLED` | — |
| `anilist` | `150` | `true` | `1.5` | `comic`, `published` | `official` | `BOOKROOM_ANILIST_ENABLED` | — |
| `openbd` | `210` | `true` | `5` | `published` | `official` | `BOOKROOM_OPENBD_ENABLED`；`BOOKROOM_OPENBD_URL`（仅环境变量，默认 `https://api.openbd.jp`） | — |
| `ndl` | `220` | `false` | `1` | `published`, `document` | `official` | `BOOKROOM_NDL_ENABLED`；`BOOKROOM_NDL_URL`（仅环境变量，默认 `https://ndlsearch.ndl.go.jp`） | — |
| `mangadex` | `230` | `false` | `2` | `comic` | `official` | `BOOKROOM_MANGADEX_ENABLED` | — |
| `mangaupdates` | `240` | `false` | `1.5` | `comic`, `published` | `official` | `BOOKROOM_MANGAUPDATES_ENABLED` | — |
| `jnovelclub` | `250` | `false` | `2` | `published`, `comic` | `official` | `BOOKROOM_JNOVELCLUB_ENABLED` | — |
| `comicvine` | `260` | `true`（需 Key） | `0.5` | `comic` | `official` | — | `BOOKROOM_COMICVINE_KEY`（必填） |
| `crossref` | `270` | `false` | `3` | `published`, `document` | `official` | `BOOKROOM_CROSSREF_ENABLED`；`BOOKROOM_CROSSREF_CONTACT`（`contact`） | — |
| `openalex` | `280` | `false` | `2` | `published`, `document` | `official` | `BOOKROOM_OPENALEX_ENABLED`；`BOOKROOM_OPENALEX_CONTACT`（`contact`） | `BOOKROOM_OPENALEX_API_KEY`（可选） |
| `dnb` | `290` | `false` | `2` | `published` | `official` | `BOOKROOM_DNB_ENABLED` | — |
| `libris` | `300` | `false` | `2` | `published` | `official` | `BOOKROOM_LIBRIS_ENABLED` | — |
| `wikidata` | `310` | `false` | `2` | `published`, `document` | `community` | `BOOKROOM_WIKIDATA_ENABLED`（无 ISBN 搜索能力） | — |
| `wikisource` | `320` | `false` | `2` | `published`, `document` | `community` | `BOOKROOM_WIKISOURCE_ENABLED`；`BOOKROOM_WIKISOURCE_LANGUAGE`（`language`，默认 `zh`） | — |
| `fantlab` | `330` | `false` | `2` | `published` | `community` | `BOOKROOM_FANTLAB_ENABLED` | — |
| `litres` | `340` | `false` | `2` | `published` | `official` | `BOOKROOM_LITRES_ENABLED`（无 ISBN 搜索能力） | — |
| `douban` | `900` | `false` | `0.33`（`1/3`） | `published` | `scraping` | `BOOKROOM_DOUBAN_ENABLED`（网页抓取，违反条款风险自负） | — |
| `lubimyczytac` | `910` | `false` | `1` | `published` | `scraping` | `BOOKROOM_LUBIMYCZYTAC_ENABLED`（网页抓取，结构易变风险自负） | — |

## 观测

- `GET /healthz`：进程存活且数据库可用。
- 日志：每个请求一行（带 `X-Request-ID`），4xx 为 warn、5xx 为 error；健康检查不记录。
