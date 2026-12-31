<p align="center">
  <img src="cmd/smashmem-desktop/assets/dock_icon.png" alt="SmashMem" width="112" height="112" />
</p>

<h1 align="center">SmashMem</h1>

<p align="center">
  <a href="README.md">English</a> · 中文
</p>

<p align="center">
  面向 macOS 的本地编程 Agent 图记忆工作台——在后台无侵入采集本地 Agent 会话，以依赖闭包校验沉淀项目决策，并通过桌面端、TUI、CLI、HTTP 与 MCP 提供精确记忆召回。
</p>

## 工作原理

多数 Agent 记忆工具要么在每轮对话硬塞冗长上下文，要么把历史切成扁平向量片段，无法判断一条旧结论是否已被推翻或撤回。SmashMem 不侵入 Agent 主链路，而是基于 PostgreSQL 将本地历史组织为 `D → E → M0` 三层因果图：

- **后台旁路采集**：自动监听 **Claude Code**、**OpenAI Codex**、**Pi**、**Google Antigravity (`agy`)** 与 **Harbor ATIF** 的本地会话目录——核心链路不依赖任何 Agent Hook，也不会在启动时灌入全量 Working Memory。
- **Layer `D`（决策与记忆）**：按项目 `workspace` 隔离的决策、事实、偏好、计划、洞见与操作流程，通过有向语义边（`requires`、`corrects`、`supplements`、`supersedes`、`related`）相连。读取时按 fail-closed 原则校验依赖闭包（`Cl_T`）：有效前置依赖随主结论一并内联；一旦上游依赖损坏或被撤回，则拦截过期结论并写明原因。
- **Layer `E`（执行超图）**：记录会话内的模型推理步、成对的 `tool call` / `tool return`、上下文压缩检查点、回退分支（rewound branches）以及子 Agent 委派链，支撑因果溯源与写入操作前的确定性守卫校验。
- **Layer `M0`（不可变原始记录）**：带 SHA-256 字节区间锚点的无损原始会话文本，直接走 PostgreSQL 全文检索，无需配置向量 Embedding。

## 快速上手

### 1. 启动工作台

启动桌面应用、TUI 或无头守护进程时，SmashMem 会自动在 `~/.smashmem/pgdata` 初始化并拉起托管 PostgreSQL 实例（端口 `14344`），同时在 `127.0.0.1:14343` 提供本地 REST API、交互式接口文档（`/docs`）与 Streamable HTTP MCP 端点（`/mcp`）：

```bash
# 启动原生 macOS 桌面工作台（菜单栏托盘、Diary Graph 与内嵌引擎）
open /Applications/SmashMem.app

# 启动交互式终端界面（守护进程未运行时自动拉起内嵌引擎）
smashmem tui

# 仅运行无界面后台守护进程
smashmem serve
```

### 2. 导入会话、检索记忆与因果溯源

```bash
# 检查守护进程连通性与本地 Agent 会话目录发现状态
smashmem doctor

# 从全部 5 个内置适配器增量导入会话（也可指定单一来源：claude|codex|pi|agy|atif）
smashmem import all --limit 30

# 记录绑定当前项目的决策，并检索经闭包校验的 Layer-D 记忆
smashmem memories add --workspace . --type decision --title "PG16 Closure" --labels smash,pg \
  "Use REPEATABLE READ transactions when reproving dependency closures."
smashmem memories search --workspace . "REPEATABLE READ"

# 检索 Layer-M0 原始会话记录（默认返回 320 字节摘要；传 --verbatim 查看完整轮次）
smashmem m0-search --workspace . "REPEATABLE READ"

# 查看依赖闭包、D -> E -> M0 因果溯源链，以及确定性写入守卫校验
smashmem graph closure <doc_id>
smashmem graph backtrace D:<doc_id>
smashmem guard check --tool restore_snapshot --arg cluster=db1 --ident cluster
```

当 Agent 通过 `smash_recall` 查询 Layer `D` 时，经闭包校验的前置依赖会随结果内联返回（若上游依赖缺失或被撤回，则按 fail-closed 拦截并给出具体原因）：

