-- 12 · 盘中/盘后统一分析流水线 Phase 1：公共基础设施。
-- 只向前新增：老运行不写 session_phase/snapshot_id，读取侧按空值兼容；
-- 第二套领取在 Phase 2 才接调度，这里只落表结构与索引。

-- 1. job_run 增量列 ---------------------------------------------------------
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS analysis_at timestamptz;
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS session_phase text;
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS scope_key text NOT NULL DEFAULT 'global';
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS snapshot_id bigint;
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS side_effect_policy text NOT NULL DEFAULT 'none';
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS pipeline_protocol text;
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS force_refresh boolean NOT NULL DEFAULT false;
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS formal boolean NOT NULL DEFAULT false;
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS supersedes_run_id bigint;

-- 存量行回填分析时点：有开始时间用开始时间，否则用创建时间；不伪造交易时段。
UPDATE job_run SET analysis_at = COALESCE(started_at, created_at) WHERE analysis_at IS NULL;
ALTER TABLE job_run ALTER COLUMN analysis_at SET DEFAULT now();
ALTER TABLE job_run ALTER COLUMN analysis_at SET NOT NULL;

-- 状态机新增 acquiring / committing：只在统一流水线内部使用，旧状态保留不变。
ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_status_check;
ALTER TABLE job_run ADD CONSTRAINT job_run_status_check
  CHECK (status IN ('queued', 'acquiring', 'running', 'committing',
                    'success', 'failed', 'partial', 'missed', 'cancelled'));

ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_session_phase_check;
ALTER TABLE job_run ADD CONSTRAINT job_run_session_phase_check
  CHECK (session_phase IS NULL OR session_phase IN ('preopen', 'intraday', 'postclose', 'recap', 'ops'));

ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_side_effect_policy_check;
ALTER TABLE job_run ADD CONSTRAINT job_run_side_effect_policy_check
  CHECK (side_effect_policy IN ('none', 'full'));

ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_supersedes_run_id_fkey;
ALTER TABLE job_run ADD CONSTRAINT job_run_supersedes_run_id_fkey
  FOREIGN KEY (supersedes_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- 同任务同作用范围的原子防抖：在途只允许一条；影子旧行不参与。
-- committing 也算在途：提交阶段的崩溃必须复用同一运行核对回执，不能再开第二条。
CREATE UNIQUE INDEX IF NOT EXISTS job_run_active_scope_unique
  ON job_run (job_id, scope_key)
  WHERE status IN ('queued', 'acquiring', 'running', 'committing')
    AND COALESCE(run_snapshot->>'shadow_product', 'false') <> 'true';

CREATE INDEX IF NOT EXISTS idx_job_run_day_time
  ON job_run (job_id, target_date, scope_key, analysis_at DESC);

COMMENT ON COLUMN job_run.analysis_at IS '业务分析时点：入队先记请求时刻，冻结时改写为实际 as_of（午休 11:30）；老运行回填开始/创建时间。';
COMMENT ON COLUMN job_run.session_phase IS 'preopen/intraday/postclose/recap/ops；老运行为空表示未经统一流水线。';
COMMENT ON COLUMN job_run.scope_key IS '作用范围键：global/all/agent:<id>/item:<id>。';
COMMENT ON COLUMN job_run.side_effect_policy IS 'none=只出结论零业务写；full=沿用本域既有后置动作。老运行默认 none，不因默认值获得自动授权。';
COMMENT ON COLUMN job_run.pipeline_protocol IS '统一分析流水线协议版本；NULL=旧协议运行，不参与新读取与恢复。';

-- 2. 盘中原始采集共享短缓存（与 market_bar(freq=day) 物理隔离）---------------
CREATE TABLE IF NOT EXISTS intraday_fetch_cache (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  trade_date date NOT NULL,
  dataset_key text NOT NULL CHECK (length(btrim(dataset_key)) BETWEEN 1 AND 120),
  scope_hash text NOT NULL DEFAULT 'default',
  as_of timestamptz NOT NULL,
  fetched_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  source_channel text NOT NULL CHECK (source_channel IN ('hithink', 'sina', 'mixed')),
  row_count integer NOT NULL DEFAULT 0 CHECK (row_count >= 0),
  coverage_json jsonb NOT NULL DEFAULT '{}'::jsonb,
  payload_json jsonb NOT NULL,
  payload_sha256 text NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$')
);

CREATE INDEX IF NOT EXISTS intraday_fetch_cache_lookup
  ON intraday_fetch_cache (trade_date, dataset_key, scope_hash, fetched_at DESC);

COMMENT ON TABLE intraday_fetch_cache IS '盘中实时原始行情短缓存：只给分析读取，绝不写 market_bar(day)。';

-- 3. 不可变运行冻结快照 ------------------------------------------------------
CREATE TABLE IF NOT EXISTS analysis_snapshot (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  run_id bigint NOT NULL UNIQUE REFERENCES job_run(id) ON DELETE CASCADE,
  domain text NOT NULL CHECK (domain IN ('market', 'sector', 'pool_review', 'watch_research')),
  trade_date date NOT NULL,
  for_date date NOT NULL,
  session_phase text NOT NULL CHECK (session_phase IN ('preopen', 'intraday', 'postclose', 'recap', 'ops')),
  as_of timestamptz NOT NULL,
  captured_at timestamptz NOT NULL DEFAULT now(),
  complete boolean NOT NULL DEFAULT true,
  coverage_json jsonb NOT NULL DEFAULT '{}'::jsonb,
  gaps_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  digest_sha256 text NOT NULL CHECK (digest_sha256 ~ '^[0-9a-f]{64}$')
);

CREATE INDEX IF NOT EXISTS analysis_snapshot_domain_day
  ON analysis_snapshot (domain, trade_date DESC, captured_at DESC);

CREATE TABLE IF NOT EXISTS analysis_snapshot_part (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  snapshot_id bigint NOT NULL REFERENCES analysis_snapshot(id) ON DELETE CASCADE,
  part_key text NOT NULL CHECK (length(btrim(part_key)) BETWEEN 1 AND 200),
  data_source text NOT NULL CHECK (data_source IN ('live_fetch', 'cache_reuse', 'stored_db', 'computed')),
  source_cache_id bigint REFERENCES intraday_fetch_cache(id) ON DELETE SET NULL,
  as_of timestamptz NOT NULL,
  row_count integer NOT NULL DEFAULT 0 CHECK (row_count >= 0),
  payload_json jsonb NOT NULL,
  payload_sha256 text NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
  algo_version text NOT NULL DEFAULT '',
  UNIQUE (snapshot_id, part_key)
);

COMMENT ON TABLE analysis_snapshot IS '每次运行送入模型的数据不可变冻结头：一份运行一份，重试只读不重采。';
COMMENT ON TABLE analysis_snapshot_part IS '冻结载荷分段：各域自定义 part_key，前端按段懒加载。';

-- 4. 轻量公共时点目录 --------------------------------------------------------
CREATE TABLE IF NOT EXISTS analysis_run_index (
  run_id bigint PRIMARY KEY REFERENCES job_run(id) ON DELETE CASCADE,
  domain text NOT NULL CHECK (domain IN ('market', 'sector', 'pool_review', 'watch_research')),
  sub_kind text NOT NULL DEFAULT 'standard',
  target_date date NOT NULL,
  for_date date NOT NULL,
  analysis_at timestamptz NOT NULL,
  session_phase text NOT NULL CHECK (session_phase IN ('preopen', 'intraday', 'postclose', 'recap', 'ops')),
  trigger_kind text NOT NULL CHECK (trigger_kind IN ('cron', 'manual', 'retry')),
  scope_key text NOT NULL DEFAULT 'global',
  scope_label text NOT NULL DEFAULT '',
  snapshot_id bigint NOT NULL REFERENCES analysis_snapshot(id) ON DELETE RESTRICT,
  formal boolean NOT NULL DEFAULT false,
  status text NOT NULL CHECK (status IN ('complete', 'partial', 'empty')),
  headline_json jsonb NOT NULL DEFAULT '{}'::jsonb,
  published_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_run_index_day_timeline
  ON analysis_run_index (domain, target_date, scope_key, analysis_at DESC, run_id DESC);
CREATE INDEX IF NOT EXISTS idx_run_index_home_latest
  ON analysis_run_index (target_date, domain, analysis_at DESC);
CREATE INDEX IF NOT EXISTS idx_run_index_formal
  ON analysis_run_index (domain, sub_kind, target_date DESC, published_at DESC) WHERE formal;

COMMENT ON TABLE analysis_run_index IS '跨页通用时点目录：只放列表/首页卡片需要的轻量字段。';

-- 5. 四域强类型结论表（各自演进，公共层不抹平结构）---------------------------
CREATE TABLE IF NOT EXISTS market_analysis_result (
  run_id bigint PRIMARY KEY REFERENCES job_run(id) ON DELETE CASCADE,
  kind text NOT NULL CHECK (kind IN ('intraday', 'postclose', 'preopen', 'recap')),
  commentary_json jsonb,
  indices_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  recap_json jsonb,
  preopen_diff_json jsonb,
  baseline_run_id bigint REFERENCES job_run(id) ON DELETE SET NULL,
  gaps_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS sector_analysis_result (
  run_id bigint PRIMARY KEY REFERENCES job_run(id) ON DELETE CASCADE,
  market_context_run_id bigint REFERENCES job_run(id) ON DELETE SET NULL,
  branches_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  pool_receipts_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  gaps_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS pool_review_result (
  run_id bigint PRIMARY KEY REFERENCES job_run(id) ON DELETE CASCADE,
  scope_type text NOT NULL CHECK (scope_type IN ('all', 'agent')),
  scope_agent_id bigint REFERENCES agent(id) ON DELETE SET NULL,
  summary_json jsonb NOT NULL DEFAULT '{}'::jsonb,
  entries_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  gaps_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS watch_research_result (
  run_id bigint PRIMARY KEY REFERENCES job_run(id) ON DELETE CASCADE,
  watch_item_id bigint REFERENCES workbench_watch_item(id) ON DELETE SET NULL,
  instrument_code text NOT NULL,
  question text NOT NULL DEFAULT '',
  branches_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  gaps_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- 6. 入池来源：盘后自动 / 盘中用户手动确认 ------------------------------------
ALTER TABLE workbench_pool_entry
  ADD COLUMN IF NOT EXISTS entry_origin text NOT NULL DEFAULT 'postclose_auto';
ALTER TABLE workbench_pool_entry
  ADD COLUMN IF NOT EXISTS adopted_from_run_id bigint REFERENCES job_run(id) ON DELETE SET NULL;

ALTER TABLE workbench_pool_entry DROP CONSTRAINT IF EXISTS workbench_pool_entry_entry_origin_check;
ALTER TABLE workbench_pool_entry ADD CONSTRAINT workbench_pool_entry_entry_origin_check
  CHECK (entry_origin IN ('postclose_auto', 'intraday_confirmed'));

COMMENT ON COLUMN workbench_pool_entry.entry_origin IS 'postclose_auto=盘后定时自动入池；intraday_confirmed=盘中用户手动确认。';
COMMENT ON COLUMN workbench_pool_entry.adopted_from_run_id IS '手动采纳来源运行；自动入池为空。';

-- 7. 时间线扩展：流水线各阶段事件 --------------------------------------------
ALTER TABLE run_timeline_event DROP CONSTRAINT IF EXISTS run_timeline_event_kind_check;
ALTER TABLE run_timeline_event ADD CONSTRAINT run_timeline_event_kind_check
  CHECK (kind IN ('model', 'tool', 'failure', 'ready', 'trigger', 'queue', 'wait',
                  'claim', 'freeze', 'retry', 'receipt', 'publish', 'delivery'));
