-- 邮件投递按事件去重：新工作台按 task 结论入队，没有 job_run_output 可依赖。
-- event_key 由任务运行与任务码组成（如 run:<run_id>:<code>），唯一约束保证重试/重启不重发。
ALTER TABLE email_delivery ADD COLUMN IF NOT EXISTS event_key text;
ALTER TABLE email_delivery ADD COLUMN IF NOT EXISTS task_code text;
ALTER TABLE email_delivery ADD COLUMN IF NOT EXISTS target_date date;

CREATE UNIQUE INDEX IF NOT EXISTS email_delivery_event_key
  ON email_delivery (event_key) WHERE event_key IS NOT NULL;
