-- 12 · E0：正式计划不被在途手工运行吞掉；领取按 attempt_count 做代次护栏。
-- 只向前：只改索引，不动列与已应用迁移（0231 的索引定义保留在历史文件中）。

-- 1) 原子防抖只约束"同一任务同一范围的一次触发"（手工/重试）。
--    计划行自带唯一的计划发生键 (job_id, account_id, scheduled_for)，重复 tick 由它拒绝；
--    若把它也塞进这条索引，在途手工运行会让到点的正式计划插不进来，等于吞掉正式版。
DROP INDEX IF EXISTS job_run_active_scope_unique;
CREATE UNIQUE INDEX IF NOT EXISTS job_run_active_scope_unique
  ON job_run (job_id, scope_key)
  WHERE status IN ('queued', 'acquiring', 'running', 'committing')
    AND scheduled_for IS NULL
    AND COALESCE(run_snapshot->>'shadow_product', 'false') <> 'true';

-- 2) 崩溃恢复扫描：只找新协议下的活动行，按状态过滤。
CREATE INDEX IF NOT EXISTS idx_job_run_pipeline_active
  ON job_run (status, id)
  WHERE pipeline_protocol IS NOT NULL
    AND status IN ('acquiring', 'running', 'committing');

-- ponytail: 计划行不再等手工运行释放，而是各自按发生键排队并行；手工版策略恒为 none，
-- 自动入池/通知只由正式定时版写，因此并行不会双写业务。若日后需要"严格串行同一范围"，
-- 再加 pending 计划状态与释放后补受理，而不是把计划塞回这条索引里丢计划。
COMMENT ON INDEX job_run_active_scope_unique IS
  '同任务同范围的在途触发唯一；计划行按 scheduled_for 自身唯一键去重，不参与这条索引。';
