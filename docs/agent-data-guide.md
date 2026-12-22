# 本机 Agent 数据访问手册

本机 Agent 读取 hi-stock 系统数据时，统一通过 `http://127.0.0.1:8899` 的只读接口获取，**不要直接用 CLI 打开 `backend/data/market.duckdb` 或 `oltp.db` 文件**（避免 DuckDB 单写锁冲突，并确保敏感配置表自动屏蔽）。

访问原则：
1. 高频业务数据优先调用现有业务 `GET` 接口（口径与工作台一致，含现算指标与聚合）。
2. 长尾数据或跨表统计使用兜底只读探索接口：先查 `GET /api/agent/schema` 看表和字段，再调 `POST /api/agent/query` 执行只读 SQL。

本地公告目录：`GET /api/market/disclosures?date=2026-10-19&kind=report`，可用 `code` 替代或叠加日期，类别 report/correction/operating/other。`offset` 和 `limit`（1–200）分页，可沿用首屏 `cutoff` 限定本地获取时间，历史模式不显示当前财务处理状态。空结果需结合 `GET /api/market/fetch-runs?channel=cninfo` 核实是否采过，不等于没有公告。

公告原文：`GET /api/market/disclosures/text?code=000957.SZ&id=1070&keyword=销售量`，id 用当前机器目录记录的本地编号，不是巨潮序号；支持 `page=1` 和带时区的 `cutoff`。`query_disclosures` 返回 `text_ready` 后可带 code、id、keyword 或 page 读已缓存正文。最多四个命中页，每页首个匹配附近至多 1400 字，`truncated` 表示摘录。`NO_TEXT_MATCH` 不代表原件没有该事实，表头跨行、扫描件或单位不清时回原页核对。读取不联网、不更改冻结记录。

扶摇实时补查：`GET /api/market/disclosures/provider?code=002714.SZ&limit=40`，保持 `next_ctime` 字符串原样编码为下一页 `ctime`，同页追加 `seq` 查询对应解读。实时结果不写入历史证据，解读可空，关键经营数字仍需公告原文。

研究消息：`GET /api/market/research/material?code=600519.SH`，可加 `keyword`、RFC3339 `cutoff`。与 `query_research_news` 共用近七日按股票匹配的本地资料，最多四条，`verified_body=true` 仅表示核过网页正文和时间，并非公司法定披露。`research_news:代码:来源编号` 不可跨股使用。空结果不能说明没有事件。只读查询不访问外网；工具仅在当前角色授权和股票范围内可用。

多年财务：`GET /api/market/research?view=financial_panel&codes=600362.SH,000878.SZ&date=2026-12-21`（最多 5 只），板块工具 `query_fundamentals` 使用 `kind=financial_panel`，仍须已展开且有财务权限。不传 view 保留原契约。以目标日上海日末和当前时刻较早者为截止，工具沿用任务截止。按前三个自然年末及组内最新非年末报告（若最新为年报则只列年报）和去年同期对齐，缺报或报告日未验证留空。`ref` 对应本地快照 ID，`prior_ref` 为同比基数，`available_at` 为本地可用时刻；不代表首次公告日。累计同比仅对正基数计算，`cash_to_profit` 是经营现金流/正净利润，非归母、非扣非。同行需调用方自行选择。

---

财务对照的 `deducted_parent_profit` 是累计扣非归母，`reported_fcf` 为经营现金流减购建长期资产现金支出。`quarter_` 为单季，`quarter_base_ref` 为同年紧邻基期；`QUARTER_BASE_NEWER_VERSION` 表示版本倒挂，不能据此推算。应收、存货、合同负债为期末余额。`filing_url`、`balance_url` 指向东方财富补充数据查询，不是公告 PDF；按代码、报告期和更新时间复核。只读查询不会触发补采。

大盘预测验证：`GET /api/workbench/analysis/market/runs/{runId}/forecast`。`freeze` 给出截止、冻结、适用日及版本，`eligible` 仅代表运行资格；只统计 `indices[].status=scored`。涨跌幅按未复权日线前收算，误差单位百分点；Brier 与 0.25 比，80% 区间分为宽度加十倍越界距离，均越低越好。旧版无预测、非正式、逾期、缺实际等不可当命中或失败。按查询时本地可用日线计算，评分不改写原报告。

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
