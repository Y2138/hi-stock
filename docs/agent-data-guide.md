# 本机 Agent 数据访问手册

本机 Agent 读取 hi-stock 系统数据时，统一通过 `http://127.0.0.1:8899` 的只读接口获取，**不要直接用 CLI 打开 `backend/data/market.duckdb` 或 `oltp.db` 文件**（避免 DuckDB 单写锁冲突，并确保敏感配置表自动屏蔽）。

访问原则：
1. 高频业务数据优先调用现有业务 `GET` 接口（口径与工作台一致，含现算指标与聚合）。
2. 长尾数据或跨表统计使用兜底只读探索接口：先查 `GET /api/agent/schema` 看表和字段，再调 `POST /api/agent/query` 执行只读 SQL。

---

## 一、兜底只读探索接口（覆盖全部业务表）

### 1. 查看表结构：`GET /api/agent/schema`

支持参数：
- `db`：`duckdb` | `sqlite`（不传则返回全部）
- `table`：指定单表名（只返回该表字段）
- `columns`：`false` 仅返回表名列表（默认 `true`）

```bash
# 查看全部表名
curl -s 'http://127.0.0.1:8899/api/agent/schema?columns=false'

# 查看单表字段（例如 DuckDB 的 market_bar）
curl -s 'http://127.0.0.1:8899/api/agent/schema?db=duckdb&table=market_bar'
```

### 2. 执行只读 SQL：`POST /api/agent/query`

请求体：
- `db`：必填，`duckdb` 或 `sqlite`
- `sql`：必填，仅允许单条 `SELECT` / `WITH` / `EXPLAIN`
- `limit`：可选，默认 `200`，上限 `1000`；超出时截断并返回 `truncated: true`

```bash
# 查询 DuckDB 最近交易日
curl -s -X POST http://127.0.0.1:8899/api/agent/query \
  -H 'Content-Type: application/json' \
  -d '{"db":"duckdb","sql":"SELECT * FROM market_trading_day ORDER BY trade_date DESC LIMIT 5"}'

# 查询 SQLite 持仓表
curl -s -X POST http://127.0.0.1:8899/api/agent/query \
  -H 'Content-Type: application/json' \
  -d '{"db":"sqlite","sql":"SELECT * FROM portfolio_position","limit":50}'
```

安全限制：
- 严格只读，任何写/DDL/`PRAGMA`/多语句都会返回 `400`。
- 以下包含凭据或密钥的表已硬屏蔽，无法查看结构或查询：`system_setting`、`llm_provider`、`llm_setting`、`notification_setting`、`email_notification_setting`。

---

## 二、高频业务只读接口

| 领域 | 接口 | 说明 |
|------|------|------|
| 健康检查 | `GET /api/health` | 服务与双引擎库状态 |
| 标的与搜索 | `GET /api/instruments/search?q=茅台` | 按代码/名称搜索标的 |
| K 线行情 | `GET /api/market/bars?symbol=600519.SH&limit=60` | 历史日线行情 |
| 市场结构 | `GET /api/market/structure` | 市场结构、涨跌停与资金概览 |
| 板块与概念 | `GET /api/boards`、`GET /api/concepts` | 行业板块与概念目录及成分 |
| 期货与宏观 | `GET /api/futures`、`GET /api/macro/factors` | 期货主力/合约与宏观因子 |
| 资讯新闻 | `GET /api/market-news`、`GET /api/market-news/dates` | 市场快讯与新闻 |
| 首页与就绪度 | `GET /api/workbench/home/briefing`、`GET /api/workbench/readiness` | 交易日简报与数据就绪状态 |
| 自选与标的池 | `GET /api/workbench/watch`、`GET /api/workbench/pool` | 自选列表、标的池与复评记录 |
| 板块与雷达 | `GET /api/workbench/sectors`、`GET /api/workbench/sector-radar` | 板块分析与雷达 |
| 主题研究 | `GET /api/workbench/topics`、`GET /api/workbench/topics/digest` | 主题研究列表、日报与详情 |
| 预期与研究 | `GET /api/workbench/expectations`、`GET /api/workbench/research` | 预期管理与研究记录 |
| 任务与运行 | `GET /api/jobs`、`GET /api/job-runs`、`GET /api/data-job-runs` | 定时任务、Agent 运行与数据任务记录 |
| 经验与记忆 | `GET /api/ops/experiences`、`GET /api/memory` | 经验沉淀与记忆条目 |

---

## 三、双引擎表分布速查

- `duckdb`（14 表，列存行情与市场事实）：`market_bar`、`market_instrument`、`market_trading_day`、`market_board_membership`、`market_concept_snapshot_member`、`market_corporate_action`、`market_dragon_tiger_entry`、`market_factor_observation`、`market_futures_daily_detail`、`market_limit_event`、`market_fund_daily`、`market_stock_character_latest`、`fundamental_snapshot`、`valuation_snapshot`。
- `sqlite`（业务 OLTP）：持仓账户（`portfolio_account`、`portfolio_position`）、自选/标的池（`workbench_watch_item`、`workbench_pool_entry`、`pool_attention_entry`）、主题研究（`research_topic`、`research_daily_verdict`、`research_daily_digest`）、分析与计划（`analysis_run`、`daily_plan_playbook`、`market_analysis_result`、`sector_analysis_result`）、任务调度（`job_definition`、`job_run`、`job_run_output`、`data_job_run`）、经验记忆（`agent_memory_artifact`、`experience_proposal`）等。
