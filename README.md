# hi-stock · 资产配置与投资研究工作台

面向 A 股的本地投研工作台，覆盖大盘预期与复盘、板块分析、关注池、自选研究、行情与期货、任务和 Agent 管理。后端采用 Go 单二进制 + DuckDB（列存行情/市场事实）+ SQLite WAL（OLTP 业务数据）+ Zstd 快照块存储，前端为 Vue 3 + Vite。功能说明见[工作台文档](docs/README.md)，独立维护的分析结论见[研究台账](研究台账/README.md)。

## 目录结构

| 路径 | 职责 |
| --- | --- |
| `backend/cmd/server/` | Go 主服务入口（HTTP API、SPA 静态托管、内置 Cron 调度与 `-check` 预检） |
| `backend/cmd/migrate-pg/` | 历史 PostgreSQL → DuckDB / SQLite / Zstd 一次性离线迁移工具 |
| `backend/cmd/verify-parity/` | 接口回归与延迟对照验证工具 |
| `backend/internal/storage/` | 双引擎存储层（DuckDB 14 表、SQLite WAL 79 表、Zstd 内容寻址块存储） |
| `backend/internal/indicators/` | 向量化技术指标（MA / MACD / RSI14）与五维股性现算引擎 |
| `backend/internal/api/` | `market`、`workbench`、`ops` 全部领域 HTTP 路由 |
| `backend/internal/datasource/` | 扶摇 / 金十行情与消息采集 |
| `backend/internal/llm/` | 精简 Agent Tool Loop 与 OpenAI / Anthropic 兼容客户端 |
| `backend/internal/scheduler/` | 定时任务排程、单飞执行与飞书 / 邮件通知 |
| `web/` | Vue 3 + Vite + TypeScript 工作台前端（开发构建到 `web/dist/`，正式发布到 `backend/public/app/`） |
| `scripts/` | 8899 预检、构建、热切换与监视脚本（`workbench-8899.sh`） |
| `docs/` | 产品需求、策略口径与运维说明 |
| `specs/` | Specz 工程账本与设计评审 |
| `研究台账/` | 独立维护的研究结论、图表与评分历史 |

> 原 Node.js + PostgreSQL 后端代码完整保留在远端分支 `backup/nodejs-pg-backend`。

## 本机启动

需要 Go 1.26+（含 C 编译器，因 `duckdb-go` 使用 CGO）和 Node.js 22+（用于构建前端）。无需安装或运行 PostgreSQL。所有命令在仓库根目录执行：

```bash
npm ci
npm start
```

访问[工作台](http://127.0.0.1:8899/)。首次在空数据目录启动时会自动初始化 `backend/data/` 下的 `market.duckdb`、`oltp.db` 和 `blobs/`。模型与行情凭据在工作台设置页维护并保存在 `oltp.db` 中。

## 开发验证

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

`npm start` 由 [workbench-8899.sh](scripts/workbench-8899.sh) 驱动：先编译新二进制与候选前端并执行只读预检，在停旧进程前会检查 8899 是否存在 `running` / `prechecking` 任务；改前端样式或页面时优先使用 `npm run reload:web`，改后端且有任务在跑时使用 `npm run reload:wait`。运行日志与上一份前端产物备份保存在 `.build/workbench-8899/`。详见[启动预检](docs/ops/工作台启动预检.md)与[配置与运行口径](docs/ops/配置与运行口径.md)。

### 独立单二进制部署（无源码 / 无 Node 运行时）

运行期仅需 3 项产物，不依赖 Node.js、Go 工具链或外部数据库：

1. 编译产物：`npm run web:build:prod && npm run backend:build`
2. 将同架构的 `backend/bin/hi-stock-server`、`backend/public/app/` 与 `backend/data/` 复制到目标机器。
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
- 反向迁移：仓库只提供 PG → DuckDB 单向工具，没有 DuckDB 写回 PG 的程序。pg 历史现场保留在 `private-backups/唯一备份/`，DuckDB 反向迁移以 `backend/data/` 整包为源。完整口径见[反向迁移与备份](docs/ops/反向迁移与备份.md)。
- 安全与 Git 边界：服务无认证，宿主机默认强制仅允许监听 `127.0.0.1`。不要把 `.env.local`、`backend/data/`、`backend/bin/`、`backend/public/app/`、私有备份或运行日志提交到 Git。详见[维护规范](AGENTS.md)。
