// 分析域 Handler 装配：服务启动时注册已接入的域。
// 只注册真正接通的域；未注册的域在触发入口被明确拒绝，不建注定失败的运行。
import type pg from "pg";
import { createMarketAnalysisHandler } from "./market-handler.js";
import { createMarketEvidenceHandler } from "./market-evidence-handler.js";
import { createSectorAnalysisHandler } from "./sector-handler.js";
import { createSectorEvidenceHandler } from "./sector-evidence-handler.js";
import { registerAnalysisHandler } from "./registry.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "./types.js";

export function registerAnalysisHandlers(pool: pg.Pool): void {
  registerAnalysisHandler("market", createMarketAnalysisHandler);
  // 大盘手动盘后补跑走工具按需证据协议；定时/其它时段仍走 v1 预冻结 Handler。
  registerAnalysisHandler("market", createMarketEvidenceHandler, ANALYSIS_EVIDENCE_SCHEMA);
  registerAnalysisHandler("sector", createSectorAnalysisHandler);
  // 板块手动/新协议走工具按需证据；定时与旧入口仍走 v1 预冻结 Handler。
  registerAnalysisHandler("sector", createSectorEvidenceHandler, ANALYSIS_EVIDENCE_SCHEMA);
  void pool;
}
