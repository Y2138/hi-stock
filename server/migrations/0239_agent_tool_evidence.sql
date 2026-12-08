-- 2.0 按需取数：工具级证据（只追加，供排查与重试；不是页面快照）
-- 设计见 specs/数据分析工作台架构重构/评审说明.md §五。
-- 与旧 analysis_snapshot 并存：旧快照不回填、不删除；新协议不再造最终快照。
-- 唯一键 = 运行 + 分支 + 工具与版本 + 算法版本 + 规范化请求 + 截面（scope_key）。
-- attempt 只作迟到写入护栏：同一键下不允许更小的 attempt 覆盖已落证据。
--
-- 时点模型（评审 §八 1 修正）：
--   job_run.evidence_anchor_at  运行行情锚点（本次运行认可的市场时点，如收盘截面）
--   job_run.evidence_cutoff_at  可信信息可得截止（该时点之后发布的数据不得进入本运行）
--   agent_tool_evidence.as_of   本条数据自身的业务时点（bar_date / 报价时刻）
--   agent_tool_evidence.available_at 本条数据版本变为可得的时刻，必须 <= 截止
-- 当前报价必须与锚点同一截面；历史日线可以早于锚点，但版本必须在截止前可得。

CREATE TABLE IF NOT EXISTS agent_tool_evidence (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  run_id bigint NOT NULL REFERENCES job_run(id) ON DELETE CASCADE,
  branch_id text NOT NULL CHECK (length(btrim(branch_id)) BETWEEN 1 AND 120),
  tool_name text NOT NULL CHECK (length(btrim(tool_name)) BETWEEN 1 AND 80),
  tool_version text NOT NULL CHECK (length(btrim(tool_version)) BETWEEN 1 AND 40),
  algo_version text NOT NULL CHECK (length(btrim(algo_version)) BETWEEN 1 AND 40),
  -- 规范化请求（键排序、去 undefined、数字规范化）的 sha256；查重与回放一致性的依据
  request_hash text NOT NULL CHECK (request_hash ~ '^[0-9a-f]{64}$'),
  request_json jsonb NOT NULL,
  scope_key text NOT NULL CHECK (length(btrim(scope_key)) BETWEEN 1 AND 200),
  -- 数据自身的业务时点：行情/消息自身的业务时点，不是抓取时刻
  as_of timestamptz NOT NULL,
  -- 本条数据版本可被知道的时刻；必须不晚于运行的可信截止
  available_at timestamptz NOT NULL,
  data_kind text NOT NULL CHECK (data_kind IN ('quote', 'historical_bar')),
  source text NOT NULL CHECK (length(btrim(source)) BETWEEN 1 AND 120),
  data_version text NOT NULL DEFAULT '',
  -- 只保存本次实际交给模型的必要数据与缺项，不存整库或整段会话
  payload_json jsonb NOT NULL,
  gaps_json jsonb NOT NULL DEFAULT '[]'::jsonb,
  attempt integer NOT NULL CHECK (attempt >= 0),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (run_id, branch_id, tool_name, tool_version, algo_version, request_hash, scope_key)
);

CREATE INDEX IF NOT EXISTS idx_agent_tool_evidence_run
  ON agent_tool_evidence (run_id, branch_id, id);

COMMENT ON TABLE agent_tool_evidence IS
  '统一 Agent 内核的工具级证据：先落库再返回；同键重放返回原行，迟到或截止后发布的数据被拒绝；旧快照不回填。';
COMMENT ON COLUMN agent_tool_evidence.available_at IS
  '数据版本可得时刻；必须 <= job_run.evidence_cutoff_at，用于拒绝晚发布修订。';
COMMENT ON COLUMN agent_tool_evidence.data_kind IS
  'quote=当前报价（必须与运行锚点同截面）；historical_bar=历史日线（可早于锚点，但版本须在截止前可得）。';

-- 运行级绑定保留在既有运行行上：不另建截面表，旧运行这些列保持 NULL。
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_scope_key text;
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_anchor_at timestamptz;
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_cutoff_at timestamptz;
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_source text;
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_data_version text;
ALTER TABLE job_run
  ADD COLUMN IF NOT EXISTS evidence_attempt integer;

COMMENT ON COLUMN job_run.evidence_scope_key IS
  '新协议工具证据的截面口径；NULL 表示旧协议运行，不做工具证据绑定。';
COMMENT ON COLUMN job_run.evidence_anchor_at IS
  '本次运行的行情锚点（市场时点）；当前报价必须与它同一截面。';
COMMENT ON COLUMN job_run.evidence_cutoff_at IS
  '本次运行可信的信息可得截止；之后发布的数据版本不得写入证据。';
COMMENT ON COLUMN job_run.evidence_source IS
  '首个有效证据绑定的来源。';
