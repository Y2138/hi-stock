-- 07 · 系统关注池入池与每日复核：独立工件，不借旧 pool_attention_entry 的策略来源枚举。
-- 同一标的多来源各占一行（按来源去重），读取时按标的聚合并保留来源；配额按 Agent+交易日原子计数。

CREATE TABLE workbench_pool_entry (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  pool text NOT NULL DEFAULT 'attention' CHECK (pool IN ('attention')),
  instrument_code text NOT NULL CHECK (length(btrim(instrument_code)) BETWEEN 1 AND 40),
  agent_id bigint NOT NULL REFERENCES agent(id) ON DELETE RESTRICT,
  agent_version_id bigint NOT NULL REFERENCES agent_version(id) ON DELETE RESTRICT,
  source_run_id bigint NOT NULL REFERENCES job_run(id) ON DELETE RESTRICT,
  source_ref text NOT NULL CHECK (length(btrim(source_ref)) BETWEEN 1 AND 300),
  entry_date date NOT NULL,
  review_owner text NOT NULL DEFAULT 'source_agent'
    CHECK (review_owner IN ('source_agent', 'main_agent')),
  status text NOT NULL DEFAULT 'active'
    CHECK (status IN ('active', 'review_required', 'invalidated')),
  evidence text NOT NULL DEFAULT '',
  invalidation text NOT NULL DEFAULT '',
  invalidated_by_ref text,
  invalidated_reason text,
  last_reviewed_at timestamptz,
  reviewed_by_agent_id bigint REFERENCES agent(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (pool, instrument_code, source_ref)
);

CREATE INDEX workbench_pool_entry_instrument_idx
  ON workbench_pool_entry (pool, instrument_code, status);
CREATE INDEX workbench_pool_entry_agent_day_idx
  ON workbench_pool_entry (agent_id, entry_date) WHERE status <> 'invalidated';
CREATE INDEX workbench_pool_entry_review_idx
  ON workbench_pool_entry (status, review_owner, entry_date DESC, id DESC);

COMMENT ON TABLE workbench_pool_entry IS '系统关注池入池记录：一行一个来源，同标的多来源保留；不写旧 pool_attention_entry。';
COMMENT ON COLUMN workbench_pool_entry.source_ref IS '稳定来源引用：sector:<run_id>:<version_id>:<board_code>:<instrument_code>。';
COMMENT ON COLUMN workbench_pool_entry.review_owner IS 'source_agent=原产出 Agent 复核；main_agent=全局主 Agent 接手，恢复启用也不自动接回。';
