-- 双调度：给运行加调度域与域内展示编号，数据侧与 Agent 侧各自独立递增。
-- 保留原 job_run.id 与所有外键/深链；历史运行不回填编号（dispatch_scope 为 NULL）。

CREATE SEQUENCE job_run_no_data_seq START 1;
CREATE SEQUENCE job_run_no_agent_seq START 1;

ALTER TABLE job_run ADD COLUMN dispatch_scope text;
ALTER TABLE job_run ADD COLUMN dispatch_no bigint;

ALTER TABLE job_run ADD CONSTRAINT job_run_dispatch_scope_check
  CHECK (dispatch_scope IS NULL OR dispatch_scope IN ('data', 'agent'));

-- 同域编号唯一；历史行两列都为空，不受约束影响
CREATE UNIQUE INDEX job_run_dispatch_no_unique
  ON job_run (dispatch_scope, dispatch_no)
  WHERE dispatch_scope IS NOT NULL;

COMMENT ON COLUMN job_run.dispatch_scope IS '调度域：data（数据拉取）/ agent（Agent 分析）；历史运行为 NULL。';
COMMENT ON COLUMN job_run.dispatch_no IS '域内展示编号，按域独立递增；不替代 job_run.id。';
