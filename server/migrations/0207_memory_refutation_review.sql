-- 03 · 全局记忆：反例核实只暂停引用、不代替用户归档。
-- 0206 的 refuted_by_ref 表示“已核实的反例”，本迁移补充冲突说明与未核实声明两列，
-- 并把记忆自身的失效条件落列，便于核对反例与适用条件是否真的冲突。只新增列。

ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS invalidation text;
ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS refutation_conflict text;
ALTER TABLE agent_memory_artifact ADD COLUMN IF NOT EXISTS refutation_pending_ref text;

CREATE INDEX IF NOT EXISTS agent_memory_refutation_pending_idx
  ON agent_memory_artifact (refutation_pending_ref) WHERE refutation_pending_ref IS NOT NULL;

COMMENT ON COLUMN agent_memory_artifact.invalidation IS '该记忆的失效/反例条件，反例核实要与之对照。';
COMMENT ON COLUMN agent_memory_artifact.refutation_conflict IS '已核实反例与本条失效条件/适用范围的冲突说明（复盘事实）。';
COMMENT ON COLUMN agent_memory_artifact.refutation_pending_ref IS '未核实的反例声明，只进待核建议，不暂停引用、不宣称推翻。';
