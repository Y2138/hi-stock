-- 03 · 全局记忆：来源精确可核 + 适用范围结构化 + 版本号。
-- 复盘产物属于 job_run 而不是聊天会话，原 source_session_id NOT NULL 会逼着伪造会话；
-- 这里放宽为可空，改用 review_ref（复盘 run/version）精确定位来源，只放宽不删列。
-- 已应用的 0202/0203/0204 不动；本迁移只向前。

ALTER TABLE agent_memory_artifact ALTER COLUMN source_session_id DROP NOT NULL;

-- 复盘来源精确引用：recap:<job_run_id>:<artifact_version_id>。
ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS review_ref text;

-- 适用范围：{kind:'market'|'agent'|'instrument', ...}，供按范围自动注入。
ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS applies_to jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE agent_memory_artifact DROP CONSTRAINT IF EXISTS agent_memory_artifact_applies_to_check;
ALTER TABLE agent_memory_artifact ADD CONSTRAINT agent_memory_artifact_applies_to_check
  CHECK (jsonb_typeof(applies_to) = 'object');

-- 记忆版本：同一主题升版时递增，运行记录据此引用“当时引用的版本”。
ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS memory_version integer NOT NULL DEFAULT 1;
ALTER TABLE agent_memory_artifact DROP CONSTRAINT IF EXISTS agent_memory_artifact_memory_version_check;
ALTER TABLE agent_memory_artifact ADD CONSTRAINT agent_memory_artifact_memory_version_check
  CHECK (memory_version >= 1);

CREATE INDEX IF NOT EXISTS agent_memory_applies_kind_idx
  ON agent_memory_artifact ((applies_to->>'kind'), status, last_verified_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS agent_memory_review_ref_idx
  ON agent_memory_artifact (review_ref) WHERE review_ref IS NOT NULL;

COMMENT ON COLUMN agent_memory_artifact.review_ref IS '可核来源：recap:<job_run_id>:<artifact_version_id>；无会话复盘不伪造 chat_session。';
COMMENT ON COLUMN agent_memory_artifact.applies_to IS '适用范围对象；大盘记忆为 {kind:"market"}，后续 Agent/标的按 kind 扩展。';
