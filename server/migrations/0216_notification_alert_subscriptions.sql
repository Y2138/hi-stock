-- 数据失败/缺口告警作为独立订阅事件：与任务结论分开勾选、分开发送。
ALTER TABLE notification_setting ADD COLUMN IF NOT EXISTS alert_codes text[] NOT NULL DEFAULT '{}';
ALTER TABLE email_notification_setting ADD COLUMN IF NOT EXISTS alert_codes text[] NOT NULL DEFAULT '{}';
