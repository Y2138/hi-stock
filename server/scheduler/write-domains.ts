// 数据管道 → 市场写入域。同域串行、跨域并行：两条作业只有在会改写同一批表时才互斥。
// 域的划分依据是实际写入表（见 datasource/mutation-lock.ts 的域说明），不按任务名。
import type { MarketWriteDomain } from "../datasource/mutation-lock.js";
import type { DatasourcePipeline } from "./types.js";

/**
 * 每条管道的写入域：
 * - daily_market_update 只写日线/30分钟与指标队列（期货日线由 futures_daily_sync 单独负责），故只需 bar。
 * - 铜期货落 market_futures_*，与期货日更同域。
 * - 铜库存周报与铜宏观因子写 market_factor_series / company_commodity_*，归 series。
 * - 目录与板块成分都改 market_instrument / market_board*，归 catalog。
 * - 涨跌停、龙虎榜等特色数据归 special。
 */
export const PIPELINE_WRITE_DOMAINS = {
  daily_market_update: ["bar"],
  full_market_indicator_refresh: ["bar"],
  futures_daily_sync: ["futures"],
  commodity_copper_sync: ["futures"],
  commodity_copper_inventory_sync: ["series"],
  commodity_copper_macro_sync: ["series"],
  market_catalog_sync: ["catalog"],
  board_membership_sync: ["catalog"],
  daily_market_structure: ["special"],
} as const satisfies Record<DatasourcePipeline, readonly MarketWriteDomain[]>;

/** 未登记的管道直接报错：宁可整条任务失败，也不能在没有写入域保护的情况下跑。 */
export function datasourceWriteDomains(pipeline: DatasourcePipeline): readonly MarketWriteDomain[] {
  const domains = PIPELINE_WRITE_DOMAINS[pipeline];
  if (!domains) throw new Error(`数据管道 ${String(pipeline)} 未声明市场写入域，拒绝执行`);
  return domains;
}
