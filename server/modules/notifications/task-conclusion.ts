// 任务结论入队：门禁只看运行终态里实际存在的业务产物，不看环境变量猜。
// 只有正式产物才推送：替身（drill）、回放（replay）、迟到（late）、缺件（nonformal）一律不入队；
// 事件键按「任务 + 目标日 + 产物摘要」去重，同一产物被复跑/复用也只入队一次。
import type pg from "pg";
import { enqueueTaskAlert, enqueueTaskConclusion, shouldEnqueueTaskConclusion } from "./service.js";
import { enqueueTaskAlertEmail, enqueueTaskConclusionEmail } from "./email-service.js";
import { readGuardEnv } from "../workbench/write-guard.js";
import { FIVE_INDICES } from "../workbench/market-indices.js";
import { buildNotificationTitle, subjectHeading, type TitleSubject } from "./title.js";

/** 大盘固定指数的名称：调度、结论与通知共用同一份表，不在这里再写一遍。 */
export function indexNameOf(code: string): string | null {
  return FIVE_INDICES.find((index) => index.code === code)?.name ?? null;
}

/**
 * 代码 → 名称的解析器：先查固定指数表，再查标的目录；查不到返回 null，正文只写代码。
 * 只读已存字段，不联网、不猜名。
 */
export async function marketNameResolver(
  db: Pick<pg.Pool, "query">,
  codes: string[],
): Promise<(code: string) => string | null> {
  const unique = [...new Set(codes.map((code) => code.trim()).filter(Boolean))];
  const fromCatalog = new Map<string, string>();
  if (unique.length > 0) {
    const rows = await db.query<{ code: string; name: string | null }>(
      "SELECT code, name FROM market_instrument WHERE code = ANY($1::text[])", [unique],
    );
    for (const row of rows.rows) if (row.name) fromCatalog.set(row.code, row.name);
  }
  return (code: string) => indexNameOf(code) ?? fromCatalog.get(code.trim()) ?? null;
}

/**
 * 这份运行讲的是哪些标的：只认已存产物里的固定字段。
 * 大盘任务就是五指数（多标的，标题沿用任务名）；多来源任务不猜单标的。
 */
export function subjectsOfRun(input: { code: string }): TitleSubject[] {
  if (!input.code.startsWith("market_")) return [];
  return FIVE_INDICES.map((index) => ({ code: index.code, name: index.name }));
}

export type ArtifactClass = "formal" | "drill" | "replay" | "late" | "nonformal";

export interface ConclusionGate {
  run_id: string;
  code: string;
  /** 统一流水线（新协议）运行：结论通知按既有订阅资格入队，不做历史补发。 */
  new_protocol: boolean;
  target_date: string;
  title: string;
  /** 目标日归属：由运行终态决定，不接受调用方声明。 */
  artifact_class: ArtifactClass;
  generator: "model" | "stub";
  formal: boolean;
  digest: string;
  submissions: number;
  reason: string | null;
}

interface RunRow {
  simulation?: boolean;
  purpose?: string | null;
  status: string;
  finished_at: string | null;
  target_date: string;
  created_at: string;
  started_at: string | null;
  trigger_kind: string;
  code: string;
  name: string;
  snapshot: unknown;
  pipeline_protocol?: string | null;
}

interface SubmissionRow { branch_id: string; stage: string; content: Record<string, unknown>; digest: string; model_id: string | null; agent_version_id: string | null }

/** 已发布业务产品在 runner 产物里的位置：读版本，不重新猜状态。 */
const ARTIFACT_KEYS: Record<string, string> = {
  market_postclose_review: "review",
  market_postclose_expectation: "expectation",
  market_preopen_adjust: "preopen",
  market_news_preopen: "news",
  workbench_sector_analysis: "sector",
};

interface ExpectationArtifact {
  version_id?: unknown; formal?: unknown; artifact_class?: unknown; generator?: unknown;
  submissions?: { received?: unknown[]; complete?: unknown } | null;
  non_formal_reason?: unknown; target_date?: unknown;
}

