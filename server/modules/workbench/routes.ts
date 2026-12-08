// 工作台只读路由：数据准入、覆盖区间与当日只读行情摘要。
// 这些端点不写任何业务产物；首页结论只能来自已发布的正式版本（阶段 1 之后）。
import type pg from "pg";
import { apiErrors } from "../../http/router.js";
import { buildReadiness, dateCoverage, indexBoard } from "./readiness.js";
import { readHomeBriefing, readHomeIndexBoard } from "./home-briefing.js";
import { readHomeLiveIndices } from "./home-live-indices.js";
import { isCalendarDate, shanghaiDate } from "../../scheduler/time.js";
import { buildSectorMembers, buildSectorRadar } from "./sector-radar.js";
import {
  backfillBranchPoolResults, buildSectorCoverage, listSectorRuns, resolveSectorExecutor, runSectorAnalysis,
} from "./sector-analysis.js";
import {
  addPoolEntry, confirmPoolEntryInvalidation, handoverPoolEntry, invalidatePoolEntry, listPool,
  readPoolEntryReview, removePoolInstrument, requirePoolReviewExecutor, retryPoolReview, reviewPoolEntry, runPoolReview,
} from "./pool-service.js";
import {
  addWatchItem, listWatchItems, removeWatchItem, resolveWatchExecutor, retryWatchFailed,
  runDueWatchResearch, runWatchResearch, updateWatchDaily, watchHistory,
} from "./watch-service.js";
import { assertWorkbenchWriteAllowed, describeWriteAccess, identifyInstance, readGuardEnv } from "./write-guard.js";
import { readTaskAgents } from "../../scheduler/task-agents.js";
import { SECTOR_TASK_CODE } from "./task-codes.js";
import {
  addAttention,
  attentionHistory,
  getAttention,
  listAttention,
  pauseAttention,
  resumeAttention,
} from "./attention-service.js";
import { verifyResearchVersion } from "./research-verify-service.js";
import {
  generatePostclose,
  generatePreopen,
  generateRecap,
  listExpectations,
  resolveMarketExecutor,
  type ExpectationKind,
} from "./market-expectation-service.js";
import { adoptIntradayCandidate, adoptQuotaOf } from "../analysis/sector-adopt.js";
import {
  analysisRunDetail,
  analysisSnapshotView,
  analysisTimeline,
  parseDomain,
  triggerAnalysisRun,
  retryFailedBranches,
  type TriggerBody,
} from "../analysis/api-service.js";
import {
  listResearchNotes,
  readResearchVersion,
  researchHistory,
  saveResearchNote,
  type EvidenceKind,
  type ResearchType,
} from "./research-service.js";

interface Ctx {
  pool: pg.Pool;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
}

function homeReadOptions(pool: pg.Pool, query: URLSearchParams) {
  const now = new Date();
  const date = query.get("date") ?? undefined;
  if (date !== undefined && (!isCalendarDate(date) || date > shanghaiDate(now))) {
    throw apiErrors.badRequest("请选择北京时间今天或更早的有效日期");
  }
  return { now, date, live: (day: string, at: Date, codes: readonly string[]) => readHomeLiveIndices(pool, codes, day, at) };
}

/** 调度运行态：只反映入口真实启动条件，不用实例模式推断。 */
function describeSchedulerRuntime(
  mode: string,
  hasCapabilities: boolean,
): { running: boolean; declared: string | null; reason: string } {
  const declared = (process.env.WORKBENCH_SCHEDULER ?? "").trim().toLowerCase() || null;
  const readOnlyFlag = process.env.WORKBENCH_READONLY === "1";
  if (mode === "readonly") return { running: false, declared, reason: "只读实例不启动调度器" };
  if (declared === "off") return { running: false, declared, reason: "WORKBENCH_SCHEDULER=off：调度器已关闭" };
  if (readOnlyFlag) return { running: false, declared, reason: "WORKBENCH_READONLY=1：不启动调度器" };
  if (!hasCapabilities) return { running: false, declared, reason: "未声明写入能力，调度器不会领取任务" };
  return { running: true, declared, reason: "调度器在运行，只领取任务目录里登记的任务" };
}

