-- Auto-generated DuckDB OLAP schema (10 market fact/bar tables + 2 mirrored dims + 1 latest character cache).
-- Note: market_bar omits redundant ma5/ma10/ma20/ma60 and omits ART PK index so row-group Zone Maps keep size ~250-400MB.

CREATE TABLE IF NOT EXISTS "fundamental_snapshot" (
  "id" BIGINT,
  "instrument_id" BIGINT,
  "as_of_date" DATE,
  "report_period" DATE,
  "revenue" DOUBLE,
  "net_profit" DOUBLE,
  "operating_cashflow" DOUBLE,
  "roe" DOUBLE,
  "gross_margin" DOUBLE,
  "debt_ratio" DOUBLE,
  "source" VARCHAR,
  "raw_summary" VARCHAR,
  "created_at" TIMESTAMPTZ,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "market_bar" (
  "instrument_id" BIGINT,
  "freq" VARCHAR,
  "bar_date" DATE,
  "bar_time" TIMESTAMPTZ,
  "open" DOUBLE,
  "high" DOUBLE,
  "low" DOUBLE,
  "close" DOUBLE,
  "volume" DOUBLE,
  "adjustment" VARCHAR,
  "channel" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  "turnover" DOUBLE,
  "open_raw" DOUBLE,
  "high_raw" DOUBLE,
  "low_raw" DOUBLE,
  "close_raw" DOUBLE,
  "prev_close" DOUBLE,
  "volume_unit" VARCHAR
);

CREATE TABLE IF NOT EXISTS "market_board_membership" (
  "board_instrument_id" BIGINT,
  "member_instrument_id" BIGINT,
  "effective_from" DATE,
  "effective_to" DATE,
  "opened_fetch_run_id" BIGINT,
  "closed_fetch_run_id" BIGINT,
  "created_at" TIMESTAMPTZ,
  PRIMARY KEY ("board_instrument_id", "member_instrument_id", "effective_from")
);

CREATE TABLE IF NOT EXISTS "market_concept_snapshot_member" (
  "id" BIGINT,
  "snapshot_id" BIGINT,
  "member_instrument_id" BIGINT,
  "weight" DOUBLE,
  "extra" VARCHAR,
  "created_at" TIMESTAMPTZ,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "market_corporate_action" (
  "instrument_id" BIGINT,
  "ex_date" DATE,
  "dividend_per_share" DOUBLE,
  "bonus_per_share" DOUBLE,
  "rights_ratio" DOUBLE,
  "rights_price" DOUBLE,
  "source" VARCHAR,
  "raw_summary" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  PRIMARY KEY ("instrument_id", "ex_date")
);

CREATE TABLE IF NOT EXISTS "market_dragon_tiger_entry" (
  "id" BIGINT,
  "trade_date" DATE,
  "dataset_type" VARCHAR,
  "instrument_id" BIGINT,
  "range_days" INTEGER,
  "reason" VARCHAR,
  "buy_amount" DOUBLE,
  "sell_amount" DOUBLE,
  "net_amount" DOUBLE,
  "source_payload" VARCHAR,
  "source_row_sha256" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "market_factor_observation" (
  "id" BIGINT,
  "series_id" BIGINT,
  "period_start" DATE,
  "period_end" DATE,
  "published_at" TIMESTAMPTZ,
  "revision_no" INTEGER,
  "value" DOUBLE,
  "source_ref" VARCHAR,
  "raw_summary" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "market_futures_daily_detail" (
  "instrument_id" BIGINT,
  "trade_date" DATE,
  "settlement" DOUBLE,
  "prev_settlement" DOUBLE,
  "open_interest" DOUBLE,
  "upper_limit" DOUBLE,
  "lower_limit" DOUBLE,
  "source" VARCHAR,
  "raw_summary" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  PRIMARY KEY ("instrument_id", "trade_date")
);

CREATE TABLE IF NOT EXISTS "market_instrument" (
  "id" BIGINT,
  "code" VARCHAR,
  "name" VARCHAR,
  "kind" VARCHAR,
  "sector_code" VARCHAR,
  "created_at" TIMESTAMPTZ,
  "ticker" VARCHAR,
  "exchange" VARCHAR,
  "source_asset_type" VARCHAR,
  "currency" VARCHAR,
  "lifecycle_status" VARCHAR,
  "capabilities" VARCHAR,
  "source_updated_at" TIMESTAMPTZ,
  "updated_at" TIMESTAMPTZ,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "market_limit_event" (
  "trade_date" DATE,
  "event_type" VARCHAR,
  "instrument_id" BIGINT,
  "event_price" DOUBLE,
  "streak_count" INTEGER,
  "open_count" INTEGER,
  "first_event_time" TIMESTAMPTZ,
  "last_event_time" TIMESTAMPTZ,
  "industry_name" VARCHAR,
  "reason" VARCHAR,
  "source_payload" VARCHAR,
  "source_row_sha256" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  "is_st" BOOLEAN,
  "is_new" BOOLEAN,
  "seal_money" DOUBLE,
  "max_seal_money" DOUBLE,
  "turnover" DOUBLE,
  PRIMARY KEY ("trade_date", "event_type", "instrument_id")
);

CREATE TABLE IF NOT EXISTS "market_trading_day" (
  "trade_date" DATE,
  "is_open" BOOLEAN,
  "source" VARCHAR,
  "fetched_at" TIMESTAMPTZ,
  PRIMARY KEY ("trade_date")
);

CREATE TABLE IF NOT EXISTS "valuation_snapshot" (
  "id" BIGINT,
  "instrument_id" BIGINT,
  "as_of_date" DATE,
  "pe_ttm" DOUBLE,
  "pb" DOUBLE,
  "ps_ttm" DOUBLE,
  "dividend_yield" DOUBLE,
  "market_cap" DOUBLE,
  "source" VARCHAR,
  "raw_summary" VARCHAR,
  "created_at" TIMESTAMPTZ,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "market_stock_character_latest" (
  "instrument_id" BIGINT PRIMARY KEY,
  "as_of_date" DATE,
  "calculation_version" VARCHAR,
  "input_row_count" INTEGER,
  "event_count" INTEGER,
  "recovered_count" INTEGER,
  "recovery_rate" DOUBLE,
  "stage" VARCHAR,
  "stock_character" VARCHAR,
  "profile_json" VARCHAR,
  "updated_at" TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS market_fund_daily (
  trade_date DATE NOT NULL,
  metric VARCHAR NOT NULL,
  series VARCHAR NOT NULL,
  value DOUBLE NOT NULL,
  unit VARCHAR NOT NULL,
  source_url VARCHAR NOT NULL,
  fetched_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (trade_date, metric, series, fetched_at)
);
