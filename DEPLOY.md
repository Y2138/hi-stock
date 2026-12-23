# hi-stock 部署与运维手册

本文档面向本机部署、单二进制发布与容器化运行场景。架构为 Go 单二进制 + DuckDB（列存行情/市场事实）+ SQLite WAL（OLTP 业务库）+ Zstd 块存储 + Vue 3 SPA，无需安装或运行外部 PostgreSQL。

---

## 一、环境要求

| 场景 | 依赖 | 说明 |
| --- | --- | --- |
| 编译与本机仓库内运行 | Go 1.26+（含 C 编译器）、Node.js 22+ | `duckdb-go` 依赖 CGO，macOS 需 Xcode Command Line Tools，Linux 需 `gcc`/`clang` |
| 独立单二进制运行 | 无 Go / 无 Node 运行时 | 仅需同架构二进制 + 前端静态目录 + 数据目录 |
| 容器部署 | Docker + Docker Compose | 单容器内置前后端，卷挂载宿主机数据目录 |

运行时唯一事实源位于 `backend/data/`，必须成套维护：
- `market.duckdb`：列存行情、板块成分、期货、资金、估值与财报事实
- `oltp.db`：SQLite WAL 业务库（任务、Agent、持仓、自选、标的池、研究记录与系统设置）
- `blobs/`：Zstd 内容寻址大块存储

---

## 二、方式一：本机仓库内启动（推荐）

在仓库根目录执行：

```bash
npm ci
npm start
```

启动后访问：`http://127.0.0.1:8899/`。首次在空目录启动会自动初始化 `backend/data/`。

### 常用运维命令

| 命令 | 用途 |
| --- | --- |
| `npm start` | 全量编译前后端、执行 `-check` 预检并平滑重启 8899；若有 `running`/`prechecking` 在途任务默认阻止重启 |
| `npm run reload:web` | 仅热更新前端静态产物（不重启 Go 进程，零停机、不中断在途任务） |
| `npm run reload:wait` | 全量编译后等待所有在途任务自然结束，再自动重启 8899 |
| `npm run reload:force` | 强制中断在途任务并立即重启 8899（仅紧急排查使用） |
| `npm run workbench:status` | 查看监听 PID、健康状态、引擎版本、静态产物与数据体积 |
| `npm run workbench:preflight` | 只读预检数据目录与前端产物（不启动服务） |
| `npm run workbench:watch` | 监听 `backend/` 与 `web/src/` 变更并自动热更新 |

运行日志与上一份前端静态备份保存在 `.build/workbench-8899/`。

---

## 三、方式二：独立单二进制部署（无源码 / 无 Node）

1. 在构建机编译前后端产物：
   ```bash
   npm ci
   npm run web:build:prod
   npm run backend:build
   ```
2. 将以下 3 项复制到目标机器（需与构建机同 OS/架构）：
   - `backend/bin/hi-stock-server`
   - `backend/public/app/`（前端静态产物）
   - `backend/data/`（已有数据目录；首次部署可留空目录由服务自动初始化）
3. 预检并启动：
   ```bash
   # 启动前只读预检
   ./hi-stock-server -check -data /path/to/data -static /path/to/app

   # 正式启动（可交由 systemd 或 launchd 托管）
   ./hi-stock-server \
     -addr 127.0.0.1:8899 \
     -data /path/to/data \
     -static /path/to/app \
     -cron=true
   ```

### 命令行参数与环境变量

| 参数 | 对应环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-addr` | — | `127.0.0.1:8899` | 监听地址，默认强制仅允许环回地址（`127.0.0.1` / `localhost` / `[::1]`） |
| `-data` | `HISTOCK_DATA_DIR` | `backend/data` | 双引擎数据目录 |
| `-static` | `WEB_STATIC_DIR` / `HISTOCK_STATIC_DIR` | `backend/public/app` | 前端 SPA 静态目录 |
| `-cron` | `WORKBENCH_SCHEDULER` | `true` | 是否启用内置定时任务调度器 |
| `-check` | — | `false` | 执行存储与静态产物预检后退出 |

只读运行模式：设置 `WORKBENCH_READONLY=1` 或 `WORKBENCH_MODE=readonly` 可禁止业务写入并自动关闭调度器。

---

## 四、方式三：Docker Compose 单容器部署

单容器内置 Go 二进制与前端静态产物，通过卷挂载宿主机 `./backend/data:/app/data`，宿主端口绑定 `127.0.0.1:8899`：

```bash
docker compose build app
docker compose up -d app
```

查看状态与日志：

```bash
docker compose ps
docker compose logs -f app
```

> 注意：因 DuckDB 单写进程锁限制，同一时间只能运行宿主机进程或 Docker 容器之一，切勿同时指向同一份 `backend/data/`。

---

## 五、首次启动后的配置

1. 打开 `http://127.0.0.1:8899/` 进入工作台「设置」页。
2. 配置 LLM 厂商与默认模型（存入 `oltp.db` 的 `llm_provider`、`llm_model`、`llm_setting`）。
3. 配置扶摇行情 API Key 与飞书/邮件通知凭据（存入 `oltp.db` 的 `system_setting`、`notification_setting`、`email_notification_setting`）。
4. 验证健康检查：
   ```bash
   curl -s http://127.0.0.1:8899/api/health
   ```

凭据仅保存在本地 `oltp.db`，不写入仓库配置文件；查询接口仅返回配置状态，不回传明文密钥。

---

## 六、备份、还原与迁移

### 冷备份与还原（推荐）

先停止服务，再使用脚本对 `backend/data/` 三件套（`market.duckdb`、`oltp.db`、`blobs/`）成套打包与校验：

```bash
# 停服后打包到 private-backups/duckdb-snapshots/
scripts/duckdb-snapshot.sh backup

# 校验 sha256 与三件套完整性
scripts/duckdb-snapshot.sh verify <包路径>

# 还原（会覆盖现有数据目录，操作前务必确认）
scripts/duckdb-snapshot.sh restore <包路径>
```

热备份可通过工作台或 `POST /api/volume/export` 触发卷快照。

### 历史 PostgreSQL 一次性迁入

如需从旧版 PostgreSQL `stock` 库单向迁入当前双引擎库：

```bash
cd backend && go build -o bin/migrate-pg ./cmd/migrate-pg
./bin/migrate-pg -env ../.env.local -out ./data -skip-bench
```

更多迁移与备份口径见 [docs/ops/反向迁移与备份.md](docs/archive/baseline-5c652c8/ops/反向迁移与备份.md)。

---

## 七、安全红线与常见排查

- 仅限本机访问：服务无内建认证，默认拒绝绑定非 `127.0.0.1` 地址，禁止直接暴露到局域网或公网。
- 禁止提交运行数据与凭据：不要将 `.env.local`、`backend/data/`、`backend/bin/`、`backend/public/app/`、`web/dist/`、私有备份或日志提交到 Git。
- DuckDB 锁冲突排查：不要在 8899 运行期间用 `duckdb` CLI 直接打开 `backend/data/market.duckdb`；只读核查请用 `./backend/bin/hi-stock-server -check` 或通过 8899 只读接口读取（本机 Agent 数据访问见 [docs/agent-data-guide.md](docs/agent-data-guide.md)）。
- 重启被阻塞：`npm start` 检测到在途任务时会主动中止重启以保护任务现场；改前端请用 `npm run reload:web`，改后端请用 `npm run reload:wait`。
