-- 盘后双段：盘面解读作为独立提交阶段，与逐指数预期同一次运行、同一上下文。
-- 只扩展阶段白名单，不改历史回执、内容和幂等键。
ALTER TABLE task_submission DROP CONSTRAINT IF EXISTS task_submission_stage_check;
ALTER TABLE task_submission ADD CONSTRAINT task_submission_stage_check
  CHECK (stage IN ('market_conclusion', 'market_commentary', 'sector_selection',
                   'sector_boards', 'sector_candidates', 'sector_complete'));
