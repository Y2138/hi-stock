# 本机 Agent 数据访问手册

本机 Agent 读取 hi-stock 系统数据时，统一通过 `http://127.0.0.1:8899` 的只读 HTTP 接口获取，**不要直接用 CLI 打开 `backend/data/market.duckdb` 或 `oltp.db`**（避免 DuckDB 单写锁冲突，并确保敏感配置表自动屏蔽）。

> **系统现状与边界**：hi-stock 2.0 已下线个人持仓/账户、关注池（`/pool`）、买点检查（`/entry`）及旧计划策略模块，不再维护个人持仓或关注池。任何盘中/盘后分析的关注点与[首页市场驾驶舱](http://127.0.0.1:8899/)一致，围绕四指数分时、市场全景广度与量能节奏、大盘预期对照、板块三派方向与精选标的、我的自选、周期研究与商品主连、市场消息展开。历史归档参考见[基线归档说明](archive/baseline-5c652c8/agent-data-guide.md)（仅留档，不代表现行接口）；规划中的模型研究工具见[数据与计算](product/02-数据与计算.md)。

访问原则：
1. 高频盘中/盘后业务数据优先调用下文「驾驶舱与业务只读接口」（口径与工作台一致，含实时汇总与现算指标）。
2. 仅当业务接口未覆盖所需字段或需跨表统计时，才使用 `GET /api/agent/schema` 与 `POST /api/agent/query` 只读兜底查询。
3. 交易时段引用盘中接口须注明行情截至时点（`as_of` / `fetched_at`）；接口返回缺项或为空时按缺项直报，不以昨收代答当前行情。

---

## 一、驾驶舱与盘中/盘后核心只读接口（首选）

### 1. 首页市场驾驶舱（与前台完全同源）

| 用途 | 接口 | 关键参数与说明 |
| --- | --- | --- |
| 驾驶舱总览 | `GET /api/workbench/home/briefing` | 可选 `?date=YYYY-MM-DD`；含四指数与分时、消息偏向、板块当日状态、复盘与自选进度 |
| 四指数实时分时 | `GET /api/workbench/home/indices` | 刷新上证/沪深300/创业板指/科创50 最新报价与 1m/分时曲线 |
| 市场全景脉冲 | `GET /api/workbench/home/pulse?date=YYYY-MM-DD` | 实时涨跌平家数、全 A 成交额、同期成交额节奏与全天估算（`turnover_pace`）、涨跌停/连板/炸板、320 个行业与 390 个概念涨跌 |
| 重点个股报价 | `GET /api/workbench/home/quotes?date=YYYY-MM-DD&codes=002594.SZ,605499.SH` | 批量查当日/实时价与涨跌幅（单次最多 100 只股票） |

### 2. 大盘预期与实盘对照

| 用途 | 接口 | 说明 |
| --- | --- | --- |
| 大盘预期列表 | `GET /api/workbench/expectations?date=YYYY-MM-DD` | 盘后、盘前、盘中与复盘版本（可选 `limit`） |
| 下一开市日预期 | `GET /api/workbench/expectations/next-open?date=YYYY-MM-DD` | 关联下一交易日的盘后/盘前计划版本 |
| 大盘时间线 | `GET /api/workbench/analysis/market/timeline?date=YYYY-MM-DD` | 当日各时段运行状态与是否发布 |
| 单次大盘详情 | `GET /api/workbench/analysis/market/runs/{runId}` | 指数情景、路径、B 点触发、失效条件与缺口 |
| 大盘预测验证 | `GET /api/workbench/analysis/market/runs/{runId}/forecast` | `freeze` 给出截止、冻结、适用日及版本，`eligible` 仅代表运行资格；只统计 `indices[].status=scored`，涨跌幅按未复权日线前收算，Brier 越低越好（对比 0.25） |

### 3. 板块分析（三派方向与自对比精选）

| 用途 | 接口 | 说明 |
| --- | --- | --- |
| 板块时间线 | `GET /api/workbench/analysis/sector/timeline?date=YYYY-MM-DD` | 当日正式/非正式板块运行列表 |
| 单次板块详情 | `GET /api/workbench/analysis/sector/runs/{runId}` | 趋势/筹码/情绪三派入选板块、各派自对比精选（0–2 只）、介入区间、止损、强压力与反证 |
| 板块概览/雷达/成分 | `GET /api/workbench/sectors`、`GET /api/workbench/sector-radar`、`GET /api/workbench/sector-members` | 行业板块覆盖、雷达指标与成员列表 |

### 4. 我的自选、价值研究与周期研究

| 领域 | 接口 | 说明 |
| --- | --- | --- |
| 我的自选 | `GET /api/workbench/watch`、`GET /api/workbench/watch/items/{id}/history` | 当前活跃自选名单（不维护持仓或关注池）与最近研究分支结论 |
| 价值研究 | `GET /api/workbench/value/sources`、`GET /api/workbench/value/plan` | 价值研究持续跟踪来源（按流派与运行号回看）与调度计划 |
| 周期研究 | `GET /api/workbench/topics`、`GET /api/workbench/topics/{code}`、`GET /api/workbench/topics/digest` | 全部启用周期主题全景、硬算指标（主连分位、期限结构、股商背离）、标的锚定与周报 |
| 期货行情 | `GET /api/futures`、`GET /api/futures/{code}` | 期货主力/合约列表与详情；历史日线可走 `/api/market/bars?code=CUZL.SHF&freq=futures_day&stored_only=1` |

周期详情的 `latest_metrics.industry_data` 返回该面板冻结的产业指标。引用时同时给出 `period`、`unit`、`source`、`published_on`，按 `change_label` 解读 `change_pct`。过期项标有 `stale`，历史面板可能没有该数组。需要跨期明细时通过只读查询读取 `industry_observation`，按行业、指标、来源和统计期在截止时间内取最新修订。采集回执见 `GET /api/data-job-runs/{id}`，作业代码 `data_industry`。

补采任务 `workbench_industry_search` 使用 `GET /api/job-runs/{id}` 和运行时间线回放。周期详情默认返回 `current_industry` 的查询日期、已核报道和缺项。指定日期后只读 `latest_metrics.industry_supplements` 与 `industry_gaps`。数值为空的条目是产业事件。报道日口径、单项目和单一来源须明示。需要历史修订时按 `industry_supplement` 表的入库时间及发布日期过滤，同一来源同一期取最新版本，分歧项待核。

### 5. 市场消息、结构、基础行情与控制面

| 领域 | 接口 | 说明 |
| --- | --- | --- |
| 健康与就绪度 | `GET /api/health`、`GET /api/workbench/readiness` | 服务与双引擎库状态、目标日数据覆盖就绪检查 |
| 资讯新闻 | `GET /api/market-news?date=YYYY-MM-DD`、`GET /api/market-news/dates` | 市场快讯、消息偏向与采集缺口 |
| 市场结构 | `GET /api/market/structure` | 历史/日终市场结构、涨跌停与资金概览 |
| K 线与目录 | `GET /api/market/bars`、`GET /api/instruments/search?q=比亚迪`、`GET /api/boards`、`GET /api/concepts` | 历史日线/30 分钟线、标的搜索、行业板块与概念目录及成分 |
| 宏观因子 | `GET /api/macro/factors` | 已入库宏观与因子序列 |
| 任务与运行 | `GET /api/jobs`、`GET /api/job-runs`、`GET /api/data-job-runs` | 定时任务定义、Agent 运行与数据任务记录 |
| 经验与记忆 | `GET /api/ops/experiences`、`GET /api/memory` | 已生效经验条目与记忆文档 |

---

## 二、公告、研究消息与多年财务接口

- **本地公告目录**：`GET /api/market/disclosures?date=2026-10-19&kind=report`，可用 `code` 替代或叠加日期，类别 `report` / `correction` / `operating` / `other`。`offset` 与 `limit`（1–200）分页，可带 `cutoff` 限定本地获取时间。空结果需结合 `GET /api/market/fetch-runs?channel=cninfo` 核实是否采过，不等于没有公告。
- **公告原文**：`GET /api/market/disclosures/text?code=000957.SZ&id=1070&keyword=销售量`，`id` 为本地目录编号，`page=1` 与带时区 `cutoff` 可选。最多四个命中页，每页匹配附近至多 1400 字；`NO_TEXT_MATCH` 不代表原件无该事实。读取不联网、不改冻结记录。
- **扶摇实时补查**：`GET /api/market/disclosures/provider?code=002714.SZ&limit=40`，保持 `next_ctime` 原样编码为下一页 `ctime`，同页追加 `seq` 查对应解读。不写入历史证据，关键经营数字仍须核公告原文。
- **研究消息**：`GET /api/market/research/material?code=600519.SH`，可选 `keyword`、RFC3339 `cutoff`。仅返回近七日按股票匹配的本地资料（最多四条）；`verified_body=true` 仅表示核过网页正文和时间，并非法定披露。
- **多年财务对照**：`GET /api/market/research?view=financial_panel&codes=600362.SH,000878.SZ&date=2026-12-21`（最多 5 只）。按前三个自然年末及组内最新非年末报告与去年同期对齐，缺报或报告日未验证留空。`deducted_parent_profit` 为累计扣非归母，`reported_fcf` 为经营现金流减购建长期资产现金支出；`quarter_` 为单季；`QUARTER_BASE_NEWER_VERSION` 表示版本倒挂，不可推算。只读查询不会触发补采。

---

## 三、兜底只读探索接口（覆盖全部业务表）

### 1. 查看表结构：`GET /api/agent/schema`

支持参数：`db`（`duckdb` | `sqlite`，默认全部）、`table`（单表名）、`columns`（`false` 仅返回表名）。

```bash
curl -s 'http://127.0.0.1:8899/api/agent/schema?columns=false'
curl -s 'http://127.0.0.1:8899/api/agent/schema?db=duckdb&table=market_bar'
```

### 2. 执行只读 SQL：`POST /api/agent/query`

请求体：`db`（必填，`duckdb` / `sqlite`）、`sql`（必填，仅允许单条 `SELECT` / `WITH` / `EXPLAIN`）、`limit`（默认 `200`，上限 `1000`）。

```bash
# 查询 DuckDB 最近交易日
curl -s -X POST http://127.0.0.1:8899/api/agent/query \
  -H 'Content-Type: application/json' \
  -d '{"db":"duckdb","sql":"SELECT * FROM market_trading_day ORDER BY trade_date DESC LIMIT 5"}'

# 查询 SQLite 当前活跃自选标的
curl -s -X POST http://127.0.0.1:8899/api/agent/query \
  -H 'Content-Type: application/json' \
  -d '{"db":"sqlite","sql":"SELECT id, instrument_code, note, daily_enabled, updated_at FROM workbench_watch_item WHERE active = 1","limit":50}'
```

安全限制：
- 严格只读，任何写/DDL/`PRAGMA`/多语句都会返回 `400`。
- 以下包含凭据或密钥的表已硬屏蔽：`system_setting`、`llm_provider`、`llm_setting`、`notification_setting`、`email_notification_setting`。

### 3. 双引擎现行核心表速查

- **`duckdb`（14 表，列存行情与市场事实）**：`market_bar`、`market_instrument`、`market_trading_day`、`market_board_membership`、`market_concept_snapshot_member`、`market_corporate_action`、`market_dragon_tiger_entry`、`market_factor_observation`、`market_futures_daily_detail`、`market_limit_event`、`market_fund_daily`、`market_stock_character_latest`、`fundamental_snapshot`、`valuation_snapshot`。
- **`sqlite`（现行核心业务 OLTP）**：自选与研究（`workbench_watch_item`、`watch_research_result`）、周期研究（`research_topic`、`research_topic_symbol`、`cyclical_daily_metrics`、`cyclical_cycle_report`）、大盘与板块分析（`market_analysis_result`、`sector_analysis_result`、`analysis_run`、`analysis_run_index`、`market_news_snapshot`、`market_news_item`）、研究核验（`research_claim`、`research_outcome`、`research_trial`、`research_shadow`）、任务调度（`job_definition`、`job_run`、`job_run_output`、`data_job_run`、`task_submission`）、经验记忆（`agent_memory_artifact`、`experience_proposal`）、公告与目录（`company_disclosure`、`disclosure_text`、`market_board`、`market_concept`、`market_instrument`）。
- **已退役旧表（表结构保留兼容，迁移 #241 已清空，请勿读取或引用）**：`portfolio_position`、`portfolio_account`、`workbench_pool_entry`、`pool_attention_entry`、`pool_membership`、`pool_review_result`、`daily_plan_playbook`、`daily_plan_auction_assessment`、`auction_scope_assessment`、`intraday_position_risk`、`candidate_selection_result`、`strategy_candidate_shortlist`、`strategy_entry_signal`、`strategy_evaluation_run`。
