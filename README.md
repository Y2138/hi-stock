# hi-stock · 资产配置与投资研究工作台

面向 A 股的本地投研工作台，覆盖大盘预期与复盘、板块分析、关注池、自选研究、行情与期货、任务和 Agent 管理。功能说明见[工作台文档](docs/README.md)。独立维护的分析结论见[研究台账](研究台账/README.md)。

## 本机启动

需要 Node.js 22、npm 和现有 PostgreSQL `stock` 数据库。所有命令在仓库根目录运行。已有 `.env.local` 时沿用其中的 `DATABASE_URL`。首次配置时将 `.env.local.example` 复制为 `.env.local`，按现有实例填写连接串。

```bash
npm ci
npm start
```

访问[工作台](http://127.0.0.1:8899/)。本机入口使用现有 `stock`（OID `16384`），由一个应用进程调度数据与分析任务。现有模型和行情凭据从 PostgreSQL 设置表读取。

## 开发验证

```bash
npm run typecheck
npm run web:typecheck
npm run web:build
npm test
```

测试与业务代码同目录维护。可用 `npm test -- server/scheduler` 单独运行调度模块的测试。

`web:build` 输出到 `web/dist`。真实业务验收使用 8899 的正常入口及现有 `stock`，查询按真实读路径验证，任务按已确认的权限执行并保留运行号。

## 部署与运维

### 本机应用

| 命令 | 用途 |
| --- | --- |
| `npm start` | 启动或热更新 8899 |
| `npm run workbench:status` | 查看监听进程、实例身份、前端产物与在途数 |
| `npm run workbench:preflight` | 按本机正式配置核对现有构建与数据库身份 |
| `npm run workbench:watch` | 监听服务端和前端源码并执行热更新 |

`npm start` 对候选前端产物和原库身份做预检，暂停领取新任务，待已领取的任务结束后切换进程，再恢复领取。排队记录继续保留在库里。应用日志与上一份前端产物备份在 `.build/workbench-8899/`。恢复应用时使用已知可用的源码版本重新执行 `npm start`。[启动预检](docs/ops/工作台启动预检.md)

正式本机入口绑定 `127.0.0.1:8899`，接管能力为 `settings,plan,collect`，模型执行器使用库内配置。分析协议与通知、备份开关由正式入口统一设置。[配置与运行口径](docs/ops/配置与运行口径.md)

### 容器部署

Compose 只包含应用，复用现有 PostgreSQL 所在的 Docker 网络。填写 `.env.local` 中容器专用的 `WORKBENCH_CONTAINER_DATABASE_URL` 和 `WORKBENCH_DB_NETWORK`。Compose 默认只读且关闭调度。正式接管时按模板填写已有库的 OID、接管确认与能力，沿用 `127.0.0.1:8899`。同一时间只运行一种部署方式，启动容器前先确认宿主机的 8899 已停止且任务已排空。

```bash
docker compose --env-file .env.local build app
docker compose --env-file .env.local up -d app
```

### 数据与备份

工作台接入已具备现行表结构的 `stock`。应用启动只检查表契约，新增结构由维护者单独应用向前迁移。历史记录、凭据、数据卷和私有备份随数据库运维管理。不要把 `.env.local`、备份、附件或运行日志提交到 Git。[维护规范](AGENTS.md)
