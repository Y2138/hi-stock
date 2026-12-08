// 大盘结论的五个指数：唯一来源，避免调度器与结论服务各写一份代码表。
// 展示层只固定四个重点指数，中证1000 参与复盘与分时口径。
export const FIVE_INDICES = [
  { code: "000001.SH", name: "上证指数" },
  { code: "000300.SH", name: "沪深300" },
  { code: "000852.SH", name: "中证1000" },
  { code: "399006.SZ", name: "创业板指" },
  { code: "000688.SH", name: "科创50" },
] as const;

// 观察指数：补风格盲区（大权重护盘、中盘、深市成指）。只进观察事实与 30m 采集，
// 不扩大四个重点指数的预测回执，也不改动五指数正式门槛。
export const OBSERVATION_INDICES = [
  { code: "000016.SH", name: "上证50" },
  { code: "000905.SH", name: "中证500" },
  { code: "399001.SZ", name: "深证成指" },
] as const;

/** 大盘任务实际读取的指数：核心五指数 + 观察三指数（口径不混，正式门槛仍只看五指数）。 */
export const MARKET_FACT_INDICES = [...FIVE_INDICES, ...OBSERVATION_INDICES] as const;
