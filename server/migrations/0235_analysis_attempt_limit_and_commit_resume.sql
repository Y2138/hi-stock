-- 12 · E0：真实恢复链的两个缺口。
-- 1) 旧库的 job_run.attempt_count 上限是 2（0007 起就在），新协议要允许第三次及以后领取；
--    旧协议原限制保持不变，绝不清零重用旧代次。
-- 2) committing 崩溃后要能沿真实路径"只核对回执、不重跑模型"续跑，
--    因此给运行加一个持久的续跑阶段标记（领取代次之外单独一列，不占状态机）。

ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_attempt_count_check;
ALTER TABLE job_run ADD CONSTRAINT job_run_attempt_count_check
  CHECK (attempt_count >= 0 AND (attempt_count <= 2 OR pipeline_protocol IS NOT NULL));

COMMENT ON CONSTRAINT job_run_attempt_count_check ON job_run IS
  '旧协议保持 0..2 次尝试；统一流水线按领取代次递增，不设上限（代次只增不减）。';

ALTER TABLE job_run ADD COLUMN IF NOT EXISTS pipeline_resume_stage text;
ALTER TABLE job_run DROP CONSTRAINT IF EXISTS job_run_pipeline_resume_stage_check;
ALTER TABLE job_run ADD CONSTRAINT job_run_pipeline_resume_stage_check
  CHECK (pipeline_resume_stage IS NULL OR pipeline_resume_stage IN ('commit'));

COMMENT ON COLUMN job_run.pipeline_resume_stage IS
  '统一流水线续跑阶段：commit=崩溃在提交阶段，只核对/重做幂等发布，不重新调模型；终态后清空。';
