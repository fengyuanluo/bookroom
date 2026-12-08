# BookRoom

自托管书库服务端：书放在服务器上，任何设备登录即可看到书单、打开即读、进度和阅读时长跨设备同步。客户端 [BookRoom Reader](https://github.com/fengyuanluo/bookroom-client) 是 [Readest](https://github.com/readest/readest) 的硬分叉（桌面、Android 安装包在其 Releases）；KOReader、CrossPoint 等阅读器通过 KOSync 和 OPDS 接入。

单个 Go 二进制（Gin + SQLite，无 cgo），一个数据目录，零外部服务。

| 能力 | 怎么提供 |
|---|---|
| 书库与多格式作品 | 支持 `EPUB / PDF / MOBI / AZW / AZW3 / CBZ / CBR / FB2 / FBZ / TXT / MD` 共 11 种格式，按内容哈希（`partialMD5`）去重存储，读取内嵌元数据并按保守规则自动归组为作品（`wk_`）聚合多格式文件（[ADR 0018](docs/adr/0018-multi-format-works.md)） |
| 书单 | 每个用户一套可嵌套文件夹（`小说/仙侠`），跨格式同步收敛到作品级状态，即 Readest 首屏分组 |
| 进度、批注、阅读统计 | 兼容 Readest 云（v0.12.26）的 `/api/sync` 线格式，Readest 与 `readest.koplugin` 不改数据层即可同步 |
| 客户端配置 | Readest 的 `/api/sync/replicas`（字体、词典、主题、翻译器、搜索源等，HLC 字段级合并） |
| KOReader 原生同步 | KOSync 协议，设备密钥登录；EPUB 位置与 Readest 互通 |
| 其他阅读器 | OPDS 1.2 目录（按作品聚合输出多格式获取链接、导航、分页、搜索、封面） |
| 多源搜索与发现 | 统一子源发现、6 列弹性网格 Explore 协议、`bookroom-sdk` 相关性排序、NDJSON 流式代理与外源代拉入库（[ADR 0015](docs/adr/0015-multi-source-search.md)–[0017](docs/adr/0017-unified-online-library-explore-protocol.md)） |
| 模块化元数据刮削 | 28 个独立元数据源插件（涵盖综合出版书、CJK 轻小说/网文、漫画、欧美国家书目与学术开放库），支持动态优先级重排、非密钥运行时配置持久化、环境变量密钥隔离、Agent `/test` 探针诊断与后台精确匹配补缺（[ADR 0019](docs/adr/0019-modular-metadata-providers.md)） |
| 阅读时长 | 原始翻页事件入库，按日 / 按书 / 连续天数实时聚合 |
| Agent 友好 | 一份 OpenAPI 3 规格（97 个操作）生成服务端骨架；`GET /openapi.json` 自描述；错误统一 RFC 9457 |

## 快速开始

```bash
make build
BOOKROOM_DATA_DIR=./data BOOKROOM_ADMIN_USER=admin BOOKROOM_ADMIN_PASSWORD='change-me-now' ./bin/bookroom serve
```

或用容器：

```bash
docker build -t bookroom .
docker run -d -p 8080:8080 -v bookroom-data:/data \
  -e BOOKROOM_ADMIN_USER=admin -e BOOKROOM_ADMIN_PASSWORD='change-me-now' bookroom
```

导入已有的书，再登录看看：

```bash
./bin/bookroom import -user admin -shelf 收件箱 ~/Books
TOKEN=$(curl -s localhost:8080/api/v1/auth/login -H 'content-type: application/json' \
  -d '{"username":"admin","password":"change-me-now"}' | jq -r .accessToken)
curl -s 'localhost:8080/api/v1/books?q=三体' -H "Authorization: Bearer $TOKEN" | jq '.items[].title'
```

KOReader：在 BookRoom 里 `POST /api/v1/devices` 生成设备密钥，KOSync 服务器填 `http://主机:8080/kosync`，密码填密钥；OPDS 目录填 `http://主机:8080/opds`。

浏览器访问：把 BookRoom Reader 的 Web 静态导出（`pnpm build-web` 产出的 `out/`）放到 `BOOKROOM_WEB_DIR`，打开 `http://主机:8080/` 即为登录页。

## 文档

| 文档 | 内容 |
|---|---|
| [docs/architecture.md](docs/architecture.md) | 模块划分、数据流、并发与安全模型、数据表 |
| [docs/api.md](docs/api.md) | API 约定、鉴权方式、示例、全部端点索引 |
| [docs/compatibility.md](docs/compatibility.md) | 与 Readest 云、readest.koplugin、KOSync、OPDS 的契约及差异；各客户端怎么接入 |
| [docs/search-protocol.md](docs/search-protocol.md) | 外部搜索源接入、流式搜索、代拉入库与 Explore 协议说明 |
| [docs/operations.md](docs/operations.md) | 部署、全部配置项、28 个元数据源参数与环境变量表、备份、反向代理 |
| [docs/development.md](docs/development.md) | 代码生成流程、加端点 / 加迁移 / 新增元数据源子包、测试与基准 |
| [docs/agent-skills.md](docs/agent-skills.md) | BookRoom 生态 4 仓 12 个 Agent Skills 目录（使用端与开发端）与各 CLI 安装接入 |
| [docs/adr/](docs/adr/) | 架构决策记录（为什么这样设计） |
| [GLOSSARY.md](GLOSSARY.md) | 领域术语 |
| [CHANGELOG.md](CHANGELOG.md) | 版本演进记录 |
| [ACKNOWLEDGMENTS.md](ACKNOWLEDGMENTS.md) | 上游参考项目、Go 开源依赖与 28 个元数据源致谢与条款说明 |
| [LICENSE](LICENSE) | AGPL-3.0-or-later 许可证全文 |
| [api/openapi.yaml](api/openapi.yaml) | 唯一的接口契约 |
| [research/](research/) | 设计前的调研报告 |

## 许可

`AGPL-3.0-or-later`（详见 [LICENSE](LICENSE)；上游客户端 Readest 为 `AGPL-3.0`）。第三方项目、开源依赖与元数据源条款致谢见 [ACKNOWLEDGMENTS.md](ACKNOWLEDGMENTS.md)。
