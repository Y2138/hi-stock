-- B · 大盘手动工具按需纵切：目录区分“预冻结快照”和“工具证据”两种数据模式。
-- 只前向兼容：旧目录行默认 snapshot，原 snapshot_id 非空约束在旧模式继续成立；
-- 新协议不伪造占位快照，snapshot_id 为空，但 data_mode 显式标记，读取方不按 null 猜协议。
-- 不改已落账的 0231，也不回填/删除任何旧快照或目录行。

ALTER TABLE analysis_run_index
  ALTER COLUMN snapshot_id DROP NOT NULL;

ALTER TABLE analysis_run_index
  ADD COLUMN IF NOT EXISTS data_mode text NOT NULL DEFAULT 'snapshot';

ALTER TABLE analysis_run_index
  DROP CONSTRAINT IF EXISTS analysis_run_index_data_mode_check;
ALTER TABLE analysis_run_index
  ADD CONSTRAINT analysis_run_index_data_mode_check
  CHECK (data_mode IN ('snapshot', 'tool_evidence'));

-- 旧模式必须有快照；工具证据模式必须没有快照。空值不再被当成“未冻结”猜协议。
ALTER TABLE analysis_run_index
  DROP CONSTRAINT IF EXISTS analysis_run_index_data_mode_snapshot_check;
ALTER TABLE analysis_run_index
  ADD CONSTRAINT analysis_run_index_data_mode_snapshot_check
  CHECK ((data_mode = 'snapshot') = (snapshot_id IS NOT NULL));

-- 工具证据运行的重试/恢复语义：由服务端领取/恢复时写入，客户端不能自选。
-- 首次执行为 false；显式重试或失主恢复置 true，工具只按原证据回放，缺原证据零取数。
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_replay_only boolean NOT NULL DEFAULT false;

-- 证据协议回执的冻结主分支：task_submission.branch_id 仍按指数分支去重，另存来源主分支。
ALTER TABLE task_submission
  ADD COLUMN IF NOT EXISTS agent_branch_id text;

COMMENT ON COLUMN task_submission.agent_branch_id IS
  '证据协议回执所属的冻结主分支；v1 旧行为为 NULL，读取时不按它过滤。';

COMMENT ON COLUMN job_run.evidence_replay_only IS
  'true=该工具证据运行已被重试/恢复接管，只允许回放原证据；false=首次执行可按需取数。';

COMMENT ON COLUMN analysis_run_index.data_mode IS
  'snapshot=预冻结快照目录（旧模式，必须有 snapshot_id）；tool_evidence=工具按需证据目录（新协议，无最终快照）。';
COMMENT ON COLUMN analysis_run_index.snapshot_id IS
  '冻结快照；snapshot 模式必填，tool_evidence 模式为空，读取方按 data_mode 分流，不按 null 猜协议。';
