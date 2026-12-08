-- 快照分段的时间留痕：行情业务时点(as_of)、实际抓取时刻(fetched_at)分开记录，
-- 冻结时刻仍由 analysis_snapshot.captured_at 承担。旧分段没有 fetched_at，读取时按未知展示。
ALTER TABLE analysis_snapshot_part ADD COLUMN IF NOT EXISTS fetched_at timestamptz;
COMMENT ON COLUMN analysis_snapshot_part.fetched_at IS '该分段数据的实际抓取时刻；缓存复用沿用原抓取时刻，不回填新的。';
