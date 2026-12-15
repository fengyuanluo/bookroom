# BookRoom Agent Skills 总览目录（单仓 5 技能）

BookRoom 采用开放 **Agent Skills**（`SKILL.md` + `references/*.md` + 可执行 `scripts/*.sh`）与仓库级 `AGENTS.md` 双层约定。ADR 0021 之后，跨仓共享 Go SDK 与旧外部聚合搜索仓已归档，当前仓库 `.agents/skills/` 仅维护 **5 个技能**：**使用端 / 运维 2 个**与 **开发端 / 维护者 3 个**。现行契约以本仓 `api/openapi.yaml` 为唯一真相源；客户端 Reader 通过外部契约生成脚本校验零漂移。

## 1. 技能矩阵（5 Skills）

### 使用端 / 运维（2 个）

| Skill 名称 | 路径 | 适用场景与核心能力 | 配套资源 / 脚本 |
|---|---|---|---|
| `bookroom-library` | `.agents/skills/bookroom-library/` | 通过 `/api/v1` 登录、搜索、上传/URL 导入、作品/书单管理、统计、元数据源探活、设备密钥签发与 Legado 发现搜索/导入（含 UA / `409` / `?v=&w=320` / 删除确认守卫） | `scripts/bookroom_api.sh`、`references/api-cheatsheet.md` |
| `bookroom-ops` | `.agents/skills/bookroom-ops/` | 部署与运维 `bookroom serve/import/user/backup`、全部 `BOOKROOM_*` 环境变量、Docker/Caddy（COOP/COEP/`flush_interval -1`/30m）、Legado worker 与 28 元数据源配置、Readest/KOReader/OPDS 接入 | `references/env-and-clients.md` |

### 开发端 / 维护者（3 个）

| Skill 名称 | 路径 | 适用场景与核心不变量 | 配套资源 / 脚本 |
|---|---|---|---|
| `bookroom-dev-api-and-db` | `.agents/skills/bookroom-dev-api-and-db/` | `api/openapi.yaml` 唯一 SSoT、`make generate`、`rc(ctx)` / `apperr`、`internal/model` 零 API 解耦、`arch_test`（ADR 0021 退役依赖与严格 DAG）、goose + `sqlc` + `Tx`/`QueryRead` | `references/openapi-sqlc-patterns.md` |
| `bookroom-dev-sync-and-perf` | `.agents/skills/bookroom-dev-sync-and-perf/` | Readest `v0.12.26` 合并规则、`clampFutureMs`、KOSync 防回退、`token_version`/`revoked_jtis`、`listRelevance` 零退化（禁传 `norm_title`）、`internal/searchrank`、`BaseProvider`、`internal/netutil`、5 个 Fuzz 目标 | `references/invariants-and-benchmarks.md` |
| `bookroom-ecosystem-release` | `.agents/skills/bookroom-ecosystem-release/` | 单仓 OpenAPI 契约发布顺序、生成代码与 Reader TS 契约（`generate-bookroom-contract.mjs --check`）零漂移、金向量 JSON 校验 | `scripts/check_ecosystem_parity.sh` |

## 2. 客户端与 Agent 工具发现与安装指引

各个技能均直接存放在仓库根级 `.agents/skills/<skill-name>/`，遵循开放 Agent Skills 目录规范与渐进式披露原则（`SKILL.md` 控制在简洁工作流，长表格与参考下沉在 `references/`）。

- **Antigravity (`agy`) / OpenCode / Codex CLI**：
  - 打开 BookRoom 仓库根目录即**自动发现** `.agents/skills/*/SKILL.md` 与 `AGENTS.md`。
  - 若需跨项目全局复用，可按需软链或复制到工具全局目录：
    ```bash
    # 例如在 Antigravity / Codex 全局目录挂载（按目标 CLI 的 skills 目录调整）
    mkdir -p ~/.gemini/config/skills
    ln -s "$PWD/.agents/skills/bookroom-library" ~/.gemini/config/skills/bookroom-library
    ```
- **Claude Code**：
  - Claude Code 原生读取仓库根 `AGENTS.md` / `CLAUDE.md`。如需以项目插件/技能形式引用，可将所需 `.agents/skills/<name>` 链接至 `.claude/skills/`：
    ```bash
    mkdir -p .claude/skills
    ln -s ../../.agents/skills/bookroom-library .claude/skills/bookroom-library
    ```
- **Cursor**：
  - Cursor 支持 `.agents/skills/`（Agent Skills）及项目根 `AGENTS.md` 自动加载，无需额外复制即可直接在 workspace 内触发对应技能。

## 3. 安全与实证约定

- **零明文凭据**：所有技能示例与脚本仅通过环境变量读取凭据（`BOOKROOM_URL` / `BOOKROOM_TOKEN` / `BOOKROOM_USER` / `BOOKROOM_PASSWORD`，登录后的 Token 仅存于本地 shell 环境），严禁将真实 Token、密码或私网地址写入技能文件或提交历史。
- **脚本先验**：运行配套脚本前可先执行 `bash -n <script>.sh` 与 `<script>.sh --help` 检查参数与环境依赖；涉及高风险 `DELETE` 或不可逆写操作时务必先向用户二次确认目标 ID 与范围。
- **退役依赖守卫**：技能内不得把已归档共享 SDK、已移除的跨域代理、旧静态托管或旧多源聚合协议当作现行指引；以 `make check-drift` 与 `internal/arch_test.go` 为准。
