-- 数据就绪记录：数据侧发布、Agent 侧消费，跨进程不再靠"每次现算"。
-- 每次发布 version + 1，消费侧按 version 判断"这是不是新的一次就绪"，
-- 同一次发布被重复读到也只推进一次。
CREATE TABLE data_readiness (
  target_date date NOT NULL,
  scope text NOT NULL CHECK (scope IN ('facts', 'sector_coverage')),
  ready boolean NOT NULL,
  ready_count integer,
  missing text[] NOT NULL DEFAULT '{}',
  gaps text[] NOT NULL DEFAULT '{}',
  source_run_id bigint REFERENCES job_run(id) ON DELETE SET NULL,
  published_by text,
  version bigint NOT NULL DEFAULT 1,
  checked_at timestamptz NOT NULL DEFAULT now(),
  published_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (target_date, scope)
);

CREATE INDEX data_readiness_published ON data_readiness (target_date, published_at DESC);
