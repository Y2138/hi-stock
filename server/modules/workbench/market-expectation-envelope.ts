// 大盘预期产物的公共读取口径：只放 schema 常量与 SQL 表达式，避免被服务/读面互相引用成环。
export const EXPECTATION_SCHEMA = "workbench.market_expectation.v1";
/**
 * 产物的统一读取表达式：既兼容历史上单独承载的产物行（artifacts[0] 就是产物），
 * 也兼容新的调度运行（产物挂在任务回执的 expectation 字段里，不再另插影子行）。
 */
export const ENVELOPE_SQL = `coalesce(CASE WHEN artifacts->0->>'schema' = '${EXPECTATION_SCHEMA}' THEN artifacts->0 END, artifacts->0->'expectation')`;