interface SectorArtifact {
  status?: unknown; summary?: { success?: unknown } | null; gaps?: unknown[]; run_id?: unknown;
}

export interface PublishedArtifact {
  /** 本次运行实际发布的业务版本引用；为空表示没有发布产物。 */
  version_ref: string | null;
  artifact_class: ArtifactClass | null;
  generator: "model" | "stub";
  formal: boolean;
  complete: boolean;
  reason: string | null;
}

function artifactsOf(snapshot: unknown): Record<string, unknown> | null {
  if (!Array.isArray(snapshot) || snapshot.length === 0) return null;
  const first = snapshot[0];
  return first && typeof first === "object" ? first as Record<string, unknown> : null;
}

/** 大盘：只认已落库的业务版本（version_id + formal + artifact_class + generator）。 */
/**
 * 统一流水线的新协议结果：正式性、完整性都以原子发布写下的结果行为准。
 * 版本标识用真实运行号（同一份产物只有这一条运行），不编造旧 envelope。
 */
async function readNewProtocolMarketArtifact(
  pool: pg.Pool,
  runId: string,
): Promise<PublishedArtifact> {
  const row = (await pool.query<{
    formal: boolean | null; gaps: unknown; digest: string | null; status: string | null;
  }>(
    `SELECT (m.recap_json->>'formal')::boolean AS formal, m.gaps_json AS gaps,
            s.digest_sha256 AS digest, i.status
       FROM market_analysis_result m
       LEFT JOIN analysis_snapshot s ON s.run_id = m.run_id
       LEFT JOIN analysis_run_index i ON i.run_id = m.run_id
      WHERE m.run_id = $1::bigint`, [runId])).rows[0];
  if (!row) {
    return { version_ref: null, artifact_class: null, generator: "stub", formal: false, complete: false,
      reason: "本次运行没有发布业务版本" };
  }
  const gaps = Array.isArray(row.gaps) ? row.gaps : [];
  const formal = row.formal === true && row.status === "complete";
  const complete = gaps.length === 0;
  return {
    // 指向同一个真实运行：重试/补跑不会换号
    version_ref: `run:${runId}:${row.digest ?? ""}`,
    artifact_class: formal ? "formal" : "nonformal",
    generator: "model",
    formal: formal && complete,
    complete,
    reason: !formal ? "本次不是正式版（手动补跑或回执不齐）" : !complete ? "提交不完整（未收齐全部指数）" : null,
  };
}

/**
 * 新协议板块正式版读面：只看本次运行已发布的域结果、冻结快照与目录状态，
 * 不回读旧 artifacts。正式 = 盘后 + 运行标记 formal + 目录 complete + 全部分支有最终回执。
 */
async function readNewProtocolSectorArtifact(
  pool: pg.Pool,
  runId: string,
): Promise<PublishedArtifact> {
  const row = (await pool.query<{
    formal: boolean | null; session_phase: string | null;
    index_status: string | null; digest: string | null; branches: unknown;
  }>(
    `SELECT r.formal, r.session_phase, i.status AS index_status, s.digest_sha256 AS digest,
            (SELECT branches_json FROM sector_analysis_result WHERE run_id = r.id) AS branches
       FROM job_run r
       LEFT JOIN analysis_run_index i ON i.run_id = r.id
       LEFT JOIN analysis_snapshot s ON s.run_id = r.id
      WHERE r.id = $1::bigint`, [runId])).rows[0];
  if (!row) {
    return { version_ref: null, artifact_class: null, generator: "stub", formal: false, complete: false,
      reason: "本次运行没有发布业务版本" };
  }
  const branches = Array.isArray((row.branches as { branches?: unknown } | null)?.branches)
    ? ((row.branches as { branches: Array<{ status?: string }> }).branches)
    : [];
  const complete = branches.length > 0 && branches.every((branch) => branch.status === "success");
  const formal = row.formal === true && row.session_phase === "postclose"
    && row.index_status === "complete" && complete;
  return {
    // 指向同一个真实运行：重试/补跑不会换号
    version_ref: `run:${runId}:${row.digest ?? ""}`,
    artifact_class: formal ? "formal" : "nonformal",
    generator: "model",
    formal,
    complete,
    reason: formal ? null
      : row.session_phase !== "postclose" ? "本次不是盘后正式版"
        : !complete ? "分支回执不齐：不是完整结论"
          : "本次运行不是正式版",
  };
}

