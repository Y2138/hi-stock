-- 旧任务输出（job_run_output）会随旧任务下线被删除，引用它的业务行不能因此挡住删除。
-- 已有 assessment_output_id 是 ON DELETE SET NULL，这里把 daily_plan_playbook 调整成同一口径；
-- 业务行本身保留，来源由 0218 的 source_run_ref / source_task_code 留痕。
ALTER TABLE daily_plan_playbook DROP CONSTRAINT IF EXISTS daily_plan_playbook_plan_output_id_fkey;
ALTER TABLE daily_plan_playbook ADD CONSTRAINT daily_plan_playbook_plan_output_id_fkey
  FOREIGN KEY (plan_output_id) REFERENCES job_run_output(id) ON DELETE SET NULL;
