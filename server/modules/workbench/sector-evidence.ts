// 板块分支证据账：把本次运行的摘要版本与「已实际发给模型的证据」落到 job_run.artifacts。
// 目的有两个：
// 1. 重试时按同一份账继续发号、继续解析旧短号，不再每次领取都在内存里从零重算；
// 2. 摘要版本一旦冻结，晚到行情导致版本变化就显式失败，不能悄悄换成另一份事实。
// 账里每条都带归属分支（agent_version_id），跨分支引用无从解析。
import type pg from "pg";
import { ApiError } from "../../http/router.js";

export const SECTOR_EVIDENCE_KIND = "sector_evidence";

export interface SectorEvidenceEntry {
  /** 服务实际发给模型的短号：S1/D3/M7/B2。 */
  no: string;
  /** 提交时落库的完整引用，如 sector:881101.TI:2026-11-27。 */
  ref: string;
  /** 取证时的具体值摘要，用于复核当时到底给了什么。 */
  value: string | null;
  /** 归属分支：agent_version_id。 */
  owner: string;
  provided_at: string;
}

export interface SectorEvidenceBranch {
  /** 短号计数器：同分支单调递增，重试接着用，不重用已发过的号。 */
  counter: number;
  entries: Record<string, SectorEvidenceEntry>;
}

export interface SectorEvidenceArtifact {
  kind: typeof SECTOR_EVIDENCE_KIND;
  run_id: string;
  date: string;
  cutoff: string;
  version: string;
  branches: Record<string, SectorEvidenceBranch>;
}

export function emptySectorEvidence(runId: string): SectorEvidenceArtifact {
  return { kind: SECTOR_EVIDENCE_KIND, run_id: runId, date: "", cutoff: "", version: "", branches: {} };
}

export function readSectorEvidence(artifacts: unknown, runId: string): SectorEvidenceArtifact {
  const list = Array.isArray(artifacts) ? artifacts : [];
  const found = list.find(
    (item): item is SectorEvidenceArtifact =>
      typeof item === "object" && item !== null
      && (item as { kind?: unknown }).kind === SECTOR_EVIDENCE_KIND
      && String((item as { run_id?: unknown }).run_id ?? "") === runId,
  );
  return found ?? emptySectorEvidence(runId);
}

export function writeSectorEvidence(artifacts: unknown, ledger: SectorEvidenceArtifact): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const index = list.findIndex(
    (item) => typeof item === "object" && item !== null
      && (item as { kind?: unknown }).kind === SECTOR_EVIDENCE_KIND
      && String((item as { run_id?: unknown }).run_id ?? "") === ledger.run_id,
  );
  if (index >= 0) list[index] = ledger;
  else list.push(ledger);
  return list;
}

/** 短号里的数字：用于把计数器推到已发号码之后。 */
function numberOf(no: string): number {
  const digits = Number(no.replace(/\D/gu, ""));
  return Number.isFinite(digits) ? digits : 0;
}

/** 事务内锁行读改写：两个分支并发取证时后写者看到前者，不会互相覆盖。 */
async function mutateLedger(
  db: pg.Pool,
  runId: string,
  mutate: (ledger: SectorEvidenceArtifact) => SectorEvidenceArtifact,
): Promise<SectorEvidenceArtifact> {
  const client = await db.connect();
  try {
    await client.query("BEGIN");
    const current = await client.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint FOR UPDATE",
      [runId],
    );
    if (!current.rows[0]) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
    const ledger = mutate(readSectorEvidence(current.rows[0].artifacts, runId));
    await client.query(
      "UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint",
      [runId, JSON.stringify(writeSectorEvidence(current.rows[0].artifacts, ledger))],
    );
    await client.query("COMMIT");
    return ledger;
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
}

/**
 * 冻结本次运行的摘要版本与截止时点。
 * 首次执行写入；重试时版本必须一致，否则说明截止之后数据变了，
 * 同一运行里混用两份事实会让证据号指向不同板块，直接显式失败。
 */
export async function freezeSectorSummary(
  db: pg.Pool,
  input: { runId: string; date: string; cutoff: string; version: string },
): Promise<{ version: string; cutoff: string; date: string; frozen: boolean }> {
  let frozen = false;
  const ledger = await mutateLedger(db, input.runId, (current) => {
    if (!current.version) {
      frozen = true;
      return { ...current, date: input.date, cutoff: input.cutoff, version: input.version };
    }
    if (current.version !== input.version) {
      throw new ApiError(
        409,
        "SUMMARY_VERSION_CHANGED",
        `本次摘要版本 ${input.version} 与运行冻结的 ${current.version} 不一致（截止 ${current.cutoff}）：` +
        "截止之后的数据发生变化，拒绝在同一运行里混用两份事实",
      );
    }
    return current;
  });
  return { version: ledger.version, cutoff: ledger.cutoff, date: ledger.date, frozen };
}

/** 读取本分支已落账的证据：重试时据此恢复计数器与可解析的短号。 */
export async function readSectorEvidenceBranch(
  db: Pick<pg.Pool, "query">,
  input: { runId: string; owner: string },
): Promise<SectorEvidenceBranch> {
  const { rows } = await db.query<{ artifacts: unknown }>(
    "SELECT artifacts FROM job_run WHERE id = $1::bigint",
    [input.runId],
  );
  const ledger = readSectorEvidence(rows[0]?.artifacts, input.runId);
  return ledger.branches[input.owner] ?? { counter: 0, entries: {} };
}

/** 追加本分支新提供的证据；已存在的短号保持首次值，不被后来的取证改写。 */
export async function persistSectorEvidence(
  db: pg.Pool,
  input: {
    runId: string;
    owner: string;
    provided: Array<{ no: string; ref: string; value?: string | null }>;
  },
): Promise<SectorEvidenceBranch> {
  if (input.provided.length === 0) return readSectorEvidenceBranch(db, input);
  const at = new Date().toISOString();
  let merged: SectorEvidenceBranch = { counter: 0, entries: {} };
  await mutateLedger(db, input.runId, (current) => {
    const branch = current.branches[input.owner] ?? { counter: 0, entries: {} };
    const entries = { ...branch.entries };
    let counter = branch.counter;
    for (const item of input.provided) {
      if (!entries[item.no]) {
        entries[item.no] = {
          no: item.no, ref: item.ref, value: item.value ?? null,
          owner: input.owner, provided_at: at,
        };
      }
      counter = Math.max(counter, numberOf(item.no));
    }
    merged = { counter, entries };
    return { ...current, branches: { ...current.branches, [input.owner]: merged } };
  });
  return merged;
}
