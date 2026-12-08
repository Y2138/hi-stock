// 统一分析流水线的公共类型：只描述工程骨架（时段、冻结、作用域、副作用策略），
// 各分析域自己的结论结构仍留在各自模块，不在这里合并成万能 JSON。
import type { TransactionDb } from "../../db/transaction.js";

/** 统一流水线协议版本：只有带这个标记的运行才由新骨架执行。 */
export const ANALYSIS_PIPELINE_SCHEMA = "analysis_pipeline.v1";

/**
 * 工具按需证据协议：不预冻结最终快照，运行内按工具请求持久证据；
 * 与 v1 共用领取、attempt、发布与读面，但由独立 Handler 执行。
 * 协议在入队时写入 job_run.pipeline_protocol，执行/恢复/重试都按它分流，不看 snapshot_id。
 */
export const ANALYSIS_EVIDENCE_SCHEMA = "analysis_pipeline.tool_evidence.v1";

export const ANALYSIS_PROTOCOLS = [ANALYSIS_PIPELINE_SCHEMA, ANALYSIS_EVIDENCE_SCHEMA] as const;

export const ANALYSIS_DOMAINS = ["market", "sector", "pool_review", "watch_research"] as const;
export type AnalysisDomain = (typeof ANALYSIS_DOMAINS)[number];

export const SESSION_PHASES = ["preopen", "intraday", "postclose", "recap", "ops"] as const;
export type SessionPhase = (typeof SESSION_PHASES)[number];

export type TriggerKind = "cron" | "manual" | "retry";
/** none：只出只读结论；full：沿用该域既有后置动作（入池/复核态/订阅）。 */
export type SideEffectPolicy = "none" | "full";
export type PartDataSource = "live_fetch" | "cache_reuse" | "stored_db" | "computed";
export type RunOutcome = "complete" | "partial" | "empty";

/** 冻结载荷的一段：part_key 由各域自己定，公共层只负责不可变与指纹。 */
export interface SnapshotPartInput {
  partKey: string;
  dataSource: PartDataSource;
  asOf: Date | string;
  rowCount?: number;
  payload: unknown;
  sourceCacheId?: number | null;
  /** 处理算法版本；随分段冻结，便于回查“当时怎么算的”。 */
  algoVersion?: string | null;
  /** 该分段的实际抓取时刻；缓存复用沿用原抓取时刻，未知就不填。 */
  fetchedAt?: Date | string | null;
}

export interface FrozenPart extends SnapshotPartInput {
  id: number;
  payloadSha256: string;
}

export interface FrozenSnapshot {
  id: number;
  runId: string;
  domain: AnalysisDomain;
  tradeDate: string;
  forDate: string;
  sessionPhase: SessionPhase;
  asOf: string;
  capturedAt: string;
  complete: boolean;
  coverage: Record<string, unknown>;
  gaps: string[];
  digest: string;
  parts: FrozenPart[];
}

/** 取数结果：原始数据按 part_key 分段，缺项显式留在 gaps 里。 */
export interface AcquiredData {
  asOf: Date;
  parts: SnapshotPartInput[];
  /** 可选数据缺项：写进快照，随结论披露，不阻断分析。 */
  gaps: string[];
  /** 必需数据缺项：在调用模型前失败，零 Token；重试时重新取数。 */
  requiredGaps: string[];
  coverage: Record<string, unknown>;
  complete: boolean;
}

export interface ProcessedData {
  asOf: Date;
  parts: SnapshotPartInput[];
  gaps: string[];
  requiredGaps: string[];
  coverage: Record<string, unknown>;
  complete: boolean;
}

export interface PromptAssembly {
  /** 本次运行实际使用的提示词版本/片段标识，落时间线与审计用（不含密钥）。 */
  promptRefs: string[];
  /** 交给域执行器的组装结果，结构由各域自定。 */
  payload: unknown;
}