function readMarketArtifact(row: Record<string, unknown> | null, key: string): PublishedArtifact {
  const env = (row?.[key] ?? null) as ExpectationArtifact | null;
  if (!env || typeof env !== "object") {
    return { version_ref: null, artifact_class: null, generator: "stub", formal: false, complete: false, reason: "本次运行没有发布业务版本" };
  }
  const versionRef = typeof env.version_id === "string" && env.version_id ? env.version_id : null;
  const artifactClass = typeof env.artifact_class === "string" ? env.artifact_class as ArtifactClass : null;
  const generator: "model" | "stub" = env.generator === "model" ? "model" : "stub";
  const formal = env.formal === true && artifactClass === "formal";
  const complete = env.submissions
    ? env.submissions.complete === true
    : formal;
  const reason = !versionRef ? "业务版本缺少 version_id，视为未发布"
    : !formal ? (typeof env.non_formal_reason === "string" && env.non_formal_reason
      ? env.non_formal_reason
      : `产物类别为 ${artifactClass ?? "未知"}，不推送`)
      : !complete ? "提交不完整（未收齐全部指数）" : null;
  return { version_ref: versionRef, artifact_class: artifactClass, generator, formal, complete, reason };
}

/** 板块：以运行产物里的分支完成回执为准，失败分支或缺件都不算正式结论。 */
function readSectorArtifact(row: Record<string, unknown> | null): PublishedArtifact {
  const sector = (row?.sector ?? null) as SectorArtifact | null;
  if (!sector || typeof sector !== "object") {
    return { version_ref: null, artifact_class: null, generator: "stub", formal: false, complete: false, reason: "本次运行没有发布板块结论" };
  }
  const success = Number(sector.summary?.success ?? 0);
  const gaps = Array.isArray(sector.gaps) ? sector.gaps.map(String) : [];
  const versionRef = typeof sector.run_id === "string" && sector.run_id ? sector.run_id : null;
  const formal = sector.status === "success" && success > 0 && gaps.length === 0;
  return {
    version_ref: versionRef, artifact_class: formal ? "formal" : "nonformal",
    generator: "model", formal, complete: formal,
    reason: !versionRef ? "板块结论缺少运行引用，视为未发布"
      : sector.status !== "success" ? `板块运行状态 ${String(sector.status)}，不是完整结论`
        : success === 0 ? "没有任何已完成的分支结论"
          : gaps.length > 0 ? `板块结论带缺口：${gaps.join("；")}` : null,
  };
}

/** 消息：以已接受的快照为准（快照按 run_id 唯一），状态与条数决定是否完整。 */
async function readNewsArtifact(pool: pg.Pool, runId: string, targetDate: string, today: string): Promise<PublishedArtifact> {
  const snapshot = (await pool.query<{ id: string; status: string; items: string }>(
    `SELECT s.id::text, s.status, count(i.id)::text AS items
       FROM market_news_snapshot s LEFT JOIN market_news_item i ON i.snapshot_id = s.id
      WHERE s.run_id = $1::bigint GROUP BY s.id, s.status`, [runId])).rows[0];
  if (!snapshot) {
    return { version_ref: null, artifact_class: null, generator: "stub", formal: false, complete: false, reason: "本次运行没有落库的消息快照" };
  }
  const items = Number(snapshot.items);
  const formal = snapshot.status === "success" && items > 0 && targetDate === today;
  return {
    version_ref: snapshot.id, artifact_class: formal ? "formal" : "nonformal",
    generator: "model", formal, complete: formal,
    reason: snapshot.status !== "success" ? `快照状态 ${snapshot.status}，不是完整结论`
      : items === 0 ? "快照没有任何已核消息"
        : targetDate !== today ? `非当日快照（目标日 ${targetDate}，今天 ${today}）` : null,
  };
}

