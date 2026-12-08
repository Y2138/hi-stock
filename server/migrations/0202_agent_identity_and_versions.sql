-- 02 · Agent 身份与不可变版本（新增正向迁移，不修改既有表/枚举）
-- 身份 = 稳定主体（名称、启停）；版本 = 不可变快照（提示词版本、模型、工具权限）。
-- 六个子 Agent 只作可复制模板，不写进 CHECK 或初始数据；后续可自由增加同类身份。

CREATE TABLE agent (
  id bigserial PRIMARY KEY,
  name text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 60),
  status text NOT NULL DEFAULT 'enabled' CHECK (status IN ('enabled', 'disabled')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX agent_name_key ON agent (lower(name));

CREATE TABLE agent_version (
  id bigserial PRIMARY KEY,
  agent_id bigint NOT NULL REFERENCES agent(id) ON DELETE RESTRICT,
  version_no integer NOT NULL CHECK (version_no >= 1),
  prompt_revision_id bigint REFERENCES job_prompt_revision(id) ON DELETE RESTRICT,
  model_id bigint REFERENCES llm_model(id) ON DELETE RESTRICT,
  tools jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(tools) = 'array'),
  change_summary text,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (agent_id, version_no)
);

CREATE INDEX agent_version_agent_idx ON agent_version (agent_id, version_no DESC);