```text
[smash_recall] 1 memories (workspace=~/Developer/my-repo)
1. mem-1a2b [decision] PG16 Closure (closure:ok, +1 deps)
   Use REPEATABLE READ transactions when reproving dependency closures.
   dep mem-0f9e: Run closure proofs inside read-only PostgreSQL snapshots.
```

### 3. 接入编程 Agent

按你使用的 Agent 运行时选择接入方式。核心 MCP 默认纯按需（pull-only）、零 Hook；可选的 Magpie 与 Pi 集成在首个回合提供有界工作区微简报（`≤ 600 B`，保持第 `2..N` 轮 Prompt Cache 前缀逐字节一致），且在 `smashmemd` 离线时自动 fail-open。

| 客户端 / 运行时 | 安装与接入 | 提供的能力 |
| --- | --- | --- |
| **任意 MCP Agent**（Claude Code、Codex、Antigravity 等） | `smashmem agent install` + `smashmem agent mcp-config`（或 `--mcp-file <path>`） | 将 Agent Skill（[`SKILL.md`](skills/smashmem/SKILL.md)）安装到 `~/.agents/skills/smashmem/`，零 Hook 接入 4 工具 Lite HTTP MCP（`http://127.0.0.1:14343/mcp`）或 stdio MCP（`smashmem mcp`）。 |
| **Magpie**（[`integrations/smashmem`](integrations/smashmem/README.md)） | `magpie plugin add github:pi-dal/SmashMem` 或 `smashmem agent install --magpie` | 在 Magpie MCP Hub 注册 `smashmem__recall/raw/trace/remember`，首轮注入一次工作区微简报（`≤ 600 B`），内置实时命中看板与设置页（`Plugins › SmashMem`），并支持按需开启网关召回与去重会话采集。`--magpie` 默认同步 6 行指引至 Magpie Library Instructions（可用 `--instructions=false` 跳过）。 |
| **Pi**（[`pi-smashmem`](integrations/pi-smashmem/README.md) · [npm](https://www.npmjs.com/package/pi-smashmem)） | `pi install npm:pi-smashmem` | 零依赖轻量扩展，与 `pi-vcc` 互补：首轮工作区微简报（`≤ 600 B`）、4 个 Pi 原生顶层工具（`smash_*`）、压缩后一次性重钉 Layer-D 约束（`≤ 2000 B`，绝不接管 `session_before_compact`）、防抖增量同步，以及针对 `write`/`edit`/写操作 `bash` 的确定性 `WriteGuard` 校验。 |

直连 Lite MCP 的最小配置：

```bash
smashmem agent install
smashmem agent mcp-config
```

输出示例：

```json
{
  "mcpServers": {
    "smashmem": {
      "url": "http://127.0.0.1:14343/mcp"
    }
  }
}
```

## 安装

### 环境要求

- **macOS 13.0+**（Apple Silicon 或 Intel 通用架构，运行 `SmashMem.app` 所需）
- **本地安装 PostgreSQL 16 或 17**（供托管实例 `~/.smashmem/pgdata` 调用 `initdb` 与 `pg_ctl`），或通过 `SMASHMEM_DSN` 指向外部 PostgreSQL 16+ 数据库：

```bash
brew install postgresql@16
```

### 下载预编译 macOS 安装包

前往 [GitHub Releases](https://github.com/pi-dal/SmashMem/releases) 下载已完成 Apple Developer ID 签名与公证（Notarized）的通用安装包：

- **桌面端应用**：解压 `smashmem-desktop-<version>-darwin-universal.zip`，将 `SmashMem.app` 拖入 `/Applications`。
- **CLI 与 MCP 命令行工具**：解压 `smashmem-<version>-darwin-universal.tar.gz` 并放入 `PATH`：

```bash
tar -xzf smashmem-*-darwin-universal.tar.gz
install -m 0755 smashmem ~/.local/bin/smashmem
smashmem version
```

### 从源码构建

源码构建需要 Go `1.27.5` 以及同级目录下的 SMASH 内核仓库（`../SMASH`，详见 [`go.mod`](go.mod)）。开发环境配置与 `mise` 任务请参阅 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 参考手册

### Lite MCP 工具集

`POST http://127.0.0.1:14343/mcp`（HTTP）与 `smashmem mcp`（stdio）默认暴露仅占约 400 schema tokens 的 4 工具 **Lite** 配置。如需完整调试与管理目录，请使用 `/full`（`POST http://127.0.0.1:14343/mcp/full`）或传入 `--full`（`smashmem mcp --full`）。

| 工具名 | 用途 | 主要参数 |
| --- | --- | --- |
| `smash_recall` | 检索或列出 Layer-D 记忆，执行 fail-closed 依赖闭包校验（`Cl_T`）、内联前置依赖，并支持紧凑单行微简报输出 | `query`, `workspace`, `all_workspaces`, `unit_type`, `limit`, `compact` |
| `smash_raw` | 检索 Layer-M0 原始会话记录（默认返回 `320B` 摘要） | `query`, `workspace`, `all_workspaces`, `verbatim`, `exclude_source_id`, `cursor`, `limit` |
| `smash_trace` | 追踪依赖闭包、修订历史、`D → E → M0` 执行溯源、影响半径或回退分支对比 | `target`, `mode` (`closure` \| `history` \| `backtrace` \| `blast_radius` \| `contrasts`), `artifact_id` |
| `smash_remember` | 按工作区新增、关联或撤回持久化 Layer-D 记忆 | `action` (`add` \| `link` \| `withdraw`), `body`, `title`, `unit_type`, `labels`, `workspace`, `doc`, `link_kind`, `dst_doc` |

### 会话导入适配器

| 来源 ID | Agent / 存储格式 | 默认扫描路径 |
| --- | --- | --- |
| `agy` | Google Antigravity（只读 SQLite + Protobuf） | `~/.gemini/antigravity-cli` |
| `atif` | Harbor ATIF-v1.8（JSON / Tree-JSONL） | `~/.smashmem/atif`（或 `$SMASHMEM_ATIF_DIR`） |
| `claude` | Claude Code（JSONL） | `~/.claude/projects/*/*.jsonl` |
| `codex` | OpenAI Codex（JSONL 与 `.jsonl.zst`，含归档会话与压缩检查点） | `~/.codex/sessions/**/*.jsonl[.zst]` 及同级 `archived_sessions` |
| `pi` | Pi Coding Agent（JSONL） | `~/.pi/agent/sessions/**/*.jsonl` |

### CLI 命令速览

全局参数：`--api-url <url>`（默认 `http://127.0.0.1:14343`）、`--json`（`-j`）。

| 命令 | 说明 |
| --- | --- |
| `smashmem tui` | 启动交互式终端工作台（Home、Graph、Memories、Threads、Guard、API） |
| `smashmem serve [--addr] [--watch]` | 运行无头守护进程 `smashmemd`（托管 PG + REST + `/docs` + `/mcp`） |
| `smashmem status` / `doctor` | 查看守护进程状态、PostgreSQL 版本、三层图统计及会话路径检查 |
| `smashmem import [all\|agy\|atif\|claude\|codex\|pi] [--limit N]` | 增量导入本地 Agent 会话 |
| `smashmem memories <list\|search\|add\|show\|history\|link\|withdraw>` | 管理 Layer-D 记忆与有向依赖边（简写：`m`） |
| `smashmem threads <list\|show>` | 列出并查看已导入的 Agent 会话（简写：`t`） |
| `smashmem m0-search [--workspace .] [--verbatim] <query>` | `M0` 原始会话全文检索（支持游标分页，并在 `LIMIT` 前执行可见性过滤） |
| `smashmem graph <layers\|closure\|backtrace\|blast\|drift\|overlays\|edge-types>` | 查询三层图、依赖闭包、覆盖层与内置分析器（简写：`g`） |
| `smashmem backtrace <session_id> <artifact_id>` | 跨上下文压缩与跨子 Agent 的分层 Layer-E 溯源 |
| `smashmem sql "<SELECT ...>"` | 在 `v_active_d` 与 `v_visible_m0` 视图上执行只读闭包 SQL |
| `smashmem guard check --tool <name> [--arg k=v] [--ident k]` | 对写入类工具调用执行确定性 `pledge-guard` 校验 |
| `smashmem working-memory <show\|refresh\|set>` | 查看、刷新或更新每日 Working Memory 简报（简写：`wm`） |
| `smashmem llm <status\|magpie\|use-magpie\|distill\|suggest-links\|feynman\|cleanup-links>` | 可选的 OpenAI 兼容 / Magpie 会话提炼、连边建议、历史回填与连边清理 |
| `smashmem sync <status\|now\|export\|import>` | 通过本地目录 / iCloud 或远程 HTTP 节点同步三层记忆 |
| `smashmem agent <status\|mcp-config\|install>` | 零 Hook Skill 安装、MCP 配置生成及 `--magpie` 集成 |
| `smashmem config <show\|init\|path>` | 查看或初始化 `~/.smashmem/config.json` |
| `smashmem api <routes\|spec\|logs>` | 查看已注册 HTTP 路由、OpenAPI 3.1 规范及本地请求审计日志 |
| `smashmem mcp [--full]` | 直接连接托管或外部 PostgreSQL 运行 stdio MCP JSON-RPC 2.0 服务 |

### HTTP API 与配置

- **交互式 API 文档**：桌面端或 `smashmem serve` 运行期间，浏览器打开 `http://127.0.0.1:14343/docs` 即可调试接口（OpenAPI 3.1 JSON 位于 `http://127.0.0.1:14343/openapi.json`，也可执行 `smashmem api spec`）。
- **配置文件**：默认位于 `~/.smashmem/config.json`（可通过 `SMASHMEM_HOME` 修改根目录）。常用环境变量覆盖项：`SMASHMEM_DSN`（或 `PGSTORE_DSN`）、`SMASHMEM_API_ADDR`、`SMASHMEM_API_URL`、`SMASHMEM_ATIF_DIR`、`SMASHMEM_LLM_BASE_URL`、`SMASHMEM_LLM_API_KEY`、`SMASHMEM_LLM_MODEL`、`SMASHMEM_SYNC_FOLDER`、`SMASHMEM_SYNC_REMOTE_URL`、`SMASHMEM_SYNC_TOKEN`。

## 注意事项与限制

- **桌面端仅支持 macOS**：`SmashMem.app`（`smashmem-desktop`）是基于 MyGo 构建的原生 macOS 13+ 应用（参见 [`PRODUCT.md`](PRODUCT.md)、[`DESIGN.md`](DESIGN.md)）；CLI、TUI、无头服务端与 MCP 服务均为纯 Go 构建（`CGO_ENABLED=0`）。
- **托管 PostgreSQL 工具链发现**：未设置 `SMASHMEM_DSN` 时，托管数据库启动会在 `PATH` 与 Homebrew 标准路径（`postgresql@16` / `postgresql@17`）下查找 `initdb` 与 `pg_ctl`。
- **精确全文检索为主，LLM 提炼可选**：检索底层采用 PostgreSQL `tsvector` GIN 索引而非向量 Embedding；后台 LLM 自动提炼（`llm.enabled`）默认关闭，按需接入 Magpie、OpenAI 或 Ollama 后启用。
- **本地回环信任模型**：`smashmemd` 默认仅监听 `127.0.0.1:14343`，本地 REST / MCP 路由不设鉴权并开启宽松 CORS 以方便本地工具调用；请勿在未加鉴权反向代理的情况下将 `api_addr` 暴露到不可信网络。
- **不支持独立 `go install`**：由于 [`go.mod`](go.mod) 使用了指向 `../SMASH` 的本地 `replace` 路径，`go install github.com/pi-dal/smashmem/...@latest` 无法独立编译；非双仓联调场景请直接下载 [GitHub Releases](https://github.com/pi-dal/SmashMem/releases) 预编译包。

## 参与贡献

源码构建流程、`pm_*` / `sm_*` 表结构分层、四类扩展注册表（`SessionAdapter`、`GraphAnalyzer`、图覆盖层、自定义边类型）、测试校验以及 macOS 签名公证脚本，请参阅 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 开源协议

[MIT](LICENSE) © pi-dal
