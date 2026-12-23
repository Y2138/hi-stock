# hi-stock · 本地 A 股研究工作台

> 本分支的 [2.0 系统 PRD](docs/product/README.md) 描述下一阶段设计，不代表已经实现。要使用当前功能，请从下文开始；原产品与运维资料见[基线归档](docs/archive/baseline-5c652c8/README.md)。

hi-stock 把市场数据、多个研究 Agent 的判断和后续行情放在同一条时间线上。用它回答三个问题：**今天的市场发生了什么变化？下一交易日哪些标的值得等？之前的判断在哪些条件下失效了？** 它辅助研究和复核，不连接券商自动下单。

[本机工作台](http://127.0.0.1:8899/) · [快速启动](#本机启动) · [部署与运维](#部署与运维) · [产品文档](docs/README.md) · [维护规范](AGENTS.md)

> 本文描述仓库当前可运行的实现。模型、提示词版本、任务绑定、订阅及研究历史属于本机实例，克隆代码不会取得这些数据。服务没有登录鉴权，只能在本机使用；启用远端模型或通知后，对应研究材料会经配置的渠道处理。

## 一次研究如何完成

| 场景 | 从哪里开始 | 重点看什么 |
| --- | --- | --- |
| 今天怎么看 | [首页](http://127.0.0.1:8899/) → [大盘结论](http://127.0.0.1:8899/expectation) | 区分盘后预期、盘前调整、盘中剩余时段和盘后复盘。四个重点指数分别给情景、触发与失效，盘中可对照同一时段历史分布。 |
| 明天等什么 | [板块分析](http://127.0.0.1:8899/sectors) | 趋势派可从全市场量价线索反查行业，筹码、情绪派独立研究。主审对比去重候选，新盘后最多选五只，允许空选。质量与进场推荐度分开，缺强压力或风险位不算盈亏比。 |
| 已关注的股票到位了吗 | [关注池](http://127.0.0.1:8899/pool) → [买点检查](http://127.0.0.1:8899/entry) | 按来源对照原计划、复核、续计划和检查报价。进入区间不代表信号成立，过期计划不是现在的买点。 |
| 研究一家企业或一条产业链 | [价值研究](http://127.0.0.1:8899/value)、[自选研究](http://127.0.0.1:8899/watch)、[主题研究](http://127.0.0.1:8899/topics) | 从同业财务、公告、消息与商品价格理解 A 股公司的收入、成本、利润和反证。缺数据不等于没有变化。 |
| 查一份结论的来历 | [执行记录](http://127.0.0.1:8899/task-runs) → [经验管理](http://127.0.0.1:8899/experiences) | 用运行号核对行情时点、适用日、模型、分支回执和数据缺口；区分待核提案与已生效经验。 |

例如，盘后先看次日观察区与放弃条件；次日盘中再用同一来源的检查核对价格、量能和同行。如果高开已越过上沿，不能把昨日的计划价当成今日可成交价。盘后回看时只用原判断发布之后的可观察行情。

## 系统边界

- **数据**：行情和基础资料按数据源采集。日线、分时、快照的覆盖并不相同；交易日、行情时间、系统获得数据的时间和报告发布时间各有含义。历史模式与冻结回放不得拿今天的资料补昨天的结论。
- **执行**：Go 服务负责调度、冻结事实与配置、授权工具、校验回执及发布。模型可按任务补证；相似日、回踩召回和强压力等已有专用计算。当前没有向任务模型开放任意 SQL 或主机脚本执行。盘后复盘、经验提炼仍有独立任务。
- **生效**：手动试跑、原号续跑和正式定时批次不是一回事。手动板块分析不自动入池。正式精选仍受每日新增额度约束。飞书与邮件按订阅投递，任务成功和发送成功分别查验。
- **模型**：在[模型设置](http://127.0.0.1:8899/manage?tab=settings)配置供应商、协议和凭据，再到 [Agent 管理](http://127.0.0.1:8899/manage)检查每个角色的版本、工具和模型。更换默认模型不会改写已有绑定。连通成功不代表长上下文、工具调用和结构化提交都可靠，先跑一份小任务。

## 目录结构

| 路径 | 职责 |
| --- | --- |
| `backend/cmd/server/` | Go 主服务入口（HTTP API、SPA 静态托管、内置 Cron 调度与 `-check` 预检） |
| `backend/cmd/migrate-pg/` | 历史 PostgreSQL → DuckDB / SQLite / Zstd 一次性离线迁移工具 |
| `backend/cmd/verify-parity/` | 接口回归与延迟对照验证工具 |
| `backend/internal/storage/` | DuckDB 存市场事实，SQLite WAL 存配置与业务记录，Zstd 存内容寻址的大块载荷 |
| `backend/internal/executor/` | 大盘、板块、价值、主题、自选、买点与复核等领域任务，管理冻结输入、证据与发布 |
| `backend/internal/indicators/` | 向量化技术指标（MA / MACD / RSI14）与五维股性现算引擎 |
| `backend/internal/api/` | `market`、`workbench`、`ops` 全部领域 HTTP 路由 |
| `backend/internal/datasource/` | 扶摇 / 金十行情与消息采集 |
| `backend/internal/llm/` | 精简 Agent Tool Loop 与 OpenAI / Anthropic 兼容客户端 |
| `backend/internal/scheduler/` | 定时任务排程、单飞执行与飞书 / 邮件通知 |
| `web/` | Vue 3 + Vite + TypeScript 工作台前端（开发构建到 `web/dist/`，正式发布到 `backend/public/app/`） |
| `scripts/` | 8899 预检、构建、热切换与监视脚本（`workbench-8899.sh`） |
| `docs/` | 产品需求、策略口径与运维说明 |
| `specs/` | Specz 工程账本与设计评审 |

运行时唯一事实源是 `backend/data/`。外部维护工具从[本机只读接口](docs/agent-data-guide.md)核查，不直接打开正在使用的数据库。业务变更经领域服务完成。

## 本机启动

需要 Go 1.26+（含 C 编译器，因 `duckdb-go` 使用 CGO）和 Node.js 22+（用于构建前端）。无需安装或运行 PostgreSQL。所有命令在仓库根目录执行：

```bash
npm ci
npm start
```

访问[工作台](http://127.0.0.1:8899/)。首次在空数据目录启动时会自动初始化 `backend/data/` 下的 `market.duckdb`、`oltp.db` 和 `blobs/`。模型与行情凭据在工作台设置页维护并保存在 `oltp.db` 中。首次建库不等于同步市场数据，见下面的初始化步骤。

### 新机器初始化与中断续跑

无需复制他人的数据目录、账号或密钥。首次启动使用不存在或完全空的目录；若只有单库文件、残留 WAL 或不明内容，先核实路径和备份，**不要删除原库重试**。`-check` 保持只读。以下命令在仓库根目录串行运行，只连接本机 8899，不会开启全量调度。

```bash
npm run data:init                     # 默认只读：检查凭据状态、目录、行情、财报进度
# 在设置页配置自己的扶摇凭据后：
npm run data:init -- catalog          # 缺任务时注册基础定义；目录或日历为空时触发并等待同步
# 设置本机业务默认模型后：
npm run data:init -- agents           # 创建缺少的预置身份，检查可用性和任务绑定，不代替人工启用
npm run data:init -- history 1        # 先跑一批，最多5只，每只最多16期
npm run data:init -- history 10       # 核实配额后续跑10批；一次最多100批，Ctrl+C 后先查进度
npm run data:init -- reports 2026-10-19 # 替换为目标自然日，仅定期报告目录，非全部公告
npm run data:init -- daily 2026-10-19   # 该日未匹配的定期报告最多5只，按需重复
```

`history_after` 来自服务端初始化回执，不是终端文件；定向修复不会推进游标。限流、授权或整股请求失败时暂停且不越过失败批；单期缺项可能推进游标，按回执 `gaps` 定向修复。`remaining_to_scan=0` 仅表示本次目录顺序已扫完，不代表新股已有16期或以后新增的低代码股票已补齐。对比 `stocks_with_16_periods` 和缺口回执。命令不代替行情、板块成分或模型配置：在工作台任务页按需运行「板块成分」及最近已收盘交易日的「股票/指数/板块日线与 30 分钟线」，核查数据覆盖后再启用所需调度和配置 Agent。无需用本机数据库作为 Git 资产。

`agents` 复用工作台预置入口。新建便宜与预期派、企业质量派、A 股价值派时同时写入各自的 1.2.2 板块研究流程；用预置键匹配，不依赖另一台机器的 ID。现有身份不强制迁移，不覆盖自定义任务正文。若曾在没有模型时创建身份，请在 Agent 页检查模型版本。`present` 表示已创建，`ready` 表示可运行，`bound` 表示已绑定对应任务（未拆分时查板块，拆分后价值派查独立价值研究）。此命令不会自动拆分或复制其他机器的个人配置、经验、模型凭据或历史报告。

## 开发验证

首次验收建议按「设置凭据 → 目录和交易日历 → 行情与板块成分 → 检查 Agent 绑定 → 手动分析 → 查看回执」进行。若没有候选，先区分确实空选、行情不足、分支失败和主审未完成。模型网关在本机时，定时任务运行期间也要保证网关在线。

```bash
npm run backend:test     # Go 全量单元测试（-race）
npm run typecheck        # 前端 vue-tsc 类型检查
npm run web:build        # 前端验收构建（输出到 web/dist/，不覆盖线上静态目录）
npm test                 # 前端 Vitest 单元测试
```

测试与业务代码同目录维护（Go 为 `*_test.go`，前端为 `*.test.ts`）。真实业务验收统一通过 `http://127.0.0.1:8899/` 正常入口及 `backend/data/` 执行。

## 部署与运维

### 本机仓库内运行

| 命令 | 用途 |
| --- | --- |
| `npm start` | 全量编译前后端、预检并平滑重启 8899；**若有在途任务（`running`/`prechecking`）默认阻止重启**，避免误杀 |
| `npm run reload:web` | **仅热更新前端静态产物**（不重启 Go 进程，零停机、不中断在途任务） |
| `npm run reload:wait` | 全量编译后，等待所有在途任务自然结束再自动重启 8899 |
| `npm run reload:force` | 强制中断在途任务并立即重启 8899（仅紧急排查时使用） |
| `npm run workbench:status` | 查看监听 PID、健康状态、引擎版本、静态产物与数据体积 |
| `npm run workbench:preflight` | 只读预检数据目录与前端产物（不启动服务） |
| `npm run workbench:watch` | 监听 `backend/` 与 `web/src/` 变化并自动热更新 |

`npm start` 由 [workbench-8899.sh](scripts/workbench-8899.sh) 驱动：先编译新二进制与候选前端并执行只读预检，在停旧进程前会检查 8899 是否存在 `running` / `prechecking` 任务；改前端样式或页面时优先使用 `npm run reload:web`，改后端且有任务在跑时使用 `npm run reload:wait`。运行日志与上一份前端产物备份保存在 `.build/workbench-8899/`。详见[启动预检](docs/archive/baseline-5c652c8/ops/工作台启动预检.md)与[配置与运行口径](docs/archive/baseline-5c652c8/ops/配置与运行口径.md)。

### 独立单二进制部署（无源码 / 无 Node 运行时）

Go 单二进制提供 API、定时调度和 Vue 3 静态资源托管。运行期不依赖 Node.js、Go 工具链或外部数据库，静态资源和数据目录独立于二进制。详细步骤见[部署手册](DEPLOY.md)。

1. 编译产物：`npm run web:build:prod && npm run backend:build`
2. 复制同架构的 `backend/bin/hi-stock-server` 和 `backend/public/app/`。新实例使用空数据目录；迁入已有数据时使用停服后取得的成套备份，不复制在线库文件。
3. 直接运行（可交由 `launchd` / `systemd` 托管）：
   ```bash
   ./hi-stock-server \
     -addr 127.0.0.1:8899 \
     -data /path/to/data \
     -static /path/to/app \
     -cron=true
   ```

### 容器部署

单容器内置 Go 二进制与前端静态产物，通过卷挂载本机 `./backend/data:/app/data`，不依赖外部数据库容器；宿主端口强制绑定 `127.0.0.1:8899`。同一时间只运行宿主机进程或容器之一（DuckDB 单写进程限制）。

```bash
docker compose build app
docker compose up -d app
```

### 数据迁移与备份

- 历史 PostgreSQL 迁入：如需从旧 `stock` 库一次性只读导出，可执行：
  ```bash
  cd backend && go build -o bin/migrate-pg ./cmd/migrate-pg
  ./bin/migrate-pg -env ../.env.local -out ./data -skip-bench
  ```
- 冷备份与迁移：先停服务，将整个 `backend/data/`（`market.duckdb`、`oltp.db`、`blobs/` 必须成套保存）打包备份；热备份可通过系统内置卷快照接口触发。也可用脚本完成打包、校验与还原：
  ```bash
  scripts/duckdb-snapshot.sh backup                      # 停服后打包到 private-backups/duckdb-snapshots/
  scripts/duckdb-snapshot.sh verify <包路径>              # 校验 sha256 与三件套完整性
  scripts/duckdb-snapshot.sh restore <包路径>             # 还原（覆盖，需确认）
  ```
- 反向迁移：仓库只提供 PG → DuckDB 单向工具，没有 DuckDB 写回 PG 的程序。pg 历史现场保留在 `private-backups/唯一备份/`，DuckDB 反向迁移以 `backend/data/` 整包为源。完整口径见[反向迁移与备份](docs/archive/baseline-5c652c8/ops/反向迁移与备份.md)。
- 安全与 Git 边界：服务无认证，宿主机默认强制仅允许监听 `127.0.0.1`。不要把 `.env.local`、`backend/data/`、`backend/bin/`、`backend/public/app/`、私有备份或运行日志提交到 Git。详见[维护规范](AGENTS.md)。
