-- 三张旧表的「运行 id」本身就是主键，无法置空；改为代理主键 + 来源留痕，历史行全部保留。
-- 这些表只被旧系统写入（新工作台无写入代码），主键语义按原值加唯一约束保留。
ALTER TABLE candidate_selection_result ADD COLUMN IF NOT EXISTS id bigint GENERATED ALWAYS AS IDENTITY;
ALTER TABLE candidate_selection_result ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE candidate_selection_result ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE candidate_selection_result t SET source_run_ref = r.id::text, source_task_code = d.code
  FROM job_run r JOIN job_definition d ON d.id = r.job_id
 WHERE t.job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE candidate_selection_result DROP CONSTRAINT IF EXISTS candidate_selection_result_pkey;
ALTER TABLE candidate_selection_result ADD CONSTRAINT candidate_selection_result_pkey PRIMARY KEY (id);
ALTER TABLE candidate_selection_result ADD CONSTRAINT candidate_selection_result_run_key UNIQUE (job_run_id);
ALTER TABLE candidate_selection_result ALTER COLUMN job_run_id DROP NOT NULL;
ALTER TABLE candidate_selection_result DROP CONSTRAINT IF EXISTS candidate_selection_result_job_run_id_fkey;
ALTER TABLE candidate_selection_result ADD CONSTRAINT candidate_selection_result_job_run_id_fkey
  FOREIGN KEY (job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

ALTER TABLE strategy_candidate_shortlist ADD COLUMN IF NOT EXISTS id bigint GENERATED ALWAYS AS IDENTITY;
ALTER TABLE strategy_candidate_shortlist ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE strategy_candidate_shortlist ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE strategy_candidate_shortlist t SET source_run_ref = r.id::text, source_task_code = d.code
  FROM job_run r JOIN job_definition d ON d.id = r.job_id
 WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE strategy_candidate_shortlist DROP CONSTRAINT IF EXISTS strategy_candidate_shortlist_pkey;
ALTER TABLE strategy_candidate_shortlist ADD CONSTRAINT strategy_candidate_shortlist_pkey PRIMARY KEY (id);
ALTER TABLE strategy_candidate_shortlist ADD CONSTRAINT strategy_candidate_shortlist_run_key UNIQUE (source_job_run_id);
ALTER TABLE strategy_candidate_shortlist ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE strategy_candidate_shortlist DROP CONSTRAINT IF EXISTS strategy_candidate_shortlist_source_job_run_id_fkey;
ALTER TABLE strategy_candidate_shortlist ADD CONSTRAINT strategy_candidate_shortlist_source_job_run_id_fkey
  FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

ALTER TABLE weekly_review_snapshot ADD COLUMN IF NOT EXISTS id bigint GENERATED ALWAYS AS IDENTITY;
ALTER TABLE weekly_review_snapshot ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE weekly_review_snapshot ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE weekly_review_snapshot t SET source_run_ref = r.id::text, source_task_code = d.code
  FROM job_run r JOIN job_definition d ON d.id = r.job_id
 WHERE t.run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE weekly_review_snapshot DROP CONSTRAINT IF EXISTS weekly_review_snapshot_pkey;
ALTER TABLE weekly_review_snapshot ADD CONSTRAINT weekly_review_snapshot_pkey PRIMARY KEY (id);
ALTER TABLE weekly_review_snapshot ADD CONSTRAINT weekly_review_snapshot_run_key UNIQUE (run_id);
ALTER TABLE weekly_review_snapshot ALTER COLUMN run_id DROP NOT NULL;
ALTER TABLE weekly_review_snapshot DROP CONSTRAINT IF EXISTS weekly_review_snapshot_run_id_fkey;
ALTER TABLE weekly_review_snapshot ADD CONSTRAINT weekly_review_snapshot_run_id_fkey
  FOREIGN KEY (run_id) REFERENCES job_run(id) ON DELETE SET NULL;
