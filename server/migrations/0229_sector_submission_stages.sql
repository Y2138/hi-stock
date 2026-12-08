-- 扩展阶段白名单，不改历史回执、内容和幂等键。
ALTER TABLE task_submission DROP CONSTRAINT IF EXISTS task_submission_stage_check;
ALTER TABLE task_submission ADD CONSTRAINT task_submission_stage_check
  CHECK (stage IN ('market_conclusion', 'sector_selection', 'sector_boards', 'sector_candidates', 'sector_complete'));
