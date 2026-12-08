-- 模型调用总配额：跨进程、跨任务共享的一组槽位（一个库一组），
-- 与任务执行槽分开：任务获准执行不代表能同时发起模型请求。
-- 槽位数量就是配置：初始 3 个，单个任务最多并行 2 支，因此一个板块任务不会占满全部配额。
-- holder 为空或租约过期即可被抢占：进程崩溃不会永久占槽（故障释放）。
CREATE TABLE IF NOT EXISTS model_call_slot (
  id integer PRIMARY KEY,
  holder text,
  acquired_at timestamptz,
  expires_at timestamptz
);

INSERT INTO model_call_slot (id) VALUES (1), (2), (3) ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE model_call_slot IS 'Agent 模型请求并发配额：一行一个槽位，跨进程共享；行数为 0 表示未配置配额。';
COMMENT ON COLUMN model_call_slot.holder IS '当前持有者（进程/任务/分支标识）；为空表示空闲。';
COMMENT ON COLUMN model_call_slot.expires_at IS '租约到期时间：超过即可被抢占，用于进程崩溃后的故障释放。';
