-- 02 · Agent 版本冻结模型配置（非敏感）：模型参数事后修改不得改写旧版本。
-- 只新增列，不改已应用的 0202；密钥不进入本列，只存可核标识与上限。

ALTER TABLE agent_version
  ADD COLUMN IF NOT EXISTS model_snapshot jsonb
  CHECK (model_snapshot IS NULL OR jsonb_typeof(model_snapshot) = 'object');
