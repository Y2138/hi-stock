-- 12 · E0 返工（只向前修正 0233 的取舍，不改已应用文件）：
-- 1) 正式计划不再与手工运行并行：计划先落 'planned'，释放后只提升一条正式运行。
-- 2) 后置动作意图与正文/目录/终态同事务落账，提交后由本次执行者消费。
-- 3) 防抖恢复 PRD 口径：同一任务同一范围的在途运行唯一（含已提升的计划）。

-- 1. 新增"待提升"状态：既不算终态，也不参与在途防抖，也不可被领取。
ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_status_check;
ALTER TABLE job_run ADD CONSTRAINT job_run_status_check
  CHECK (status IN ('planned', 'queued', 'acquiring', 'running', 'committing',
                    'success', 'failed', 'partial', 'missed', 'cancelled'));

-- 2. 防抖索引回到 PRD 口径：计划提升为 queued 后同样占位，同一范围不再并行。
DROP INDEX IF EXISTS job_run_active_scope_unique;
CREATE UNIQUE INDEX IF NOT EXISTS job_run_active_scope_unique
  ON job_run (job_id, scope_key)
  WHERE status IN ('queued', 'acquiring', 'running', 'committing')
    AND COALESCE(run_snapshot->>'shadow_product', 'false') <> 'true';

-- 待提升计划的扫描索引：只找还没放行的正式计划
CREATE INDEX IF NOT EXISTS idx_job_run_planned
  ON job_run (scheduled_for, id) WHERE status = 'planned';

COMMENT ON INDEX job_run_active_scope_unique IS
  '同任务同范围的在途运行唯一；待提升计划用 planned 状态等待，提升为 queued 后才占位。';

-- 3. 后置动作意图：与结论、目录、终态同一事务写入，提交后按运行消费。
CREATE TABLE IF NOT EXISTS analysis_action_intent (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  run_id bigint NOT NULL REFERENCES job_run(id) ON DELETE CASCADE,
  action_kind text NOT NULL CHECK (length(btrim(action_kind)) BETWEEN 1 AND 60),
  -- 外部投递的幂等键：同一运行同一动作同一目标只登记一次
  dedup_key text NOT NULL CHECK (length(btrim(dedup_key)) BETWEEN 1 AND 300),
  payload_json jsonb NOT NULL DEFAULT '{}'::jsonb,
  status text NOT NULL DEFAULT 'pending'
    CHECK (status IN ('pending', 'delivering', 'delivered', 'failed', 'unknown')),
  attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  last_error text NOT NULL DEFAULT '',
  claimed_at timestamptz,
  delivered_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (run_id, dedup_key)
);

CREATE INDEX IF NOT EXISTS idx_action_intent_pending
  ON analysis_action_intent (run_id, id) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_action_intent_delivering
  ON analysis_action_intent (claimed_at) WHERE status = 'delivering';

COMMENT ON TABLE analysis_action_intent IS
  '后置动作意图：发布事务内登记，提交后由本次执行者按幂等键消费；送达未知登记 unknown，不盲重发。';