/**
 * 后置动作意图：与正文、目录、终态在同一事务里登记，提交后由本次执行者按幂等键消费。
 * dedupKey 是外部投递的去重键（同运行同动作同目标一条），重放不能靠"再投一次"。
 */
export interface ActionIntentInput {
  kind: string;
  dedupKey: string;
  payload?: Record<string, unknown>;
}

export interface ActionIntent extends ActionIntentInput {
  id: number;
  runId: string;
  status: string;
  attempts: number;
}

export interface CommitOutcome {
  outcome: RunOutcome;
  headline?: Record<string, unknown>;
  log?: string;
  gaps?: string[];
  /** 只有 side_effect_policy = 'full' 的运行才会被登记；none 时公共层直接丢弃。 */
  actions?: ActionIntentInput[];
}

export interface PipelineRunContext {
  runId: string;
  domain: AnalysisDomain;
  tradeDate: string;
  forDate: string;
  sessionPhase: SessionPhase;
  /** 业务分析时点（午休已钳制到 11:30）。 */
  analysisAt: Date;
  /** 本代次（job_run.attempt_count）：分支回执与后置动作都按它校验，旧尝试写不进来。 */
  attempt: number;
  scopeKey: string;
  sideEffectPolicy: SideEffectPolicy;
  /** 统一流水线协议版本；旧协议运行为 null。 */
  protocol: string | null;
  formal: boolean;
  forceRefresh: boolean;
  /** 工具证据运行是否已被重试/恢复接管：true 时只回放原证据，缺证据零取数。 */
  evidenceReplayOnly?: boolean;
  /** 盘中短缓存过期时刻；盘后/盘前为 null。 */
  cacheExpiresAt: Date | null;
  now: () => Date;
}

/** 各域实现：只做本域取数/加工/组装/执行/落库，公共层不替它决定业务。 */
export interface AnalysisTaskHandler {
  domain: AnalysisDomain;
  /** 该 Handler 绑定的执行协议；默认 v1 预冻结。 */
  protocol?: typeof ANALYSIS_PIPELINE_SCHEMA | typeof ANALYSIS_EVIDENCE_SCHEMA;
  /** 工具按需协议：没有预冻结快照，直接按运行上下文跑模型与工具。 */
  executeEvidence?(ctx: PipelineRunContext): Promise<unknown>;
  /** 该域当前支持的时段；未实现的口径由触发入口直接拒绝，不建注定失败的运行。 */
  supportsPhase?(phase: SessionPhase): boolean;
  acquire(ctx: PipelineRunContext): Promise<AcquiredData>;
  /** 原始数据入库/缓存（盘中只写 intraday_fetch_cache；盘后落持久行情库）。 */
  persistRaw?(acquired: AcquiredData, ctx: PipelineRunContext): Promise<void>;
  process(acquired: AcquiredData, ctx: PipelineRunContext): Promise<ProcessedData>;
  assemble(snapshot: FrozenSnapshot, ctx: PipelineRunContext): Promise<PromptAssembly>;
  execute(assembly: PromptAssembly, ctx: PipelineRunContext): Promise<unknown>;
  /**
   * committing 阶段崩溃后的续跑：只核对已存结果与动作回执，绝不重新调模型。
   * 域没实现就显式失败，交给人工核对，不退回执行阶段。
   */
  resumeCommit?(client: TransactionDb, ctx: PipelineRunContext): Promise<CommitOutcome>;
  /**
   * 提交只允许用调用方传入的同一事务 client：正文、目录和终态一起提交，
   * 任一步失败整笔回滚；下游 service 也接这个 client，不许自己借 pool 另开事务。
   */
  commit(client: TransactionDb, result: unknown, ctx: PipelineRunContext): Promise<CommitOutcome>;
  /**
   * 消费一条已登记的动作意图（入池、复核态、订阅）。只在提交成功后由本次执行者调用，
   * 不在事务里、不持事务外呼；失败不回滚已发布结论，也不自动重发。
   */
  deliverAction?(intent: ActionIntent, ctx: PipelineRunContext): Promise<void>;
}
