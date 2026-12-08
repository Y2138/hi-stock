-- 运行快照：创建 job_run 时一次冻结任务配置版本、分支 Agent/提示词/模型、工具清单与事实截止。
-- 只记录非密钥信息；改配置只影响之后的运行，重试沿用本次快照。
ALTER TABLE job_run ADD COLUMN IF NOT EXISTS run_snapshot jsonb NOT NULL DEFAULT '{}'::jsonb;

COMMENT ON COLUMN job_run.run_snapshot IS '本次运行冻结的配置/Agent/提示词/工具/事实截止；空对象表示旧版本运行未记录快照';