COMMENT ON COLUMN job_run.evidence_data_version IS
  '首个有效证据绑定的数据版本描述。';
COMMENT ON COLUMN job_run.evidence_attempt IS
  '绑定时运行领取代次，用于审计。';

-- 迟到写入护栏：同一 (run, branch, tool…, request, scope) 已有更大 attempt 时拒绝更小的写入。
CREATE OR REPLACE FUNCTION agent_tool_evidence_reject_late_attempt() RETURNS trigger AS $$
DECLARE
  newest integer;
BEGIN
  SELECT max(attempt) INTO newest
    FROM agent_tool_evidence
   WHERE run_id = NEW.run_id AND branch_id = NEW.branch_id
     AND tool_name = NEW.tool_name AND tool_version = NEW.tool_version
     AND algo_version = NEW.algo_version AND request_hash = NEW.request_hash
     AND scope_key = NEW.scope_key;
  IF newest IS NOT NULL AND NEW.attempt < newest THEN
    RAISE EXCEPTION 'LATE_ATTEMPT: 已有 attempt=% 的证据，拒绝迟到的 attempt=%', newest, NEW.attempt
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS agent_tool_evidence_late_attempt ON agent_tool_evidence;
CREATE TRIGGER agent_tool_evidence_late_attempt
  BEFORE INSERT ON agent_tool_evidence
  FOR EACH ROW EXECUTE FUNCTION agent_tool_evidence_reject_late_attempt();

-- 运行级护栏：必须已绑定截面；代次/状态/截面一致；截止后发布的数据拒绝进入证据。
-- committing 之后不再接受新事实，避免提交阶段混入未定稿数据。
CREATE OR REPLACE FUNCTION agent_tool_evidence_guard_run_attempt() RETURNS trigger AS $$
DECLARE
  current_status text;
  current_attempt integer;
  bound_scope text;
  bound_anchor timestamptz;
  bound_cutoff timestamptz;
BEGIN
  SELECT status, attempt_count, evidence_scope_key, evidence_anchor_at, evidence_cutoff_at
    INTO current_status, current_attempt, bound_scope, bound_anchor, bound_cutoff
    FROM job_run WHERE id = NEW.run_id FOR SHARE;
  IF current_status IS NULL THEN
    RAISE EXCEPTION 'RUN_NOT_FOUND: 运行 % 不存在', NEW.run_id USING ERRCODE = 'foreign_key_violation';
  END IF;
  IF NEW.attempt <> current_attempt THEN
    RAISE EXCEPTION 'STALE_ATTEMPT: 运行当前代次=% ，拒绝写入 attempt=%', current_attempt, NEW.attempt
      USING ERRCODE = 'check_violation';
  END IF;
  IF current_status NOT IN ('acquiring', 'running') THEN
    RAISE EXCEPTION 'RUN_NOT_ACTIVE: 运行状态 % 不接受新证据', current_status USING ERRCODE = 'check_violation';
  END IF;
  IF bound_scope IS NULL OR bound_anchor IS NULL OR bound_cutoff IS NULL THEN
    RAISE EXCEPTION 'CROSS_SECTION_UNBOUND: 运行尚未绑定截面，拒绝写入证据'
      USING ERRCODE = 'check_violation';
  END IF;
  IF NEW.scope_key <> bound_scope THEN
    RAISE EXCEPTION 'CROSS_SECTION_MISMATCH: 运行已绑定截面 %，拒绝 %', bound_scope, NEW.scope_key
      USING ERRCODE = 'check_violation';
  END IF;
  IF NEW.available_at > bound_cutoff THEN
    RAISE EXCEPTION 'CROSS_SECTION_LATE: 数据可得 % 晚于可信截止 %', NEW.available_at, bound_cutoff
      USING ERRCODE = 'check_violation';
  END IF;
  IF NEW.data_kind = 'quote' AND NEW.as_of <> bound_anchor THEN
    RAISE EXCEPTION 'CROSS_SECTION_MISMATCH: 当前报价时点 % 与运行锚点 % 不同截面', NEW.as_of, bound_anchor
      USING ERRCODE = 'check_violation';
  END IF;
  IF NEW.data_kind = 'historical_bar' AND NEW.as_of > bound_anchor THEN
    RAISE EXCEPTION 'CROSS_SECTION_MISMATCH: 历史日线 % 晚于运行锚点 %', NEW.as_of, bound_anchor
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS agent_tool_evidence_guard_run_attempt ON agent_tool_evidence;
CREATE TRIGGER agent_tool_evidence_guard_run_attempt
  BEFORE INSERT ON agent_tool_evidence
  FOR EACH ROW EXECUTE FUNCTION agent_tool_evidence_guard_run_attempt();
