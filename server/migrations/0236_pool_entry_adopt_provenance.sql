-- 盘中手动采纳的首次来源必须可回读：重复确认同一标的时按原记录返回，
-- 不用本次请求的 board/branch/submission 拼答案，也不解析自由文本证据当事实。
ALTER TABLE workbench_pool_entry
  ADD COLUMN IF NOT EXISTS adopted_branch_id text,
  ADD COLUMN IF NOT EXISTS adopted_submission_id bigint;

COMMENT ON COLUMN workbench_pool_entry.adopted_branch_id IS
  '盘中手动采纳的冻结分支 id；仅 entry_origin=intraday_confirmed 有值，旧记录为空（未知，不伪造）。';
COMMENT ON COLUMN workbench_pool_entry.adopted_submission_id IS
  '盘中手动采纳时被接受的候选回执 task_submission.id；旧记录为空（未知，不伪造）。';
