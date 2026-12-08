# BookRoom 生态 Agent Skills 总览目录（4 仓 12 技能）

BookRoom 生态（`BookRoom`、`bookroom-sdk`、`bookroom-search`、`BookRoom-Reader`）采用开放 **Agent Skills**（`SKILL.md` + `references/*.md` + 可执行 `scripts/*.sh`）与仓库级 `AGENTS.md` 双层约定，覆盖 **使用端 / 运维 / 插件作者（6 个）** 与 **开发端 / 维护者（6 个）** 两类核心场景。

## 1. 全生态技能矩阵（12 Skills）

### 使用端 / 运维 / 插件作者（6 个）

| 仓库 | Skill 名称 | 路径 | 适用场景与核心能力 | 配套资源 / 脚本 |
|---|---|---|---|---|
| `BookRoom` | `bookroom-library` | `BookRoom/.agents/skills/bookroom-library/` | 通过 `/api/v1` 登录、搜索、上传/URL 导入、查看作品/书单、统计、探活元数据源与签发设备密钥（含 Python UA / `409` / `?v=&w=320` / 删除确认守卫） | `scripts/bookroom_api.sh`、`references/api-cheatsheet.md` |
| `BookRoom` | `bookroom-ops` | `BookRoom/.agents/skills/bookroom-ops/` | 部署与运维 `bookroom serve/import/user/backup`、`BOOKROOM_*` 环境变量、Docker/Caddy（COOP/COEP/`flush_interval -1`/30m）、28 元数据源配置、Readest/KOReader/OPDS 接入 | `references/env-and-clients.md` |
| `bookroom-sdk` | `bookroom-plugin-author` | `bookroom-sdk/.agents/skills/bookroom-plugin-author/` | 基于 `provider.SourcePlugin`、4 种 `AuthMode`、3 级身份键（`ComputeWorkKey`）、`netutil.Policy` 与 `sdkadapter.Register` 开发外部搜索源插件 | `references/plugin-interfaces.md` |
| `bookroom-search` | `bookroom-search-user` | `bookroom-search/.agents/skills/bookroom-search-user/` | 调用 BRS 搜索、解析 `?stream=1` NDJSON 帧（含 `done` 与 `challenge_required`）、配合 BookRoom `import` 下载与 `TailStream`/`206` | `scripts/brs_search.sh`、`references/search-and-explore.md` |
| `bookroom-search` | `bookroom-search-admin` | `bookroom-search/.agents/skills/bookroom-search-admin/` | 使用独立 `ADMIN_API_KEY` + `Idempotency-Key` 巡检总览、管理渠道与替换规则、执行 `?dryRun=true` 缓存清理（零反爬绕过） | `scripts/brs_admin.sh`、`references/admin-endpoints.md` |
| `BookRoom-Reader` | `bookroom-reader-setup` | `BookRoom-Reader/.agents/skills/bookroom-reader-setup/` | 配置与排障 Web（BookRoom 托管）/Tauri/Android/`readest.koplugin`、多源与 AI/TTS 接入、409 冲突、COOP/COEP 与缓存诊断 | `references/troubleshooting-and-sync.md` |

### 开发端 / 维护者（6 个）

