-- 03 · 全局记忆：有效期/注入条数改为可配置参数（默认待确认），并支持“被反例推翻”的可回查标记。
-- 只新增列与约束，不改 0205；默认值仅作初值，是否作为正式规则由用户确认。

ALTER TABLE system_setting ADD COLUMN IF NOT EXISTS memory_policy jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE system_setting DROP CONSTRAINT IF EXISTS system_setting_memory_policy_check;
ALTER TABLE system_setting ADD CONSTRAINT system_setting_memory_policy_check
  CHECK (jsonb_typeof(memory_policy) = 'object');

-- 反例来源：recap:<job_run_id>:<artifact_version_id>#<evidence_ref>；非空即不再注入。
ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS refuted_by_ref text;
CREATE INDEX IF NOT EXISTS agent_memory_refuted_idx
  ON agent_memory_artifact (refuted_by_ref) WHERE refuted_by_ref IS NOT NULL;

COMMENT ON COLUMN system_setting.memory_policy IS '记忆参数：validity_days/stale_days/inject_limit/pending_confirmation；默认值待用户确认。';
COMMENT ON COLUMN agent_memory_artifact.refuted_by_ref IS '推翻该记忆的正式复盘与证据引用，格式 recap:<run>:<version>#<ref>。';
