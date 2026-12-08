-- 预置身份与稳定预置键的映射：身份由键识别，显示名可因同名冲突而区分。
-- 同一键只能对应一个身份；一个身份也只能属于一个预置键。

CREATE TABLE agent_preset (
  preset_key text PRIMARY KEY CHECK (length(btrim(preset_key)) BETWEEN 1 AND 64),
  agent_id bigint NOT NULL UNIQUE REFERENCES agent(id) ON DELETE RESTRICT,
  kind text NOT NULL CHECK (kind IN ('main', 'subagent')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE agent_preset IS '预置身份映射：preset_key 稳定识别系统身份，显示名冲突时加区分后缀但键不变。';
