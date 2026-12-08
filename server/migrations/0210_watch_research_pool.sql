-- 08 · 自选研究池：用户自选标的、可选 Agent、按标的开启每日复核。
-- 与系统关注池完全分开（不写 pool_attention_entry / workbench_pool_entry）；
-- 移出只改自选自身状态，研究历史留在 job_run.artifacts。

CREATE TABLE workbench_watch_item (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  instrument_code text NOT NULL CHECK (length(btrim(instrument_code)) BETWEEN 1 AND 40),
  note text CHECK (note IS NULL OR length(note) <= 2000),
  active boolean NOT NULL DEFAULT true,
  daily_enabled boolean NOT NULL DEFAULT false,
  daily_agent_ids jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(daily_agent_ids) = 'array'),
  added_at timestamptz NOT NULL DEFAULT now(),
  removed_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- 同一标的在池内只能有一条有效记录；移出后历史行仍保留。
CREATE UNIQUE INDEX workbench_watch_item_active_key
  ON workbench_watch_item (lower(instrument_code)) WHERE active;
CREATE INDEX workbench_watch_item_daily_idx
  ON workbench_watch_item (daily_enabled) WHERE active;

COMMENT ON TABLE workbench_watch_item IS '自选研究池：用户主动添加的标的；开启每日复核时记录指定 Agent，与系统关注池独立。';
COMMENT ON COLUMN workbench_watch_item.daily_agent_ids IS '开启每日复核时指定的 Agent 身份数组；空数组表示未开启。';
