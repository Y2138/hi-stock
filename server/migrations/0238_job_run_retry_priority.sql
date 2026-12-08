-- 调度优先级：显式「只重试失败分支」必须与系统失主恢复区分开。
-- attempt_count 会被失主恢复递增，不能用来猜「是否用户显式重试」；
-- 这里单独记下用户显式重试对应的那一次尝试号，仅当排队行的 attempt_count 等于它时按 P3 排序。
-- 原始 trigger_kind / 适用日 / run 与 snapshot 身份 / 正式资格 / 副作用口径一律不改。
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS retry_requested_attempt integer;

COMMENT ON COLUMN job_run.retry_requested_attempt IS
  '用户显式「只重试失败分支」对应的尝试号；排队且 attempt_count 相等时按 P3 排序。失主恢复不写这一列。';
