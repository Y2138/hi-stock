-- 子 Agent 的任务流程覆盖：默认继承任务级工作流，可按 Agent 单独指定一个流程提示词版本。
-- 版本本身仍存 job_prompt_revision，这里只记录「哪个 Agent 在哪个任务上用哪个 prompt」。
-- 入队时按分支冻结有效修订；改动只影响之后入队的运行，不影响历史与被冻结的运行。

CREATE TABLE agent_task_prompt (
  agent_id bigint NOT NULL REFERENCES agent(id) ON DELETE CASCADE,
  task_code text NOT NULL CHECK (task_code ~ '^[a-z][a-z0-9_]{0,62}$'),
  prompt_id bigint NOT NULL REFERENCES job_prompt(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (agent_id, task_code)
);

CREATE INDEX agent_task_prompt_prompt_idx ON agent_task_prompt (prompt_id);

COMMENT ON TABLE agent_task_prompt IS '子 Agent 任务流程覆盖：没有行表示继承任务级工作流；有行表示该 Agent 在该任务上用自己的提示词版本。';
COMMENT ON COLUMN agent_task_prompt.task_code IS '任务 code，例如 workbench_sector_analysis；与 job_definition.code 对齐。';
