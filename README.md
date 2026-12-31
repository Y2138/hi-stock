<div align="center">

# hi-stock

**本地优先的 A 股多 Agent 投资研究工作台**

把市场事实、多派系独立研究、隔离计算校验与事后复盘放进同一条时间线，辅助决策与复核（不连接券商自动下单）。

![Go 1.26](https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white)
![Vue 3](https://img.shields.io/badge/Vue-3-4FC08D?style=flat-square&logo=vue.js&logoColor=white)
![TypeScript](https://img.shields.io/badge/TypeScript-5.8-3178C6?style=flat-square&logo=typescript&logoColor=white)
![DuckDB + SQLite](https://img.shields.io/badge/Storage-DuckDB_%2B_SQLite_WAL-FFF000?style=flat-square)
![Local-First](https://img.shields.io/badge/Mode-Local--First-222222?style=flat-square)

[核心特性](#核心特性) · [功能全景](#功能全景) · [系统架构](#系统架构) · [快速开始](#快速开始) · [部署与运维](#部署与运维) · [项目结构与开发](#项目结构与开发) · [相关文档](#相关文档)

</div>

hi-stock 围绕三个核心问题组织每天的研究：**今天的市场发生了什么变化？下一交易日哪些标的值得等？之前的判断在哪些条件下失效了？**

## 核心特性

- **单二进制、零外部数据库**：后端为 Go 单二进制，内置 DuckDB（列存行情与市场事实）+ SQLite WAL（配置与业务记录）+ Zstd 块存储（内容寻址大块载荷），托管 Vue 3 前端静态资源，无需安装或运维 PostgreSQL。
- **时点冻结、杜绝未来函数**：行情时间、入库时间与披露时间严格区分；历史回放与研究复核只读取截止时刻之前可见的数据切片，不用后续数据回填昨日结论。
- **多派系独立研究**：板块分析支持趋势、筹码、情绪三派独立取证、各自精选 0–2 只并产出介入区间、止损、强压力与反证（允许空选）；支持按原截止时点针对单派重新分析（非纯回放），保留历史归档。
- **沙箱隔离计算与数值复核**：在支持系统沙箱的 macOS 上，Agent 可在隔离 DuckDB 进程中执行动态 SQL 分析与引用复核（单次上限 8 秒、单分支累计 45 秒、最多 12 次计算、512 MiB 采样 RSS 保护，可通过 `HISTOCK_DISABLE_ISOLATED=1` 关闭）；其他平台自动降级为跳过动态计算工具、保留常规业务工具。
- **盘中价位追踪与周期研究**：首页驾驶舱聚合四指数分时、市场广度、量能节奏与盘中价位徽章（已入区间 / 越区不追 / 低于区间 / 破止损位）；周期研究结合公开产业数据采集、缺口智能补采、商品主连与期限结构输出量化指标。
- **本地优先与隐私边界**：API Key 与模型凭据仅保存在本机 `oltp.db`，接口只返回配置状态；服务无内建登录鉴权，默认强制绑定 `127.0.0.1`。

## 功能全景

工作台按三条导航分区组织（明暗双主题切换，遵循 [DESIGN.md](DESIGN.md)）：

### 研究工作区

| 页面 | 路由 | 主要用途 |
| --- | --- | --- |
| 首页驾驶舱 | `/` | 聚合四指数分时、市场广度与量能节奏、涨跌停/炸板、板块强弱、三派精选、我的自选、重点消息与商品主连；支持按日期回看。 |
| 大盘结论 | `/expectation` | 区分盘后预期、盘前调整、盘中剩余时段与盘后复盘；输出情景、路径、触发与失效条件，支持盘中同槽位分布对照。 |
| 板块分析 | `/sectors` | 趋势、筹码、情绪三派独立研究并横向对比，产出介入区间、止损与强压力；支持单派按原截止重跑与回执核对。 |
| 价值研究 | `/value` | 围绕同业财务、定期报告、经营假设与反证做长期研究，支持记录下一披露窗口。 |
| 自选研究 | `/watch` | 围绕个人自选列表跟踪基本面、公告与价位变化；缺数据显式标注，不当作无变化。 |
| 周期研究 | `/topics` | 覆盖 12 个周期行业，结合固定产业数据采集、缺口智能补采、商品主连与期限结构跟踪供需与利润传导。 |

### 市场数据

| 页面 | 路由 | 主要用途 |
| --- | --- | --- |
| 市场结构 | `/structure` | 查看行业与概念轮动、涨跌停梯队与市场宽度变化。 |
| 期货 | `/futures` | 跟踪主力期货合约、品种走势与仓单变化。 |
| 市场消息 | `/news` | 汇总盘前与盘中消息、影响偏向与来源核验状态。 |

### 控制面

| 页面 | 路由 | 主要用途 |
| --- | --- | --- |
| 定时任务 | `/tasks` | 管理行情同步、目录日历与定时分析任务，区分手动试跑与正式定时批次。 |
| 实时任务 | `/realtime-tasks` | 查看与控制盘中实时采集与高频跟踪任务。 |
| 执行记录 | `/task-runs` | 按运行号追溯行情时点、适用日、模型、工具回执、耗时与数据缺口。 |
| 经验管理 | `/experiences` | 维护待核、生效与已撤回的研究经验。 |
| 设置 · Agent | `/manage` | 配置 LLM 供应商与默认模型、行情数据源与通知凭据，管理各角色版本、工具权限与模型绑定。 |

> 说明：早期的持仓/账户、关注池（`/pool`）与买点检查（`/entry`）模块已下线，当前版本只围绕自选列表与首页驾驶舱开展研究。

## 系统架构

```mermaid
flowchart TB
  subgraph Client["浏览器 / 本地只读客户端"]
    UI["Vue 3 + TypeScript SPA<br/>(ECharts 6 · Reka UI · Tailwind 4)"]
    Guide["本机 Agent 只读查询<br/>(/api/workbench · /api/agent)"]
  end

  subgraph Server["hi-stock-server (Go 1.26 单二进制 · 127.0.0.1:8899)"]
    API["HTTP API & 静态托管"]
    Sched["内置调度器 & 通知<br/>(飞书 / 邮件)"]
    Exec["领域执行器<br/>(大盘 · 板块 · 价值 · 自选 · 周期 · 复盘)"]
    Loop["LLM Agent Tool Loop<br/>(OpenAI / Anthropic 兼容协议)"]
    Ind["技术指标与周期计算引擎"]
    Sandbox["隔离 SQL 计算沙箱<br/>(macOS · 8s/次 · 45s/派 · 512 MiB)"]
  end

  subgraph Store["运行时数据目录 backend/data/"]
    Duck["market.duckdb<br/>(行情 · 板块 · 期货 · 财务 · 估值)"]
    SQLite["oltp.db (SQLite WAL)<br/>(任务 · Agent · 凭据 · 研究记录)"]
    Blobs["blobs/ (Zstd)<br/>(内容寻址大块载荷)"]
  end

  Ext["外部数据源 & 模型网关<br/>(扶摇 / 金十 / 自定义 LLM)"]

  UI --> API
  Guide --> API
  API --> Exec
  API --> Store
  Sched --> Exec
  Exec --> Loop
  Exec --> Ind
  Loop --> Sandbox
  Exec --> Store
  Exec --> Ext
  Loop --> Ext
```

## 快速开始

### 环境要求

- Go 1.26+ 与 C 编译器（`duckdb-go` 依赖 CGO；macOS 需 Xcode Command Line Tools，Linux 需 `gcc` 或 `clang`）
- Node.js 22+ 与 npm（用于构建前端静态资源）
- 无需安装或运行 PostgreSQL

### 本机启动

```bash
git clone https://github.com/Y2138/hi-stock.git
cd hi-stock
npm ci
npm start
```

打开 `http://127.0.0.1:8899/`：

1. 首次在空数据目录启动时，服务会自动初始化 `backend/data/` 下的 `market.duckdb`、`oltp.db` 与 `blobs/`。
2. 前往「设置 · Agent」（`/manage`）配置 LLM 供应商/默认模型以及扶摇行情 API Key。凭据仅写入本机 `oltp.db`，不进入仓库配置。
3. 克隆代码不包含模型配置、提示词版本、任务绑定或历史研究数据；建库不等于已同步行情，请继续执行下面的初始化步骤。

### 新机器初始化与中断续跑

首次启动使用不存在或完全空的目录；如果目录中已有单库文件、残留 WAL 或不明内容，请先核实路径与备份，不要直接删除原库重试。`-check` 始终保持只读。

以下命令在仓库根目录串行运行，只连接本机 8899，不会开启全量定时调度：

```bash
npm run data:init                       # 默认只读：检查凭据状态、目录、行情与财报进度
# 在设置页配置扶摇凭据后：
npm run data:init -- catalog            # 注册基础任务；目录或交易日历为空时触发并等待同步
# 在设置页配置默认模型后：
npm run data:init -- agents             # 创建缺少的预置 Agent 身份，检查可用性与任务绑定
npm run data:init -- history 1          # 财报历史初始化：先跑 1 批（最多 5 只，每只最多 16 期）
npm run data:init -- history 10         # 核实配额后续跑 10 批（单次上限 100 批，可 Ctrl+C 中断续跑）
npm run data:init -- reports 2026-10-19 # 同步指定自然日的定期报告目录（非全部公告）
npm run data:init -- daily 2026-10-19   # 补齐该日未匹配的定期报告（每次最多 5 只，可重复执行）
```

- 断点游标由服务端初始化回执持久化维护，定向修复不会推进游标。遇到限流、授权异常或整股失败时脚本会暂停，不越过失败批；单期缺项按回执 `gaps` 定向补齐。
- `remaining_to_scan=0` 仅代表当前目录顺序扫完，不代表新股已有完整 16 期财报；请结合 `stocks_with_16_periods` 与缺口回执判断覆盖率。
- `agents` 只补建缺少的预置身份，不覆盖自定义任务正文或个人绑定；模型连通后请先手动试跑小任务，确认长上下文、工具调用和结构化提交正常。
- 该脚本不替代行情和板块成分同步：请在「定时任务」（`/tasks`）按需运行「板块成分」及最近已收盘交易日的日线与 30 分钟线，再开启需要的调度。

## 部署与运维

### 本机仓库内运行

| 命令 | 用途 |
| --- | --- |
| `npm start` | 编译前后端、执行 `-check` 预检并平滑重启 8899；检测到在途任务（`running`/`prechecking`）时默认阻止重启 |
| `npm run reload:web` | 仅热更新前端静态产物（零停机、不中断在途任务） |
| `npm run reload:wait` | 编译后等待所有在途任务自然结束，再自动重启 8899 |
| `npm run reload:force` | 强制中断在途任务并立即重启 8899（仅紧急排查使用） |
| `npm run workbench:status` | 查看监听 PID、健康状态、引擎版本、静态产物与数据体积 |
| `npm run workbench:preflight` | 只读预检数据目录与前端产物（不启动服务） |
| `npm run workbench:watch` | 监听 `backend/` 与 `web/src/` 变更并自动热更新 |

以上脚本由 [workbench-8899.sh](scripts/workbench-8899.sh) 驱动，可通过环境变量 `HISTOCK_DATA_DIR` 指定数据目录；运行日志与上一份前端产物备份位于 `.build/workbench-8899/`。

### 独立单二进制部署

运行期不依赖 Node.js、Go 工具链或外部数据库：

1. 编译产物：`npm run web:build:prod && npm run backend:build`
2. 复制同架构的 `backend/bin/hi-stock-server` 与 `backend/public/app/` 到目标机器。
3. 预检并启动（可交由 `launchd` / `systemd` 托管）：

```bash
./hi-stock-server -check -data /path/to/data -static /path/to/app
./hi-stock-server -addr 127.0.0.1:8899 -data /path/to/data -static /path/to/app -cron=true
```

完整参数、环境变量与只读模式见 [DEPLOY.md](DEPLOY.md)。

### Docker Compose 单容器部署

单容器内置 Go 二进制与前端静态资源，挂载 `./backend/data:/app/data`，宿主端口绑定 `127.0.0.1:8899`：

```bash
docker compose build app
docker compose up -d app
```

> 因 DuckDB 单写进程锁限制，同一时间只能运行宿主机进程或容器之一，不要同时指向同一份数据目录。

### 备份、迁移与安全边界

- **冷备份与还原**：先停服务，成套备份 `backend/data/` 三件套（`market.duckdb`、`oltp.db`、`blobs/`）：
  ```bash
  scripts/duckdb-snapshot.sh backup          # 停服后打包到 private-backups/duckdb-snapshots/
  scripts/duckdb-snapshot.sh verify <包路径>  # 校验 sha256 与三件套完整性
  scripts/duckdb-snapshot.sh restore <包路径> # 还原（会覆盖现有数据，操作前需确认）
  ```
- **历史 PostgreSQL 单向迁移**：仓库仅保留 `backend/cmd/migrate-pg` 一次性只读导出工具，不支持从 DuckDB 写回 PostgreSQL。
- **只读检查**：服务运行期间不要直接用 `duckdb` CLI 打开 `market.duckdb`；请使用 `./backend/bin/hi-stock-server -check` 或通过 8899 只读接口读取（见 [docs/agent-data-guide.md](docs/agent-data-guide.md)）。
- **安全与 Git 边界**：服务无登录鉴权，默认仅监听 `127.0.0.1`。不要将 `.env.local`、`backend/data/`、`backend/bin/`、`backend/public/app/`、`web/dist/`、日志或私有备份提交到 Git。

## 项目结构与开发

| 路径 | 职责 |
| --- | --- |
| `backend/cmd/server/` | Go 主服务入口（HTTP API、SPA 静态托管、内置调度与 `-check` 预检） |
| `backend/cmd/migrate-pg/` | 历史 PostgreSQL → DuckDB / SQLite / Zstd 一次性迁移工具 |
| `backend/cmd/verify-parity/` | 接口回归与延迟对照工具 |
| `backend/internal/storage/` | DuckDB、SQLite WAL、Zstd 块存储与 Schema 初始化 |
| `backend/internal/executor/` | 大盘、板块、价值、自选、周期与复盘等领域执行器 |
| `backend/internal/research/` | 隔离 SQL 计算沙箱、引用复核、评测与研究基线工具 |
| `backend/internal/indicators/` | 向量化技术指标与周期量化计算引擎 |
| `backend/internal/api/` | `market`、`workbench`、`ops` 领域 HTTP 路由 |
| `backend/internal/datasource/` | 扶摇 / 金十等行情与消息数据源采集 |
| `backend/internal/llm/` | 精简 Agent Tool Loop 与 OpenAI / Anthropic 兼容客户端 |
| `backend/internal/scheduler/` | 定时任务排程、单飞执行与飞书 / 邮件通知 |
| `backend/internal/httpserver/` | JSON / 错误响应封装与 SPA 静态托管 |
| `web/` | Vue 3 + Vite + TypeScript 工作台前端（开发构建至 `web/dist/`，正式发布至 `backend/public/app/`） |
| `scripts/` | 8899 构建热切换（`workbench-8899.sh`）、初始化（`data-init.mjs`）与备份脚本（`duckdb-snapshot.sh`） |
| `docs/` | 产品 PRD、Agent 数据访问指南与基线归档 |
| `specs/` | Specz 工程账本与评审说明 |

常用开发与验证命令：

```bash
npm run backend:test   # Go 全量单元测试（-race）
npm run typecheck      # 前端 vue-tsc 类型检查
npm test               # 前端 Vitest 单元测试
npm run web:build      # 前端验收构建（输出到 web/dist/，不覆盖线上目录）
```

## 相关文档

- [DESIGN.md](DESIGN.md) — 跨页 UI 规范与明暗双主题契约
- [DEPLOY.md](DEPLOY.md) — 独立部署、参数、环境变量与排障手册
- [docs/README.md](docs/README.md) — 文档总入口（含基线历史归档）
- [docs/product/README.md](docs/product/README.md) — 2.0 自主研究与持续纠偏系统 PRD
- [docs/agent-data-guide.md](docs/agent-data-guide.md) — 本机 Agent 只读数据访问指南
- [AGENTS.md](AGENTS.md) — 仓库维护规范与开发边界

## 免责声明

本项目仅供个人学习、技术交流与投资研究辅助使用，不构成任何投资建议、收益承诺或证券交易指令。市场有风险，决策须独立判断并自担风险；使用远端模型或通知渠道时，请注意对应研究材料的外发范围与数据合规要求。
