-- 跨进程供应商配额：一个库一把令牌，data 与 agent 两个调度进程共用同一条 3 秒间隔。
-- 进程内限流器（sharedHithinkRequestScheduler）只能约束自己进程，两个进程各自 3 秒会让实际并发翻倍。
CREATE TABLE vendor_rate_slot (
  vendor text PRIMARY KEY,
  last_release_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO vendor_rate_slot (vendor, last_release_at) VALUES ('hithink', now() - interval '10 seconds')
ON CONFLICT (vendor) DO NOTHING;
