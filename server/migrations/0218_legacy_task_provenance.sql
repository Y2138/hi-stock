-- 旧系统任务下线：业务历史不能跟着运行一起消失，也不能挡住删运行。
-- 做法：来源写进数据（source_run_ref / source_task_code），FK 改可空并 ON DELETE SET NULL。
-- 只处理外键列不在主键里的表；candidate_selection_result / strategy_candidate_shortlist /
-- weekly_review_snapshot 用运行 id 作主键，无法置空，需要单独重建主键后再处理。

-- auction_scope_assessment
ALTER TABLE auction_scope_assessment ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE auction_scope_assessment ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE auction_scope_assessment t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE auction_scope_assessment ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE auction_scope_assessment DROP CONSTRAINT IF EXISTS auction_scope_assessment_source_job_run_id_fkey;
ALTER TABLE auction_scope_assessment ADD CONSTRAINT auction_scope_assessment_source_job_run_id_fkey FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- daily_plan_playbook
ALTER TABLE daily_plan_playbook ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE daily_plan_playbook ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE daily_plan_playbook t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE daily_plan_playbook ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE daily_plan_playbook DROP CONSTRAINT IF EXISTS daily_plan_playbook_source_job_run_id_fkey;
ALTER TABLE daily_plan_playbook ADD CONSTRAINT daily_plan_playbook_source_job_run_id_fkey FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- daily_plan_scenario
ALTER TABLE daily_plan_scenario ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE daily_plan_scenario ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE daily_plan_scenario t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE daily_plan_scenario ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE daily_plan_scenario DROP CONSTRAINT IF EXISTS daily_plan_scenario_source_job_run_id_fkey;
ALTER TABLE daily_plan_scenario ADD CONSTRAINT daily_plan_scenario_source_job_run_id_fkey FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- daily_plan_market_forecast
ALTER TABLE daily_plan_market_forecast ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE daily_plan_market_forecast ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE daily_plan_market_forecast t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE daily_plan_market_forecast ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE daily_plan_market_forecast DROP CONSTRAINT IF EXISTS daily_plan_market_forecast_source_job_run_id_fkey;
ALTER TABLE daily_plan_market_forecast ADD CONSTRAINT daily_plan_market_forecast_source_job_run_id_fkey FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- daily_plan_auction_assessment
ALTER TABLE daily_plan_auction_assessment ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE daily_plan_auction_assessment ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE daily_plan_auction_assessment t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE daily_plan_auction_assessment ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE daily_plan_auction_assessment DROP CONSTRAINT IF EXISTS daily_plan_auction_assessment_source_job_run_id_fkey;
ALTER TABLE daily_plan_auction_assessment ADD CONSTRAINT daily_plan_auction_assessment_source_job_run_id_fkey FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- daily_plan_evening_preview
ALTER TABLE daily_plan_evening_preview ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE daily_plan_evening_preview ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE daily_plan_evening_preview t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.source_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE daily_plan_evening_preview ALTER COLUMN source_job_run_id DROP NOT NULL;
ALTER TABLE daily_plan_evening_preview DROP CONSTRAINT IF EXISTS daily_plan_evening_preview_source_job_run_id_fkey;
ALTER TABLE daily_plan_evening_preview ADD CONSTRAINT daily_plan_evening_preview_source_job_run_id_fkey FOREIGN KEY (source_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- strategy_evaluation_run
ALTER TABLE strategy_evaluation_run ADD COLUMN IF NOT EXISTS source_run_ref text;
ALTER TABLE strategy_evaluation_run ADD COLUMN IF NOT EXISTS source_task_code text;
UPDATE strategy_evaluation_run t SET source_run_ref = r.id::text, source_task_code = d.code
   FROM job_run r JOIN job_definition d ON d.id = r.job_id
  WHERE t.requested_by_job_run_id = r.id AND t.source_run_ref IS NULL;
ALTER TABLE strategy_evaluation_run ALTER COLUMN requested_by_job_run_id DROP NOT NULL;
ALTER TABLE strategy_evaluation_run DROP CONSTRAINT IF EXISTS strategy_evaluation_run_requested_by_job_run_id_fkey;
ALTER TABLE strategy_evaluation_run ADD CONSTRAINT strategy_evaluation_run_requested_by_job_run_id_fkey FOREIGN KEY (requested_by_job_run_id) REFERENCES job_run(id) ON DELETE SET NULL;

-- 这些表只被旧系统写入，新工作台不写；写入约束与唯一性不变。