/**
 * 判定一次运行能不能推送：只读 runner 已持久化的产物引用，
 * 产物为空/未发布/非正式一律不发；日期与完整性取自产物本身，不重新造状态。
 */
export async function judgeConclusionGate(
  pool: pg.Pool,
  input: { run_id: string },
): Promise<ConclusionGate | null> {
  const run = (await pool.query<RunRow>(
    `SELECT r.status, r.finished_at::text, r.target_date::text, r.created_at::text,
            r.started_at::text, r.trigger_kind, r.artifacts AS snapshot, r.pipeline_protocol,
            r.run_snapshot->>'purpose' AS purpose,
            (r.run_snapshot->>'simulation')::boolean AS simulation,
            d.code, d.name
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.id = $1::bigint`, [input.run_id])).rows[0];
  if (!run) return null;
  // 标题走共用口径：只有一个标的时名称打头，多标的/无标的沿用任务名
  const title = buildNotificationTitle({ runName: run.name, subjects: subjectsOfRun({ code: run.code }) });
  const base = { run_id: input.run_id, code: run.code, target_date: run.target_date, title, submissions: 0, digest: "",
    new_protocol: Boolean(run.pipeline_protocol) };
  if (!run.finished_at || !["success", "partial"].includes(run.status)) {
    return { ...base, artifact_class: "nonformal", generator: "stub", formal: false, reason: "运行尚未落到成功/部分成功终态" };
  }
  const row = artifactsOf(run.snapshot);
  const guard = readGuardEnv();
  const today = new Intl.DateTimeFormat("en-CA", { timeZone: "Asia/Shanghai" }).format(new Date());
  if (guard.mode !== "takeover" || !guard.takeoverConfirmed) {
    return { ...base, artifact_class: "drill", generator: "stub", formal: false, reason: "当前不是已确认的正式接管实例，产物按演练处理" };
  }
  // 运行用途（入队时固定在 run_snapshot）：模拟→drill；未知→非正式，绝不因"没有 simulation=true"就当正常
  const purpose = run.purpose === "normal" || run.purpose === "simulation"
    ? run.purpose
    : (run.simulation === true ? "simulation" : (run.simulation === false ? "normal" : "unknown"));
  if (purpose === "simulation") {
    return { ...base, artifact_class: "drill", generator: "model", formal: false, reason: "本次是模拟运行，产物不计正式" };
  }
  if (purpose === "unknown") {
    return { ...base, artifact_class: "nonformal", generator: "model", formal: false, reason: "运行用途未知（缺用途标记），不推送也不进正式" };
  }
  const key = ARTIFACT_KEYS[run.code];
  if (!key) {
    return { ...base, artifact_class: "nonformal", generator: "stub", formal: false, reason: "该任务没有可推送的结论产物" };
  }
  // 统一流水线（新协议）的正式大盘结果不写旧 envelope，直接读已发布产物
  const published = run.pipeline_protocol
    ? run.code === "workbench_sector_analysis"
      ? await readNewProtocolSectorArtifact(pool, input.run_id)
      : await readNewProtocolMarketArtifact(pool, input.run_id)
    : run.code === "market_news_preopen"
    ? await readNewsArtifact(pool, input.run_id, run.target_date, today)
    : run.code === "workbench_sector_analysis"
      ? readSectorArtifact(row)
      : readMarketArtifact(row, key);
  // 提交份数只用于正文摘要与审计，不参与门禁判定
  const submissions = (await pool.query<{ n: string }>(
    "SELECT count(*)::text AS n FROM task_submission WHERE run_id = $1::bigint", [input.run_id])).rows[0];
  const digest = published.version_ref ?? "";
  const formal = published.formal && published.complete && published.version_ref !== null;
  return {
    ...base,
    submissions: Number(submissions?.n ?? 0),
    digest,
    artifact_class: formal ? "formal" : (published.artifact_class ?? "nonformal"),
    generator: published.generator,
    formal,
    reason: formal ? null : (published.reason ?? "没有可推送的正式产物"),
  };
}

