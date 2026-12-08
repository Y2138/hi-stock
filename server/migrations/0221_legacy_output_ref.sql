-- 旧任务输出行随任务下线删除后，业务历史里原本直连的输出编号不能丢。
-- 新增 source_output_ref 作为历史留痕（不再有外键，指向已下线的输出行 id）。
ALTER TABLE portfolio_position_change ADD COLUMN IF NOT EXISTS source_output_ref bigint;
ALTER TABLE daily_plan_playbook ADD COLUMN IF NOT EXISTS source_output_ref bigint;
ALTER TABLE auction_scope_assessment ADD COLUMN IF NOT EXISTS source_output_ref bigint;
ALTER TABLE daily_plan_auction_assessment ADD COLUMN IF NOT EXISTS source_output_ref bigint;
