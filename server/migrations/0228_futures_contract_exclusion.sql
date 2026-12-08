-- 期货合约剔除名单：上游目录里仍挂着、但日线始终取不到的合约，不再反复请求。
-- 只影响后续拉取；已存历史行情默认保留，需要连历史一起清时由显式脚本参数处理。
CREATE TABLE market_futures_contract_exclusion (
  code text PRIMARY KEY,
  exchange text,
  product_code text,
  -- 剔除原因：给回查用，写清是哪一类失败（例如"三次请求仍无目标日日线"）
  reason text NOT NULL,
  -- 谁加的：脚本、运维或用户在页面操作，便于审计
  created_by text NOT NULL DEFAULT 'operator',
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT market_futures_contract_exclusion_code_check CHECK (length(btrim(code)) BETWEEN 3 AND 40)
);

CREATE INDEX market_futures_contract_exclusion_created_idx
  ON market_futures_contract_exclusion (created_at DESC);
