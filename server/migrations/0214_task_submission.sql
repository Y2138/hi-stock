-- 分支提交：Agent 通过工具提交结构化结论，按 (run_id, branch_id, stage, schema_version) 唯一。
-- 相同内容重复提交返回原回执；不同内容返回 409，修订另开一条（version_no 递增）。
CREATE TABLE IF NOT EXISTS task_submission (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  run_id bigint NOT NULL REFERENCES job_run(id) ON DELETE CASCADE,
  task_code text NOT NULL,
  branch_id text NOT NULL,
  stage text NOT NULL,
  schema_version text NOT NULL,
  version_no integer NOT NULL DEFAULT 1,
  agent_id bigint,
  agent_version_id bigint,
  model_id bigint,
  content jsonb NOT NULL,
  digest text NOT NULL,
  received_at timestamp with time zone NOT NULL DEFAULT now(),
  CONSTRAINT task_submission_stage_check CHECK (stage IN ('market_conclusion', 'sector_selection')),
  CONSTRAINT task_submission_version_check CHECK (version_no >= 1)
);

-- 同一分支同一阶段：每次提交只留一条“现行版本”，修订递增 version_no 并保留历史
CREATE UNIQUE INDEX IF NOT EXISTS task_submission_current_unique
  ON task_submission (run_id, branch_id, stage, schema_version, version_no);

COMMENT ON TABLE task_submission IS 'Agent 工具提交的结构化结论；幂等键为 run_id+branch_id+stage+schema_version+version_no';
