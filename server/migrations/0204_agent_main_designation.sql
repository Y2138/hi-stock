-- 02 · 全局主 Agent：全库只能有一个；负责大盘分析与接手已有关注。
-- 只新增列与部分唯一索引，不改 0202/0203，不带初始数据。

ALTER TABLE agent
  ADD COLUMN IF NOT EXISTS is_main boolean NOT NULL DEFAULT false;

CREATE UNIQUE INDEX IF NOT EXISTS agent_main_unique
  ON agent (is_main) WHERE is_main;