export const workbenchRoutes = {
  /** 实例身份与可写状态：由服务端查库确认，前端顶部展示，不信任客户端。 */
  /** 首页指数条：当日指数数值与涨跌幅，涨跌用 A 股口径（红涨绿跌）。 */
  /** 首页驾驶舱读面：最近可读报告 + 最新失败 + 四指数 + 消息偏向，只读。 */
  async homeBriefing({ pool, query }: Ctx) {
    return { data: await readHomeBriefing(pool, homeReadOptions(pool, query)) };
  },

  async homeIndices({ pool, query }: Ctx) {
    return { data: await readHomeIndexBoard(pool, homeReadOptions(pool, query)) };
  },

  async indexBoard({ pool, query }: Ctx) {
    const date = query.get("date") ?? undefined;
    if (date !== undefined && !/^\d{4}-\d{2}-\d{2}$/u.test(date)) {
      throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    }
    return { data: await indexBoard(pool, date) };
  },

  /** 统一分析入口：按域触发盘中实时分析或当日盘后补跑。 */
  async analysisTrigger({ pool, params, body }: Ctx) {
    const domain = parseDomain(params.domain);
    const data = await triggerAnalysisRun(pool, domain, (body ?? {}) as TriggerBody);
    return { status: 202, data };
  },

  /** 显式重试未完成分支：同 run 同快照，只重新派发没有最终回执的冻结分支。 */
  async analysisRetryFailedBranches({ pool, params }: Ctx) {
    const domain = parseDomain(params.domain);
    const data = await retryFailedBranches(pool, domain, params.runId ?? "");
    return { status: 202, data };
  },

  /** 按天时间点目录：在途与已发布合并，返回默认运行。 */
  async analysisTimeline({ pool, params, query }: Ctx) {
    const domain = parseDomain(params.domain);
    const data = await analysisTimeline(pool, domain, {
      date: query.get("date") ?? undefined,
      scopeKey: query.get("scope_key") ?? undefined,
    });
    return { data };
  },

  /** 单次回读：运行元数据 + 冻结快照摘要 + 本域结论。 */
  async analysisRun({ pool, params }: Ctx) {
    const domain = parseDomain(params.domain);
    return { data: await analysisRunDetail(pool, domain, params.runId ?? "") };
  },

  /** 盘中板块候选手动采纳：只在用户显式确认时入池，按运行合计最多 2 只。 */
  async analysisAdopt({ pool, params, body }: Ctx) {
    const payload = (body ?? {}) as {
      action?: unknown; instrument_code?: unknown; board_code?: unknown;
      branch_id?: unknown; submission_id?: unknown;
    };
    // 显式确认标记就是写入口本身：没有这个动作不写任何业务表
    if (payload.action !== "add_to_pool") {
      throw apiErrors.badRequest("action 目前只支持 add_to_pool");
    }
    const data = await adoptIntradayCandidate(pool, {
      runId: params.runId ?? "",
      branchId: String(payload.branch_id ?? ""),
      submissionId: String(payload.submission_id ?? ""),
      instrumentCode: String(payload.instrument_code ?? ""),
      boardCode: String(payload.board_code ?? ""),
    });
    return { status: data.created ? 201 : 200, data };
  },

  /** 本次运行的手动采纳额度与已采纳标的。 */
  async analysisAdoptQuota({ pool, params }: Ctx) {
    return { data: await adoptQuotaOf(pool, params.runId ?? "") };
  },

  /** 冻结数据：默认摘要，带 part 时返回该段内容。 */
  async analysisSnapshot({ pool, params, query }: Ctx) {
    return {
      data: await analysisSnapshotView(pool, params.snapshotId ?? "", query.get("part") ?? undefined),
    };
  },

  async instance({ pool }: Ctx) {
    const identity = await identifyInstance(pool);
    const database = identity.database;
    const env = readGuardEnv();
    const access = describeWriteAccess(env, database, identity);
    return {
      data: {
        service: "asset-allocation",
        pid: process.pid,
        database,
        database_oid: identity.database_oid,
        server_addr: identity.server_addr,
        server_port: identity.server_port,
        server_version: identity.server_version,
        identity_pinned: env.takeoverDbOid,
        mode: access.mode,
        takeover_declared: access.takeover_declared,
        takeover_confirmed: access.takeover_confirmed,
        write_enabled: env.writeEnabled,
        can_write: access.can_write,
        write_code: access.code,
        write_reason: access.reason,
        write_capabilities: access.capabilities,
        read_only: process.env.WORKBENCH_READONLY === "1",
        // 调度是否真的在跑：由入口策略决定（只读/关调度时不启动），不用实例模式推断。
        scheduler: describeSchedulerRuntime(env.mode, access.capabilities.length > 0),
      },
    };
  },

  /** 关注档案：当前列表（分页）。 */
  async attentionList({ pool, query }: Ctx) {
    const limit = Number(query.get("limit") ?? "20");
    const offset = Number(query.get("offset") ?? "0");
    if (!Number.isInteger(limit) || limit < 1 || limit > 100) throw apiErrors.badRequest("limit 非法");
    if (!Number.isInteger(offset) || offset < 0) throw apiErrors.badRequest("offset 非法");
    return { data: await listAttention(pool, { limit, offset, q: query.get("q") ?? "" }) };
  },

  /** 关注档案：单对象当前状态（只读）。 */
  async attentionDetail({ pool, params }: Ctx) {
    const type = params.objectType === "industry" ? "industry" : "stock";
    const code = (params.code ?? "").toUpperCase();
    if (!/^[A-Z0-9._-]{1,32}$/u.test(code)) throw apiErrors.badRequest("code 非法");
    const subject = await getAttention(pool, { object_type: type, code });
    if (!subject) throw apiErrors.notFound("该对象不在关注档案");
    return { data: subject };
  },

  /** 关注档案：追加版本（新增/暂停/恢复），写入口。 */
  async attentionChange({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    const action = value.action;
    const objectType = value.object_type === "industry" ? "industry" : "stock";
    const code = typeof value.code === "string" ? value.code.toUpperCase() : "";
    if (!["add", "pause", "resume"].includes(String(action))) throw apiErrors.badRequest("action 必须是 add/pause/resume");
    if (!/^[A-Z0-9._-]{1,32}$/u.test(code)) throw apiErrors.badRequest("code 非法");
    const note = typeof value.note === "string" && value.note.trim() !== "" ? value.note.trim() : null;
    const sourceRaw = value.source && typeof value.source === "object"
      ? (value.source as { kind?: string; run_id?: string; version_id?: string })
      : null;
    const source = sourceRaw?.kind === "direction"
      ? { kind: "direction" as const, run_id: sourceRaw.run_id, version_id: sourceRaw.version_id }
      : { kind: "manual" as const };

    if (action === "add") {
      return { status: 201, data: await addAttention(pool, { object_type: objectType, code, note, source }) };
    }
    const expected = Number(value.expected_revision);
    if (!Number.isInteger(expected) || expected < 1) throw apiErrors.badRequest("expected_revision 必须是正整数");
    const result = action === "pause"
      ? await pauseAttention(pool, { object_type: objectType, code, expected_revision: expected, note })
      : await resumeAttention(pool, { object_type: objectType, code, expected_revision: expected, note });
    return { data: result };
  },

  /** 关注档案：历史版本（只读）。 */
  async attentionHistoryRoutes({ pool, params }: Ctx) {
    const type = params.objectType === "industry" ? "industry" : "stock";
    const code = (params.code ?? "").toUpperCase();
    if (!/^[A-Z0-9._-]{1,32}$/u.test(code)) throw apiErrors.badRequest("code 非法");
    return { data: await attentionHistory(pool, { object_type: type, code }) };
  },

  /** 研究产物：当前版本列表（只读）。 */
  async researchList({ pool, query }: Ctx) {
    const limit = Number(query.get("limit") ?? "20");
    const offset = Number(query.get("offset") ?? "0");
    const type = (query.get("type") ?? "all") as ResearchType | "all";
    if (!["all", "cyclical", "growth", "unclassified"].includes(type)) throw apiErrors.badRequest("type 非法");
    return { data: await listResearchNotes(pool, { limit, offset, type }) };
  },

  /** 研究产物：精确版本回读（只读）。 */
  async researchVersion({ pool, params }: Ctx) {
    const runId = params.runId ?? "";
    const versionId = params.versionId ?? "";
    if (!/^\d+$/u.test(runId)) throw apiErrors.badRequest("runId 必须是数字");
    if (!/^[0-9a-f-]{36}$/u.test(versionId)) throw apiErrors.badRequest("versionId 非法");
    return { data: await readResearchVersion(pool, runId, versionId) };
  },

  /** 研究产物：只读求值（只认结构化判据；旧版本明确不可验证）。 */
  async researchVerify({ pool, params }: Ctx) {
    const runId = params.runId ?? "";
    const versionId = params.versionId ?? "";
    if (!/^\d+$/u.test(runId)) throw apiErrors.badRequest("runId 必须是数字");
    if (!/^[0-9a-f-]{36}$/u.test(versionId)) throw apiErrors.badRequest("versionId 非法");
    return { data: await verifyResearchVersion(pool, runId, versionId) };
  },

  /** 研究产物：历史版本（只读）。 */
  async researchHistoryRoutes({ pool, params }: Ctx) {
    const type = params.objectType === "industry" ? "industry" : "stock";
    const code = (params.code ?? "").toUpperCase();
    if (!/^[A-Z0-9._-]{1,32}$/u.test(code)) throw apiErrors.badRequest("code 非法");
    return { data: await researchHistory(pool, { object_type: type, code }) };
  },

  /** 研究产物：保存新版本（写入口，plan 能力）。 */
  async researchSave({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    const objectType = value.object_type === "industry" ? "industry" : "stock";
    const code = typeof value.code === "string" ? value.code.toUpperCase() : "";
    if (!/^[A-Z0-9._-]{1,32}$/u.test(code)) throw apiErrors.badRequest("code 非法");
    const evidence = Array.isArray(value.evidence)
      ? (value.evidence as Array<{ kind?: string; ref?: string; label?: string }>)
        .map((item) => ({ kind: item.kind as EvidenceKind, ref: item.ref ?? "", label: item.label ?? "" }))
      : [];
    const thesis = (value.thesis ?? {}) as Record<string, unknown>;
    const attention = (value.attention ?? {}) as Record<string, unknown>;
    if (typeof value.research_type !== "string") throw apiErrors.badRequest("research_type 必须提供");
    if (typeof value.type_rationale !== "string" || value.type_rationale.trim() === "") {
      throw apiErrors.badRequest("type_rationale 必须提供");
    }
    if (typeof attention.run_id !== "string" || typeof attention.version_id !== "string") {
      throw apiErrors.badRequest("attention 必须绑定 run_id 与 version_id");
    }
    if (typeof value.target_date !== "string" || !/^\d{4}-\d{2}-\d{2}$/u.test(value.target_date)) {
      throw apiErrors.badRequest("target_date 必须是 YYYY-MM-DD");
    }
    const result = await saveResearchNote(pool, {
      object_type: objectType,
      code,
      target_date: value.target_date,
      research_type: value.research_type as ResearchType,
      type_rationale: value.type_rationale.trim(),
      thesis: {
        summary: String(thesis.summary ?? ""),
        cycle_path: Array.isArray(thesis.cycle_path) ? thesis.cycle_path.map(String) : [],
        demand: String(thesis.demand ?? ""),
        financial: String(thesis.financial ?? ""),
        valuation: String(thesis.valuation ?? ""),
      },
      evidence,
      trigger: Array.isArray(value.trigger) ? value.trigger.map(String) : [],
      invalidation: Array.isArray(value.invalidation) ? value.invalidation.map(String) : [],
      risks: Array.isArray(value.risks) ? value.risks.map(String) : [],
      attention: { run_id: attention.run_id, version_id: attention.version_id },
      verification: value.verification && typeof value.verification === "object"
        ? {
            basis: ((value.verification as Record<string, unknown>).basis as "next_open_day" | "next_report" | "unclassified") ?? "unclassified",
            window: String((value.verification as Record<string, unknown>).window ?? ""),
            trigger_rules: Array.isArray((value.verification as Record<string, unknown>).trigger_rules)
              ? ((value.verification as Record<string, unknown>).trigger_rules as string[]).map(String)
              : [],
            invalidation_rules: Array.isArray((value.verification as Record<string, unknown>).invalidation_rules)
              ? ((value.verification as Record<string, unknown>).invalidation_rules as string[]).map(String)
              : [],
            note: String((value.verification as Record<string, unknown>).note ?? ""),
            rule_spec: (() => {
              const raw = (value.verification as Record<string, unknown>).rule_spec;
              if (!raw || typeof raw !== "object") return undefined;
              const spec = raw as Record<string, unknown>;
              if (spec.kind === "contract_spread") {
                const num = (key: string): number => Number(spec[key]);
                if (
                  typeof spec.pinned_date !== "string" || !/^\d{4}-\d{2}-\d{2}$/u.test(spec.pinned_date)
                  || typeof spec.anchor_contract !== "string" || typeof spec.near_contract !== "string"
                  || ![spec.anchor_trigger_above, spec.premium_trigger_above, spec.anchor_invalid_below, spec.premium_invalid_below].every((item) => Number.isFinite(Number(item)))
                ) return undefined;
                return {
                  kind: "contract_spread" as const,
                  pinned_date: spec.pinned_date,
                  anchor_contract: spec.anchor_contract,
                  near_contract: spec.near_contract,
                  anchor_trigger_above: num("anchor_trigger_above"),
                  premium_trigger_above: num("premium_trigger_above"),
                  anchor_invalid_below: num("anchor_invalid_below"),
                  premium_invalid_below: num("premium_invalid_below"),
                };
              }
              if (spec.kind === "periodic_report") {
                if (typeof spec.anchor_report_period !== "string" || typeof spec.anchor_as_of !== "string") return undefined;
                return {
                  kind: "periodic_report" as const,
                  anchor_report_period: spec.anchor_report_period,
                  anchor_as_of: spec.anchor_as_of,
                  fields: ["revenue", "net_profit", "operating_cashflow"] as const,
                };
              }
              return undefined;
            })(),
          }
        : undefined,
      transmission: value.transmission && typeof value.transmission === "object"
        ? {
            status: (value.transmission as Record<string, unknown>).status === "verified" ? "verified" as const : "pending" as const,
            note: String((value.transmission as Record<string, unknown>).note ?? ""),
          }
        : undefined,
    });
    return { status: 201, data: result };
  },

  /**
   * 数据准入（只读）：分析师与页面共用的当日可评估性判断。
   * 直接调用保留的 readiness 服务，不复活旧总览页，也不写任何产物。
   */
  async readiness({ pool, query }: Ctx) {
    const date = query.get("date")?.trim() || undefined;
    if (date && !/^\d{4}-\d{2}-\d{2}$/u.test(date)) throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    return { data: await buildReadiness(pool, date) };
  },

  /** 覆盖区间（只读）：最近 N 个开市日的覆盖率，供分析师核对数据是否齐备。 */
  async coverage({ pool, query }: Ctx) {
    const rawLimit = Number(query.get("limit") ?? 10);
    const limit = Number.isInteger(rawLimit) ? Math.min(Math.max(rawLimit, 1), 60) : 10;
    const today = new Intl.DateTimeFormat("en-CA", {
      timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    }).format(new Date());
    const { rows } = await pool.query<{ trade_date: string }>(
      "SELECT trade_date::text FROM market_trading_day WHERE is_open AND trade_date <= $2::date ORDER BY trade_date DESC LIMIT $1",
      [limit, today],
    );
    const dates = rows.map((row) => row.trade_date).reverse();
    const coverage = await Promise.all(dates.map((date) => dateCoverage(pool, date)));
    return { data: { threshold: 0.95, items: coverage } };
  },

  /** 板块雷达（只读）：当日板块覆盖与候选；不含资金流，不写产物。 */
  async sectorRadar({ pool, query }: Ctx) {
    const date = query.get("date")?.trim() || undefined;
    return { data: await buildSectorRadar(pool, date) };
  },

  /** 板块成分逐行证据（只读）：分析师核对成分、覆盖与缺项。 */
  async sectorMembers({ pool, query }: Ctx) {
    const code = query.get("code")?.trim();
    if (!code) throw apiErrors.badRequest("code 必须提供");
    const date = query.get("date")?.trim() || undefined;
    return { data: await buildSectorMembers(pool, code, date) };
  },

  /** 08 自选研究：自选列表（默认只列有效项）。 */
  async watchList({ pool, query }: Ctx) {
    return {
      data: await listWatchItems(pool, {
        activeOnly: query.get("include_removed") !== "1",
        keyword: query.get("keyword") ?? undefined,
      }),
    };
  },

  /** 08 自选研究：添加标的（重复添加返回已在池内）。 */
  async watchAdd({ pool, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.instrument_code !== "string" || !value.instrument_code.trim()) {
      throw apiErrors.badRequest("instrument_code 必须提供");
    }
    return {
      status: 201,
      data: await addWatchItem(pool, {
        instrument_code: value.instrument_code,
        note: typeof value.note === "string" ? value.note : null,
      }),
    };
  },

  /** 08 自选研究：移出（历史保留，不影响系统关注池）。 */
  async watchRemove({ pool, params, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    return {
      data: await removeWatchItem(pool, {
        item_id: params.id ?? "",
        expected_updated_at: typeof value.expected_updated_at === "string" ? value.expected_updated_at : undefined,
      }),
    };
  },

  /** 08 自选研究：按标的开启/关闭每日复核并保存指定 Agent。 */
  async watchDaily({ pool, params, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.enabled !== "boolean") throw apiErrors.badRequest("enabled 必须是布尔值");
    const agentIds = Array.isArray(value.agent_ids) ? value.agent_ids.map(String) : [];
    return {
      data: await updateWatchDaily(pool, {
        item_id: params.id ?? "", enabled: value.enabled, agent_ids: agentIds,
        expected_updated_at: typeof value.expected_updated_at === "string" ? value.expected_updated_at : undefined,
      }),
    };
  },

  /** 08 自选研究：手动发起多 Agent 研究。 */
  async watchRun({ pool, params, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    // 不传 date 与显式传今日语义不同：前者允许退到最近已收盘日，后者按目标日等待
    const date = typeof value.date === "string" && value.date.trim() !== "" ? value.date : undefined;
    const agentIds = Array.isArray(value.agent_ids) ? value.agent_ids.map(String) : [];
    return {
      status: 201,
      data: await runWatchResearch(pool, {
        date, item_id: params.id ?? "", agent_ids: agentIds, trigger: "manual",
        question: typeof value.question === "string" ? value.question : null,
        // 重新复核带重跑标记：同日同配置也追加一次新运行；普通发起不带，保持按日去重
        rerun_token: typeof value.rerun_token === "string" ? value.rerun_token : null,
        executor: resolveWatchExecutor(pool),
      }),
    };
  },

  /** 08 自选研究：某标的的研究历史（手动与定时分开标记）。 */
  async watchHistoryRoute({ pool, params, query }: Ctx) {
    return { data: await watchHistory(pool, params.id ?? "", query.get("limit") ? Number(query.get("limit")) : 20) };
  },

  /** 08 自选研究：只重试失败分支。 */
  async watchRetry({ pool, params }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    return { status: 201, data: await retryWatchFailed(pool, { run_id: params.runId ?? "", executor: resolveWatchExecutor(pool) }) };
  },

  /** 08 自选研究：到期复核，只跑已开启的标的；未就绪记 waiting，可稍后续跑。 */
  async watchDue({ pool, body }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    const date = typeof value.date === "string" ? value.date : new Date().toISOString().slice(0, 10);
    return { status: 201, data: await runDueWatchResearch(pool, { date, executor: resolveWatchExecutor(pool) }) };
  },

  /** 07 关注池：按标的聚合、分页（多来源保留在一行内）。 */
  async pool({ pool, query }: Ctx) {
    const status = query.get("status")?.trim();
    if (status && !["active", "review_required", "invalidated"].includes(status)) throw apiErrors.badRequest("status 非法");
    return {
      data: await listPool(pool, {
        status: status as "active" | "review_required" | "invalidated" | undefined,
        page: query.get("page") ? Number(query.get("page")) : 1,
        page_size: query.get("page_size") ? Number(query.get("page_size")) : 20,
      }),
    };
  },

  /** 07 关注池：入池（同来源幂等；每 Agent 每交易日最多 2 只）。 */
  async poolAdd({ pool, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    for (const key of ["instrument_code", "agent_id", "agent_version_id", "source_run_id", "board_code", "entry_date"] as const) {
      if (typeof value[key] !== "string" || String(value[key]).trim() === "") throw apiErrors.badRequest(`${key} 必须提供`);
    }
    return {
      status: 201,
      data: await addPoolEntry(pool, {
        instrument_code: String(value.instrument_code),
        agent_id: String(value.agent_id),
        agent_version_id: String(value.agent_version_id),
        source_run_id: String(value.source_run_id),
        board_code: String(value.board_code),
        entry_date: String(value.entry_date),
        evidence: typeof value.evidence === "string" ? value.evidence : "",
        invalidation: typeof value.invalidation === "string" ? value.invalidation : "",
      }),
    };
  },

  /** 07 关注池：某来源失效（同标的其它来源不受影响）。 */
  async poolInvalidate({ pool, params, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.reason !== "string") throw apiErrors.badRequest("reason 必须提供");
    return {
      data: await invalidatePoolEntry(pool, {
        entry_id: params.id ?? "",
        reason: value.reason,
        expected_updated_at: typeof value.expected_updated_at === "string" ? value.expected_updated_at : undefined,
      }),
    };
  },

  /** 07 关注池：手动移除单个标的（全部未失效来源一并标失效，历史保留，可被再次选中入池）。 */
  async poolInstrumentRemove({ pool, params, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    return {
      data: await removePoolInstrument(pool, {
        instrument_code: params.code ?? "",
        reason: typeof value.reason === "string" ? value.reason : undefined,
      }),
    };
  },

  /** 07 关注池：用户主动交回原 Agent 复核。 */
  async poolHandover({ pool, params, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    return {
      data: await handoverPoolEntry(pool, {
        entry_id: params.id ?? "",
        expected_updated_at: typeof value.expected_updated_at === "string" ? value.expected_updated_at : undefined,
      }),
    };
  },

  /** 07 关注池：只复核当前来源（#1226）。只写复核记录，不改来源状态。 */
  async poolEntryReview({ pool, params, body }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    return {
      status: 201,
      data: await reviewPoolEntry(pool, {
        entry_id: params.id ?? "",
        date: typeof value.date === "string" ? value.date : undefined,
        expected_updated_at: typeof value.expected_updated_at === "string" ? value.expected_updated_at : undefined,
        executor: requirePoolReviewExecutor(pool),
      }),
    };
  },

  /** 07 关注池：回读单来源复核建议与依据。只读即可访问。 */
  async poolEntryReviewRead({ pool, params, query }: Ctx) {
    const runId = query.get("run_id")?.trim() || undefined;
    return { data: await readPoolEntryReview(pool, { entry_id: params.id ?? "", run_id: runId }) };
  },

  /** 07 关注池：用户确认失效，只改所选来源；重复确认返回原回执。 */
  async poolEntryConfirmInvalidation({ pool, params, body }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    return {
      data: await confirmPoolEntryInvalidation(pool, {
        entry_id: params.id ?? "",
        run_id: params.runId ?? "",
        expected_updated_at: typeof value.expected_updated_at === "string" ? value.expected_updated_at : undefined,
      }),
    };
  },

  /** 07 关注池：每日全量逐来源复核，由责任 Agent 执行（注入执行器）。 */
  async poolReview({ pool, body }: Ctx) {
    // 先判只读：只读实例上的写请求直接报 WRITE_READONLY，不先抱怨执行器没配。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    const date = typeof value.date === "string" ? value.date : new Date().toISOString().slice(0, 10);
    return { status: 201, data: await runPoolReview(pool, { date, executor: requirePoolReviewExecutor(pool) }) };
  },

  /** 07 关注池：只重试失败来源。 */
  async poolRetry({ pool, body }: Ctx) {
    // 只读实例上的写请求直接报 WRITE_READONLY，不让参数校验盖住真实原因。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.run_id !== "string" || typeof value.date !== "string") {
      throw apiErrors.badRequest("run_id 与 date 必须提供");
    }
    return { status: 201, data: await retryPoolReview(pool, { run_id: value.run_id, date: value.date, executor: requirePoolReviewExecutor(pool) }) };
  },

  /** 06 板块：当日板块覆盖与可评估范围（只读）。 */
  async sectors({ pool, query }: Ctx) {
    const date = query.get("date")?.trim() || undefined;
    if (date && !/^\d{4}-\d{2}-\d{2}$/u.test(date)) throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    return { data: await buildSectorCoverage(pool, date) };
  },

  /** 06 板块：多 Agent 独立分支分析（每 Agent 每交易日最多新增 2 只）。 */
  async sectorsAnalyze({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.date !== "string" || !/^\d{4}-\d{2}-\d{2}$/u.test(value.date)) {
      throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    }
    if (value.agent_ids !== undefined) {
      throw apiErrors.badRequest(
        "AGENT_BINDING_MOVED：板块分析由哪个 Agent 执行已在任务页配置，业务页不再接受 agent_ids",
      );
    }
    const binding = await readTaskAgents(pool, SECTOR_TASK_CODE);
    if (binding.agent_ids.length === 0) {
      throw apiErrors.badRequest("AGENT_NOT_BOUND：板块分析任务还没有绑定 Agent，请到任务页配置后再运行");
    }
    return {
      status: 201,
      data: await runSectorAnalysis(pool, {
        date: value.date, agent_ids: binding.agent_ids, executor: resolveSectorExecutor(pool),
      }),
    };
  },

  /** 06 板块：从冻结产出补齐入池结果（手工恢复入口，不重新生成结论）。 */
  async sectorsResumePool({ pool, params }: Ctx) {
    return { data: await backfillBranchPoolResults(pool, params.runId ?? "") };
  },

  /** 06 板块：某日运行记录（只读）。for_date 按冻结的适用日先过滤后分页。 */
  async sectorsRuns({ pool, query }: Ctx) {
    const date = query.get("date")?.trim() || undefined;
    const forDate = query.get("for_date")?.trim() || undefined;
    for (const value of [date, forDate]) {
      if (!value) continue;
      const parsed = new Date(`${value}T00:00:00Z`);
      if (!/^\d{4}-\d{2}-\d{2}$/u.test(value) || Number.isNaN(parsed.getTime())
        || parsed.toISOString().slice(0, 10) !== value) {
        throw apiErrors.badRequest("date/for_date 必须是 YYYY-MM-DD");
      }
    }
    return {
      data: await listSectorRuns(pool, {
        date, forDate, limit: query.get("limit") ? Number(query.get("limit")) : 10,
      }),
    };
  },

  /** 05 大盘：盘后多情景概率（主 Agent 固定版本）。 */
  async expectationPostclose({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.date !== "string" || !/^\d{4}-\d{2}-\d{2}$/u.test(value.date)) {
      throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    }
    return { status: 201, data: await generatePostclose(pool, { date: value.date, executor: resolveMarketExecutor(pool) }) };
  },

  /** 05 大盘：盘前维持或调整（开盘后生成标 late，不作正式盘前版）。 */
  async expectationPreopen({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.date !== "string" || !/^\d{4}-\d{2}-\d{2}$/u.test(value.date)) {
      throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    }
    return { status: 201, data: await generatePreopen(pool, { date: value.date, executor: resolveMarketExecutor(pool) }) };
  },

  /** 05 大盘：当日五指数动态差异复盘（不打对错、不算准确率）。 */
  async expectationRecap({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.date !== "string" || !/^\d{4}-\d{2}-\d{2}$/u.test(value.date)) {
      throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    }
    return { status: 201, data: await generateRecap(pool, { date: value.date, executor: resolveMarketExecutor(pool) }) };
  },

  /** 05 大盘：产物列表（盘后/盘前/复盘）。 */
  async expectationList({ pool, query }: Ctx) {
    const kind = query.get("kind")?.trim() as ExpectationKind | undefined;
    if (kind && !["postclose", "preopen", "recap"].includes(kind)) throw apiErrors.badRequest("kind 非法");
    const date = query.get("date")?.trim() || undefined;
    // 日期只接受真实存在的 YYYY-MM-DD，避免把非法值带进 JSONB 过滤后静默返回空
    if (date) {
      const parsed = new Date(`${date}T00:00:00Z`);
      if (!/^\d{4}-\d{2}-\d{2}$/u.test(date) || Number.isNaN(parsed.getTime())
        || parsed.toISOString().slice(0, 10) !== date) {
        throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
      }
    }
    const forDate = query.get("for_date")?.trim() || undefined;
    const runId = query.get("run")?.trim() || undefined;
    if (runId && !/^\d+$/u.test(runId)) throw apiErrors.badRequest("run 必须是运行编号");
    return {
      data: await listExpectations(pool, {
        kind,
        date,
        forDate,
        runId,
        limit: query.get("limit") ? Number(query.get("limit")) : 20,
        formalOnly: query.get("formal") === "true",
      }),
    };
  },

  /**
   * 分析日 D 的「下一交易日预期」：只有盘后任务、target_date=D、for_date=nextOpen(D) 的已发布版本。
   * 盘前调整与执行记录都不在这里；无结果就是未发布，不回退到当日盘前或更早历史。
   */
  async expectationNextOpen({ pool, query }: Ctx) {
    const date = query.get("date")?.trim() ?? "";
    if (!/^\d{4}-\d{2}-\d{2}$/u.test(date)) throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
    const { listNextOpenExpectations } = await import("./market-expectation-service.js");
    return { data: await listNextOpenExpectations(pool, date) };
  },
};
