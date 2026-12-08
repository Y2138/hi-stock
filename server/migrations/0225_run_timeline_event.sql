-- 运行详情时间线：把每一步模型调用与工具调用落成事件，失败运行也能回看卡在哪。
-- 与 agent_run_metric 分开：那张表是运行级汇总，这里是一次运行的过程事件。
CREATE TABLE run_timeline_event (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  run_id bigint NOT NULL REFERENCES job_run(id) ON DELETE CASCADE,
  branch_id text,
  stage text,
  attempt integer NOT NULL DEFAULT 0,
  seq integer NOT NULL,
  kind text NOT NULL CHECK (kind IN ('model', 'tool', 'failure', 'ready')),
  name text,
  status text,
  duration_ms integer,
  payload jsonb NOT NULL DEFAULT '{}'::jsonb,
  occurred_at timestamptz NOT NULL DEFAULT now()
);

-- 同一运行、分支、尝试、序号只记一次：重试与重复回调只推进一次
CREATE UNIQUE INDEX run_timeline_event_unique
  ON run_timeline_event (run_id, coalesce(branch_id, ''), attempt, seq, kind);

CREATE INDEX run_timeline_event_run_time ON run_timeline_event (run_id, occurred_at);