export interface RunConclusionResult {
  submissions: number;
  artifact_class: ArtifactClass | null;
  queued_feishu: boolean;
  queued_email: boolean;
  reason: string | null;
}

const STAGE_LABEL: Record<string, string> = {
  market_conclusion: "大盘结论",
  sector_selection: "板块结论",
};

function text(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function contentOf(row: SubmissionRow): Record<string, unknown> {
  return row.content ?? {};
}

/**
 * 把提交正文按已知阶段渲染成可读 Markdown；未知结构原样保留 JSON，不猜字段。
 * 标的一律名称优先、代码附在后面：nameOf 只读已存目录/固定指数表，取不到就只写代码。
 */
function renderSubmission(row: SubmissionRow, nameOf: (code: string) => string | null): string {
  const content = contentOf(row);
  const indexCode = text(content.index_code);
  const subjectLabel = indexCode
    ? subjectHeading({ code: indexCode, name: nameOf(indexCode) })
    : row.branch_id;
  const lines: string[] = [`### ${STAGE_LABEL[row.stage] ?? row.stage} · ${subjectLabel}`];
  if (row.stage === "market_conclusion") {
    if (indexCode) lines.push(`指数：${subjectHeading({ code: indexCode, name: nameOf(indexCode) })}`);
    if (text(content.trend_summary)) lines.push("", text(content.trend_summary));
    const scenarios = Array.isArray(content.scenarios) ? content.scenarios : [];
    for (const item of scenarios) {
      const scenario = (item ?? {}) as Record<string, unknown>;
      const probability = typeof scenario.probability === "number" ? `${scenario.probability}%` : "—";
      lines.push(`- ${text(scenario.key) || "情景"}｜${probability}｜${text(scenario.path_hint)}`);
      if (text(scenario.invalidation)) lines.push(`  - 失效条件：${text(scenario.invalidation)}`);
      const bPoint = (scenario.b_point ?? {}) as Record<string, unknown>;
      if (text(bPoint.state)) lines.push(`  - B 点：${text(bPoint.state)}${text(bPoint.trigger) ? `（${text(bPoint.trigger)}）` : ""}`);
    }
  } else if (row.stage === "sector_selection") {
    const boards = Array.isArray(content.boards) ? content.boards : [];
    const instruments = Array.isArray(content.instruments) ? content.instruments : [];
    const candidates = Array.isArray(content.candidates) ? content.candidates : [];
    if (boards.length) {
      lines.push("", "板块：");
      for (const board of boards) {
        const item = (board ?? {}) as Record<string, unknown>;
        const boardCode = text(item.board_code);
        lines.push(`- ${boardCode ? subjectHeading({ code: boardCode, name: nameOf(boardCode) }) : boardCode}：${text(item.reason)}`);
      }
    }
    for (const candidate of [...instruments, ...candidates]) {
      const item = (candidate ?? {}) as Record<string, unknown>;
      const entry = (item.entry ?? {}) as Record<string, unknown>;
      const code = text(item.code);
      lines.push(`- ${code ? subjectHeading({ code, name: nameOf(code) }) : code}｜${text(item.reason)}`
        + `${text(entry.status) ? `｜${text(entry.status)}` : ""}`
        + `${text(entry.price_zone) ? `｜区间 ${text(entry.price_zone)}` : ""}`);
      if (text(entry.condition)) lines.push(`  - 触发条件：${text(entry.condition)}`);
      if (text(entry.invalidation)) lines.push(`  - 失效条件：${text(entry.invalidation)}`);
    }
    if (!boards.length && !instruments.length && !candidates.length) lines.push("", "本次空名单（有效结论）。");
  } else {
    lines.push("", "```json", JSON.stringify(content, null, 2), "```");
  }
  return lines.join("\n");
}

/** 按已发布产物渲染结论正文：先在业务版本里取，取不到才退回提交原文。 */
async function buildConclusionContent(
  pool: pg.Pool,
  gate: ConclusionGate,
  rows: SubmissionRow[],
): Promise<string> {
  if (gate.code.startsWith("market_")) {
    const run = (await pool.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint", [gate.run_id])).rows[0];
    const row = artifactsOf(run?.artifacts);
    const key = ARTIFACT_KEYS[gate.code] ?? "review";
    const env = (row?.[key] ?? null) as (ExpectationArtifact & {
      indices?: Array<{ index_code: string; trend_summary: string; scenarios?: Array<Record<string, unknown>> }>;
      scenarios?: Array<Record<string, unknown>>;
      decision?: string | null; adjust_reason?: string | null; gaps?: string[];
    }) | null;
    if (env) {
      const lines: string[] = [`版本 ${gate.digest.slice(0, 8)}｜目标日 ${gate.target_date}`];
      const indices = Array.isArray(env.indices) ? env.indices : [];
      if (indices.length) {
        for (const index of indices) {
          lines.push("", `### ${subjectHeading({ code: index.index_code, name: indexNameOf(index.index_code) })}`, index.trend_summary);
          for (const scenario of index.scenarios ?? []) {
            lines.push(`- ${text(scenario.key) || "情景"}｜${typeof scenario.probability === "number" ? `${scenario.probability}%` : "—"}｜${text(scenario.path_hint)}`);
            const bPoint = (scenario.b_point ?? {}) as Record<string, unknown>;
            if (text(bPoint.state)) lines.push(`  - B 点：${text(bPoint.state)}${text(bPoint.trigger) ? `（${text(bPoint.trigger)}）` : ""}`);
          }
        }
      } else {
        for (const scenario of env.scenarios ?? []) {
          lines.push(`- ${text(scenario.key) || "情景"}｜${typeof scenario.probability === "number" ? `${scenario.probability}%` : "—"}｜${text(scenario.path_hint)}`);
        }
      }
      if (env.decision) lines.push("", `本次决定：${env.decision === "adjust" ? "调整" : "维持"}${text(env.adjust_reason) ? `（${text(env.adjust_reason)}）` : ""}`);
      return lines.join("\n");
    }
  }
  if (gate.code === "workbench_sector_analysis" && gate.new_protocol) {
    // 新协议：正文按本次运行最终回执渲染（板块→候选→完成），不读旧 artifacts
    const receipts = (await pool.query<{ branch_id: string; stage: string; content: Record<string, unknown> }>(
      `SELECT DISTINCT ON (branch_id, stage) branch_id, stage, content
         FROM task_submission WHERE run_id = $1::bigint
        ORDER BY branch_id, stage, version_no DESC`, [gate.run_id])).rows;
    const lines: string[] = [`版本 ${gate.digest.slice(0, 8)}｜目标日 ${gate.target_date}`];
    const byBranch = new Map<string, typeof receipts>();
    for (const row of receipts) {
      const list = byBranch.get(row.branch_id) ?? [];
      list.push(row);
      byBranch.set(row.branch_id, list);
    }
    for (const [branchId, rows] of byBranch) {
      const boards = (rows.find((row) => row.stage === "boards")?.content.boards ?? []) as Array<Record<string, unknown>>;
      const candidates = (rows.find((row) => row.stage === "candidates")?.content.candidates ?? []) as Array<Record<string, unknown>>;
      const done = rows.find((row) => row.stage === "complete");
      if (boards.length === 0 && candidates.length === 0 && !done) continue;
      lines.push("", `### 分支 ${branchId}`);
      for (const board of boards) {
        lines.push(`- 板块 ${text(board.board_code)}：${text(board.reason)}`);
      }
      for (const pick of candidates) {
        const entry = (pick.entry ?? {}) as Record<string, unknown>;
        lines.push(`- 标的 ${text(pick.code)}（${text(pick.board_code)}）：${text(pick.reason)}`
          + (text(entry.condition) ? `｜介入条件 ${text(entry.condition)}` : "")
          + (text(entry.invalidation) ? `｜失效 ${text(entry.invalidation)}` : ""));
      }
      if (text(done?.content.empty_reason)) lines.push(`- 空名单原因：${text(done?.content.empty_reason)}`);
    }
    if (lines.length > 1) return lines.join("\n");
  }
  if (gate.code === "workbench_sector_analysis") {
    const run = (await pool.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint", [gate.run_id])).rows[0];
    const sector = (artifactsOf(run?.artifacts)?.sector ?? null) as {
      branches?: Array<{ agent_id: string; output?: { summary?: string; points?: string[] } | null }>;
    } | null;
    const lines: string[] = [`版本 ${gate.digest.slice(0, 8)}｜目标日 ${gate.target_date}`];
    for (const branch of sector?.branches ?? []) {
      if (!branch.output) continue;
      lines.push("", `### 分支 ${branch.agent_id}`, text(branch.output.summary));
      for (const point of branch.output.points ?? []) lines.push(`- ${text(point)}`);
    }
    if (lines.length > 1) return lines.join("\n");
  }
  if (gate.code === "market_news_preopen") {
    const { getLatestMarketNews } = await import("../market-news/repo.js");
    const snapshot = await getLatestMarketNews(pool, gate.target_date);
    if (snapshot) {
      const lines = [`偏向 ${snapshot.market_bias}`, "", snapshot.summary];
      for (const item of snapshot.items.slice(0, 10)) {
        lines.push("", `### ${item.title}`, `来源：${item.source_name}｜发布 ${item.published_at ?? "待核"}`, item.impact_note);
      }
      return lines.join("\n");
    }
  }
  // 板块候选与板块名的中文名称从标的目录补齐：只读已存字段，缺名字就只显示代码
  const codes = new Set<string>();
  for (const row of rows) {
    const content = contentOf(row);
    const candidates = [
      ...(Array.isArray(content.boards) ? content.boards : []),
      ...(Array.isArray(content.instruments) ? content.instruments : []),
      ...(Array.isArray(content.candidates) ? content.candidates : []),
    ];
    for (const raw of candidates) {
      const item = (raw ?? {}) as Record<string, unknown>;
      const code = text(item.code) || text(item.board_code);
      if (code) codes.add(code);
    }
    if (text(content.index_code)) codes.add(text(content.index_code));
  }
  const nameOf = await marketNameResolver(pool, [...codes]);
  return rows.map((row) => renderSubmission(row, nameOf)).join("\n\n");
}

/**
 * 运行结束后的结论入队：门禁读已发布业务版本，事件键绑该版本引用，
 * 同一运行重试、同一版本被复用都只入队一次；两渠道共用同一判定。
 */
export async function enqueueRunConclusion(
  pool: pg.Pool,
  input: { run_id: string },
): Promise<RunConclusionResult> {
  const gate = await judgeConclusionGate(pool, input);
  if (!gate) return { submissions: 0, artifact_class: null, queued_feishu: false, queued_email: false, reason: "运行不存在" };
  const rows = (await pool.query<SubmissionRow>(
    `SELECT branch_id, stage, content, digest, model_id::text, agent_version_id::text
       FROM task_submission WHERE run_id = $1::bigint ORDER BY id`, [input.run_id])).rows;
  const body = gate.formal ? await buildConclusionContent(pool, gate, rows) : "";
  const summary = body ? `## ${gate.title}\n\n目标日 ${gate.target_date}\n\n${body}` : "";
  const decision = shouldEnqueueTaskConclusion({
    generator: gate.generator, formal: gate.formal, summary,
  });
  if (!decision.queue) {
    return {
      submissions: rows.length, artifact_class: gate.artifact_class,
      queued_feishu: false, queued_email: false, reason: gate.reason ?? decision.reason,
    };
  }
  const eventKey = `${gate.code}:${gate.digest}`;
  const base = {
    run_id: input.run_id, code: gate.code, target_date: gate.target_date,
    title: gate.title, generator: gate.generator, formal: gate.formal, summary,
  };
  let queuedFeishu = false;
  let queuedEmail = false;
  let reason: string | null = null;
  try {
    const feishu = await enqueueTaskConclusion(
      pool,
      { ...base, event_key: eventKey },
      // 只为新协议大盘正式结论加订阅资格；老协议与其它飞书任务沿用原行为
      { requireSubscription: gate.new_protocol },
    );
    queuedFeishu = feishu.queued;
    reason = feishu.reason;
  } catch (error) {
    reason = `飞书入队失败：${(error as Error).message}`;
  }
  try {
    queuedEmail = await enqueueTaskConclusionEmail(pool, {
      event_key: eventKey, task_code: gate.code,
      subject: `${gate.title}｜${gate.target_date}`,
      content: summary, target_date: gate.target_date,
      generator: gate.generator, formal: gate.formal,
    });
  } catch (error) {
    reason = `${reason ? `${reason}；` : ""}邮件入队失败：${(error as Error).message}`;
  }
  return {
    submissions: rows.length, artifact_class: gate.artifact_class,
    queued_feishu: queuedFeishu, queued_email: queuedEmail, reason,
  };
}

/**
 * 失败/缺口告警：与结论是两个独立事件，订阅也分开。
 * 只对 failed/partial/missed 且真的带缺口的终态入队；成功且无缺口不发。
 */
export async function enqueueRunAlert(
  pool: pg.Pool,
  input: { run_id: string },
): Promise<{ queued_feishu: boolean; queued_email: boolean; reason: string | null }> {
  const run = (await pool.query<{ status: string; target_date: string; gaps: unknown; code: string; name: string }>(
    `SELECT r.status, r.target_date::text, r.data_gaps AS gaps, d.code, d.name
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.id = $1::bigint`, [input.run_id])).rows[0];
  if (!run) return { queued_feishu: false, queued_email: false, reason: "运行不存在" };
  const gaps = Array.isArray(run.gaps) ? run.gaps.map(String).filter(Boolean) : [];
  if (!["failed", "partial", "missed", "queued"].includes(run.status)) {
    return { queued_feishu: false, queued_email: false, reason: "运行成功，无需告警" };
  }
  if (gaps.length === 0) return { queued_feishu: false, queued_email: false, reason: "没有可告警的缺口" };
  // 告警与结论同一套标题：只有一个标的时名称打头，其余沿用任务名
  const base = {
    code: run.code, target_date: run.target_date,
    title: buildNotificationTitle({ runName: run.name, subjects: subjectsOfRun({ code: run.code }) }),
    status: run.status, gaps,
  };
  let queuedFeishu = false;
  let queuedEmail = false;
  let reason: string | null = null;
  try {
    const feishu = await enqueueTaskAlert(pool, { ...base, run_id: input.run_id });
    queuedFeishu = feishu.queued;
    reason = feishu.reason;
  } catch (error) {
    reason = `飞书告警入队失败：${(error as Error).message}`;
  }
  try {
    queuedEmail = await enqueueTaskAlertEmail(pool, base);
  } catch (error) {
    reason = `${reason ? `${reason}；` : ""}邮件告警入队失败：${(error as Error).message}`;
  }
  return { queued_feishu: queuedFeishu, queued_email: queuedEmail, reason };
}