| 仓库 | Skill 名称 | 路径 | 适用场景与核心不变量 | 配套资源 / 脚本 |
|---|---|---|---|---|
| `BookRoom` | `bookroom-dev-api-and-db` | `BookRoom/.agents/skills/bookroom-dev-api-and-db/` | `api/openapi.yaml` SSoT、`make generate`、`rc(ctx)` / `apperr`、`internal/model` 零 API 解耦、`arch_test`、goose + `sqlc` + `Tx`/`QueryRead` | `references/openapi-sqlc-patterns.md` |
| `BookRoom` | `bookroom-dev-sync-and-perf` | `BookRoom/.agents/skills/bookroom-dev-sync-and-perf/` | Readest `v0.12.26` 合并规则、`clampFutureMs`、KOSync 防回退、`token_version`/`revoked_jtis`、`listRelevance` 零退化（禁传 `norm_title`）、`BaseProvider`、5 个 Fuzz 目标 | `references/invariants-and-benchmarks.md` |
| `BookRoom` | `bookroom-ecosystem-release` | `BookRoom/.agents/skills/bookroom-ecosystem-release/` | 4 仓协同发布顺序（`sdk` -> `SRV`/`BRS` -> `Reader`）、`../go.work` 与 tagged `go.mod` 切换、跨仓契约与金向量一致性校验 | `scripts/check_ecosystem_parity.sh` |
| `bookroom-sdk` | `bookroom-sdk-dev` | `bookroom-sdk/.agents/skills/bookroom-sdk-dev/` | 零三方依赖、`schema/common.openapi.yaml` + `sync-openapi`、`textnorm/v2` 与 TS 双端一致性、`PreparedQuery` 0-alloc 基准门禁 | `references/contract-and-textnorm.md` |
| `bookroom-search` | `bookroom-search-dev` | `bookroom-search/.agents/skills/bookroom-search-dev/` | ADR `0001` DAG-only `arch_test`、Goja `INV-4.5` 沙盒、流式死线与单条游标、RE2 快路径、`TouchCoalescer` 边界与 3 个 `packager` Fuzz 目标 | `references/sandbox-and-perf-invariants.md` |
| `BookRoom-Reader` | `bookroom-reader-dev` | `BookRoom-Reader/.agents/skills/bookroom-reader-dev/` | `ADR 0009` 上游分叉边界、`generate:api`/`check:api` + `biome.json`、`next build --webpack` (`out/sw.js`)、Worker `WorkGrouper`、Stage 1 TXT 缓存、`library_search.db`、CoverHash/2k LRU | `references/track-a-and-contract-invariants.md` |

## 2. 客户端与 Agent 工具发现与安装指引

各个仓库的技能均直接存放在仓库根级 `.agents/skills/<skill-name>/`，遵循开放 Agent Skills 目录规范与渐进式披露原则（`SKILL.md` 控制在简洁工作流，长表格与参考下沉在 `references/`）。

- **Antigravity (`agy`) / OpenCode / Codex CLI**：
  - 打开任意对应仓库根目录即**自动发现**该仓 `.agents/skills/*/SKILL.md` 与 `AGENTS.md`。
  - 若需跨项目全局复用（如只在一个目录工作却要调用其他仓的运维/消费端技能），可按需软链或复制到工具全局目录：
    ```bash
    # 例如在 Antigravity / Codex 全局目录挂载（按目标 CLI 的 skills 目录调整）
    mkdir -p ~/.gemini/config/skills
    ln -s /root/Coding/apps/BookRoom/.agents/skills/bookroom-library ~/.gemini/config/skills/bookroom-library
    ```
- **Claude Code**：
  - Claude Code 原生读取仓库根 `AGENTS.md` / `CLAUDE.md`（注意：修改 `BookRoom-Reader` 时请勿修改上游 `apps/readest-app/CLAUDE.md` 或 `.claude/`，仅使用根级 `BookRoom-Reader/AGENTS.md` 与 `BookRoom-Reader/.agents/skills/`）。如需在 Claude Code 中以项目插件/技能形式引用，可将所需 `.agents/skills/<name>` 链接至你的 `.claude/skills/`：
    ```bash
    mkdir -p .claude/skills
    ln -s ../../.agents/skills/bookroom-library .claude/skills/bookroom-library
    ```
- **Cursor**：
  - Cursor 支持 `.agents/skills/`（Agent Skills）及项目根 `AGENTS.md` 自动加载，无需额外复制即可直接在 workspace 内触发对应技能。

## 3. 安全与实证约定

- **零明文凭据**：所有技能示例与脚本仅通过环境变量读取凭据（`BOOKROOM_URL` / `BOOKROOM_TOKEN` / `BOOKROOM_PASSWORD`、`BRS_URL` / `BRS_TOKEN` / `BRS_ADMIN_KEY`），严禁将真实 Token、密码或私网地址写入技能文件或提交历史。
- **脚本先验**：运行配套脚本前可先执行 `bash -n <script>.sh` 与 `<script>.sh --help` 检查参数与环境依赖；涉及高风险 `DELETE` 或不可逆写操作时务必先向用户二次确认目标 ID 与范围。
