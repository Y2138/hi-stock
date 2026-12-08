-- 双调度独立心跳：数据侧与 Agent 侧各自一行，重启互不覆盖。
-- 不复用 job_worker_status：那张表的 code 外键指向 job_definition，
-- 为了一个纯运行状态往任务表里塞假任务会污染任务列表。
CREATE TABLE scheduler_heartbeat (
  scope text PRIMARY KEY CHECK (scope IN ('data', 'agent', 'both')),
  status text NOT NULL DEFAULT 'idle' CHECK (status IN ('idle', 'running', 'success', 'failed')),
  last_tick_at timestamptz,
  last_summary text,
  error text,
  updated_at timestamptz NOT NULL DEFAULT now()
);
