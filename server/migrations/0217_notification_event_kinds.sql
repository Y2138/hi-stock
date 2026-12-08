-- 新工作台事件：投递行的 kind 是任务码（结论）或 alert:<任务码>（失败/缺口告警）。
-- 旧约束只允许历史 kind，会直接挡住入队；这里按"事件种类"重写，保留旧值仍合法。
ALTER TABLE notification_delivery DROP CONSTRAINT IF EXISTS notification_delivery_kind_check;
ALTER TABLE notification_delivery ADD CONSTRAINT notification_delivery_kind_check
  CHECK (kind ~ '^(alert:)?[a-z][a-z0-9_]*$');

-- 邮件投递：结论(agent_result)、测试(test)、告警(alert) 三种事件；
-- 旧产物行仍靠 output_id，新事件行靠 event_key，二者至少要有一个身份。
ALTER TABLE email_delivery DROP CONSTRAINT IF EXISTS email_delivery_kind_check;
ALTER TABLE email_delivery ADD CONSTRAINT email_delivery_kind_check
  CHECK (kind IN ('agent_result', 'test', 'alert'));

ALTER TABLE email_delivery DROP CONSTRAINT IF EXISTS email_delivery_check;
ALTER TABLE email_delivery ADD CONSTRAINT email_delivery_check CHECK (
  (kind = 'agent_result' AND (output_id IS NOT NULL OR event_key IS NOT NULL))
  OR (kind = 'alert' AND event_key IS NOT NULL)
  OR kind = 'test'
);
