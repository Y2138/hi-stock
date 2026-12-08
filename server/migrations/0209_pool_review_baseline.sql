-- 07 · 关注池复核基线：手动交回不改原始来源版本，另存“当前复核基线”。
-- 原产出版本（agent_version_id）保持不可更改，只新增一列记录交回后的复核基线版本。

ALTER TABLE workbench_pool_entry
  ADD COLUMN IF NOT EXISTS review_baseline_version_id bigint REFERENCES agent_version(id) ON DELETE RESTRICT;

COMMENT ON COLUMN workbench_pool_entry.agent_version_id IS '原产出 Agent 版本，入池后不可更改。';
COMMENT ON COLUMN workbench_pool_entry.review_baseline_version_id IS '手动交回时对齐的复核基线版本；不改写原产出版本。';
