// 证据读面的公共执行顺序（大盘补充读面与板块读面共用）：
// 精确键回放必经 → replay_only 缺证据零取数 → 首次取数先落库再返回。
// 返回给模型的永远是数据库里已提交的 payload（首次或回放），不是本地计算值。
import {
  evidenceRequestHash,
  readEvidenceByKey,
  recordToolEvidence,
  stableEvidenceError,
  type ToolEvidenceRow,
} from "./store.js";

export interface EvidenceReadRuntime {
  pool: unknown;
  runId: string;
  branchId: string;
  attempt: number;
  scopeKey: string;
  mode: "first" | "replay_only";
  anchorAt: string;
  cutoffAt: string;
}

export interface EvidenceReadDeps {
  recordEvidence?: typeof recordToolEvidence;
  readEvidence?: typeof readEvidenceByKey;
}

export interface EvidenceReadOutcome {
  ok: boolean;
  payload: Record<string, unknown>;
  evidence?: ToolEvidenceRow;
}

export interface EvidenceReadInput {
  toolName: string;
  toolVersion: string;
  algoVersion: string;
  request: Record<string, unknown>;
  /** 取数失败的错误码前缀，由各域给（MARKET_READ_FAILED / SECTOR_READ_FAILED）。 */
  readErrorCode: string;
  readErrorMessage: string;
  fetch: () => Promise<{
    asOf: string; availableAt: string; source: string; dataVersion: string;
    payload: Record<string, unknown>; gaps: string[];
  }>;
}

export function evidenceFail(code: string, message: string, gaps?: unknown[]): EvidenceReadOutcome {
  return { ok: false, payload: gaps ? { error: code, message, gaps } : { error: code, message } };
}

export function evidencePayload(evidence: ToolEvidenceRow): Record<string, unknown> {
  const saved = evidence.payload;
  return saved && typeof saved === "object" && !Array.isArray(saved)
    ? saved as Record<string, unknown>
    : {};
}

export async function runEvidenceReadThrough(
  runtime: EvidenceReadRuntime, deps: EvidenceReadDeps, input: EvidenceReadInput,
): Promise<EvidenceReadOutcome> {
  const requestHash = evidenceRequestHash(input.request);
  const base = {
    runId: runtime.runId, branchId: runtime.branchId, attempt: runtime.attempt,
    toolName: input.toolName, toolVersion: input.toolVersion, algoVersion: input.algoVersion,
    scopeKey: runtime.scopeKey, anchorAt: new Date(runtime.anchorAt), cutoffAt: new Date(runtime.cutoffAt),
    dataKind: "historical_bar" as const,
  };
  const lookup = deps.readEvidence ?? readEvidenceByKey;
  let saved: ToolEvidenceRow | null;
  try {
    saved = await lookup(runtime.pool as never, {
      ...base, request: input.request, requestHash,
      asOf: new Date(runtime.anchorAt), availableAt: new Date(runtime.cutoffAt),
      source: "", payload: null,
    } as never);
  } catch {
    return evidenceFail("EVIDENCE_READ_FAILED", "原证据读取失败，未取数");
  }
  if (saved) return { ok: true, payload: evidencePayload(saved), evidence: saved };
  if (runtime.mode === "replay_only") {
    return evidenceFail("EVIDENCE_NOT_FOUND", "缺少原证据，未取数；需要新数据请另开运行");
  }

  let fetched: Awaited<ReturnType<EvidenceReadInput["fetch"]>>;
  try {
    fetched = await input.fetch();
  } catch {
    return evidenceFail(input.readErrorCode, input.readErrorMessage);
  }

  const record = deps.recordEvidence ?? recordToolEvidence;
  let evidence: ToolEvidenceRow;
  try {
    evidence = await record(runtime.pool as never, {
      ...base, request: input.request,
      asOf: new Date(fetched.asOf), availableAt: new Date(fetched.availableAt),
      source: fetched.source, dataVersion: fetched.dataVersion,
      payload: fetched.payload, gaps: fetched.gaps,
    } as never);
  } catch (error) {
    const stable = stableEvidenceError(error);
    return evidenceFail(stable.code, stable.message);
  }
  return { ok: true, payload: evidencePayload(evidence), evidence };
}
