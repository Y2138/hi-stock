-- 概念板块独立目录与不可变成分快照。
-- 旧 market_board 里的概念只做单向导入；新写入一律落这三张表。
-- 成分按「观测批次 + 内容校验」不可变，历史查询按可得时点与截止时间选最近快照。

CREATE TABLE market_concept (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  source text NOT NULL CHECK (length(btrim(source)) BETWEEN 1 AND 32),
  source_code text NOT NULL CHECK (length(btrim(source_code)) BETWEEN 1 AND 64),
  instrument_id bigint NOT NULL REFERENCES market_instrument(id) ON DELETE RESTRICT,
  name text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 64),
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
  source_updated_at timestamptz,
  last_catalog_batch text,
  notes text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (source, source_code)
);

CREATE INDEX market_concept_instrument_idx ON market_concept (instrument_id);
CREATE INDEX market_concept_status_idx ON market_concept (source, status);

COMMENT ON TABLE market_concept IS '概念板块独立目录：按来源代码建档，重名概念各自身份；关联 market_instrument 用于行情与弹窗。';

CREATE TABLE market_concept_snapshot (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  concept_id bigint NOT NULL REFERENCES market_concept(id) ON DELETE RESTRICT,
  fetch_run_id bigint REFERENCES market_fetch_run(id) ON DELETE SET NULL,
  observed_at timestamptz NOT NULL,
  available_at timestamptz NOT NULL,
  effective_date date,
  content_sha256 text NOT NULL CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
  member_count integer NOT NULL CHECK (member_count >= 0),
  revision_no integer NOT NULL DEFAULT 1 CHECK (revision_no >= 1),
  notes text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (concept_id, observed_at, content_sha256)
);

CREATE INDEX market_concept_snapshot_lookup_idx
  ON market_concept_snapshot (concept_id, available_at DESC, id DESC);
CREATE INDEX market_concept_snapshot_available_idx
  ON market_concept_snapshot (available_at DESC);

COMMENT ON TABLE market_concept_snapshot IS '不可变成分观测批次：同一概念同一观测同一内容重跑复用；源修订追加新版本。';
COMMENT ON COLUMN market_concept_snapshot.available_at IS '入库可得时点：历史查询按它和截止时间选快照，不用当前成分回填历史。';
COMMENT ON COLUMN market_concept_snapshot.effective_date IS '来源明确给出的生效日；没有就留空，不推测。';

CREATE TABLE market_concept_snapshot_member (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  snapshot_id bigint NOT NULL REFERENCES market_concept_snapshot(id) ON DELETE CASCADE,
  member_instrument_id bigint NOT NULL REFERENCES market_instrument(id) ON DELETE RESTRICT,
  weight numeric,
  extra jsonb NOT NULL DEFAULT '{}'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (snapshot_id, member_instrument_id)
);

CREATE INDEX market_concept_snapshot_member_instrument_idx
  ON market_concept_snapshot_member (member_instrument_id);

COMMENT ON TABLE market_concept_snapshot_member IS '快照内成分：统一关联 market_instrument.id，权重等来源元数据放 weight/extra。';
