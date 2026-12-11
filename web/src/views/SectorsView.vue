<script setup lang="ts">
// 06 · 板块分析「C 证据核对」：日期与时点、运行、分支共用一套选中；
// 先核对候选的理由/反证/冻结证据，再显式确认入池；写入只走新契约并展示服务端回执。
// 旧协议运行按原 run 号兼容读取，没有冻结就明示，不拿别的运行冒充。
import { computed, nextTick, onMounted, onUnmounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { today } from "@internationalized/date";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import AnalysisTimePoints from "../components/AnalysisTimePoints.vue";
import { apiClient } from "../api/client";
import { linkedDay } from "../utils/briefing";
import { instrumentName, namedText, resolveNames } from "../utils/instrument-names";
import { openMarketDrawer } from "../utils/market-drawer";
import { openTaskRunDrawer } from "../utils/task-run-drawer";
import {
  PHASE_LABELS,
  STATUS_LABELS,
  friendlyBranchError,
  isLegacyBranchPlaceholders,
  parseGapItem,
} from "../utils/analysis-format";

interface TimePoint {
  run_id: string; analysis_at: string; session_phase: string | null; trigger_kind: string;
  status: string; formal: boolean; published: boolean; index_status: string | null;
  awaiting_data: boolean; time_source: string;
}
interface TimelineData { date: string; domain: string; items: TimePoint[]; default_run_id: string | null }
interface SnapshotPart { part_key: string; data_source: string; as_of: string; fetched_at: string | null; row_count: number }
interface SnapshotSummary {
  snapshot_id: number; as_of: string; captured_at: string; session_phase: string;
  complete: boolean; digest: string; gaps: string[]; parts: SnapshotPart[];
}
interface Candidate {
  instrument_code: string; board_code: string | null; name: string | null;
  reason: string | null; counter_evidence: string[]; evidence_refs: string[];
  indicators: Array<{ name?: string; value?: unknown; unit?: string | null }>;
  entry: { condition?: string; invalidation?: string; status?: string } | null;
  invalidation: string | null; submission_id: string; receipt_version_no: number;
}
interface SectorBoard { board_code: string; name: string | null; reason: string; evidence_refs: string[] }
interface BranchView {
  branch_id: string; agent_id: string; agent_name: string | null; version_no: number;
  status: string; error: string | null; completed: boolean; empty_reason: string | null;
  boards: SectorBoard[]; candidates: Candidate[];
}
interface RunDetail {
  run: {
    run_id: string; status: string; target_date: string; session_phase: string | null;
    analysis_at: string; side_effect_policy: string; formal: boolean; trigger_kind: string;
    scope_key: string; gaps: string[]; log: string;
    /** 服务端协议标识：tool_evidence=2.0 按需证据；snapshot=旧冻结。 */
    data_mode?: string;
    /** 统一流水线协议；旧链运行没有这一列。 */
    pipeline_protocol?: string | null;
  };
  /** 2.0 报告的最小投影：行情截至（未绑定为 null）与适用日。 */
  market_as_of?: string | null;
  for_date?: string | null;
  snapshot: SnapshotSummary | null;
  result: null | { branches_json?: { branches?: Array<{ branch_id: string; status: string; error?: string }> }; gaps_json?: string[] };
  branches: BranchView[];
  candidates?: Candidate[];
  adopt: { eligible: boolean; reason: string | null } | null;
}
interface QuotaState { used: number; remaining: number; limit: number; codes: string[] }
interface Receipt {
  created: boolean; instrument_code: string; board_code: string | null; entry_id: string | null;
  entry_origin: string; source_run_id: string; branch_id: string | null; agent_id: string;
  agent_version_id: string; submission_id: string | null; provenance_known: boolean;
  used: number; remaining: number; limit: number; reason?: string;
}
interface LegacyRun {
  run_id: string; date: string; status: string;
  branches: Array<{
    agent_id: string; version_no: number; status: string; error: string | null;
    output?: {
      sectors: Array<{ board_code: string; board_name: string; reason: string; evidence: string[]; counter_evidence: string[]; invalidation: string }>;
      instruments: Array<{ code: string; name: string; sector_code: string; reason: string; evidence: string[]; invalidation: string; close: number | null }>;
      pool_results: Array<{ code: string; pooled: boolean; idempotent: boolean; reason: string | null }>;
      empty_reason?: string; gaps: string[];
    } | null;
  }>;
}

const route = useRoute();
const router = useRouter();
const date = ref("");
const runId = ref("");
const branchId = ref("");
const detail = ref<RunDetail | null>(null);
const legacy = ref<LegacyRun | null>(null);
const loading = ref(true);
const error = ref("");
const notice = ref("");
const followNote = ref("");
const canWrite = ref(false); // 能力未查明一律按禁写
const writeReason = ref("");

const quota = ref<QuotaState | null>(null);
const verify = ref<{ branch: BranchView; candidate: Candidate } | null>(null);
const receipt = ref<Receipt | null>(null);
/** 深链指定了运行号时，先按它定位；定位前不接受时点条上报的默认选择。 */
const lockedRun = ref<string | null>(null);
const adoptError = ref("");
const adopting = ref(false);
const retrying = ref(false);
/** 核对面板的焦点与 Esc：打开时聚焦面板，关闭后焦点回到「核对」按钮。 */
const verifyPanel = ref<HTMLElement | null>(null);
let verifyReturnFocus: HTMLElement | null = null;

const phaseLabels = PHASE_LABELS;
const statusLabels = STATUS_LABELS;
const ACTIVE = ["prechecking", "acquiring", "running", "committing"];
const branch = computed(() => detail.value?.branches.find((item) => item.branch_id === branchId.value) ?? null);
const parsedSnapshotGaps = computed(() => (detail.value?.snapshot?.gaps ?? []).map(parseGapItem));
const branchErrorInfo = computed(() => friendlyBranchError(branch.value?.error ?? null));
/** 抽屉里的行情时点只回读已记录值；没有记录就写未记录，不用目标日时间硬造。 */
const verifyMarketAsOf = computed(() => {
  if (isEvidence2.value) return "未记录";
  const at = detail.value?.snapshot?.as_of ?? null;
  return at ? clockFull(at) : "未记录";
});
/** 2.0 工具证据运行：只读、无快照入口、无采纳与额度查询。 */
const isEvidence2 = computed(() => detail.value?.run.data_mode === "tool_evidence");
/** 旧协议结果：按服务端协议识别旧正文，不用“有没有快照”猜。 */
const isLegacy = computed(() => Boolean(legacy.value) && !isEvidence2.value);
/** 2.0 的缺项来自运行本身；旧协议仍看冻结快照。 */
const runGaps = computed(() => (detail.value?.run.gaps ?? []).map(parseGapItem));
const evidenceMarketAsOf = computed(() => {
  const at = detail.value?.market_as_of ?? null;
  return at ? clockFull(at) : "未记录（本次运行没有绑定行情锚点）";
});
const evidenceForDate = computed(() => detail.value?.for_date ?? "未记录");
/** 只有当日盘中、零副作用、已发布的运行才能写入；其余只读证据。 */
const adoptBlocker = computed((): string => {
  const run = detail.value?.run;
  if (!run) return "未选中运行";
  if (loading.value) return "正在读取运行，暂不可提交";
  if (!canWrite.value) return `只读实例：${writeReason.value || "不能写入"}`;
  if (quota.value === null) return "本次运行的采纳额度尚未核实，暂不可提交";
  // 资格以服务端口径为准：浏览器时钟不参与"今天"的判断；服务端没给资格就禁用
  const verdict = detail.value?.adopt;
  if (!verdict) return "服务端未给出本次运行的采纳资格，暂不可提交";
  if (!verdict.eligible) return verdict.reason ?? "本次运行当前不可采纳";
  // 额度已满：该标的还没采纳过就禁止写入，但证据仍可查看
  const candidate = verify.value?.candidate;
  if (candidate && quota.value && quota.value.remaining === 0
    && !quota.value.codes.includes(candidate.instrument_code)) {
    return `本次运行已采纳 ${quota.value.used}/${quota.value.limit} 只，达到上限：证据仍可查看，不会再写入`;
  }
  return "";
});
function clockFull(iso: string): string {
  const at = new Date(iso);
  if (!Number.isFinite(at.getTime())) return iso;
  return new Intl.DateTimeFormat("sv-SE", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(at);
}
const branchLabel = (item: BranchView) => item.agent_name ?? `Agent #${item.agent_id}`;
/** 板块名优先用分支里带出来的名称，查不到就显示代码，不写「名称待核」。 */
function boardLabel(code: string | null): string {
  if (!code) return "板块未记录";
  const found = detail.value?.branches?.flatMap((item) => item.boards ?? []).find((item) => item?.board_code === code);
  return found?.name || code;
}
function open(code: string, name: string | null, kind: string) {
  openMarketDrawer({ code, name: instrumentName(code, name), kind });
}

let selectionSeq = 0;
let followTimer: ReturnType<typeof setInterval> | null = null;
/** 跟随代次：每次开始/停止跟随都递增，用来让迟到的轮询回包失效。 */
let followSeq = 0;

function writeUrl(): void {
  void router.push({ query: { ...route.query, date: date.value, run: runId.value, ...(branchId.value ? { branch: branchId.value } : {}) } });
}
function stopFollow(note = ""): void {
  // 停止即作废所有在途轮询代次，迟到回包不得再清提示或改定时器
  followSeq += 1;
  if (followTimer) { clearInterval(followTimer); followTimer = null; }
  followNote.value = note;
}
function startFollow(id: string): void {
  stopFollow(`跟随中（运行 #${id}），每 6 秒刷新进度`);
  const gen = followSeq;
  followTimer = setInterval(() => { void followTick(id, gen); }, 6000);
}
async function followTick(id: string, gen: number): Promise<void> {
  // 进入前先核对：原号 + 代次都对才是当前批次的轮询
  if (runId.value !== id || gen !== followSeq) return;
  const tl = await apiClient.get<TimelineData>(`/api/workbench/analysis/sector/timeline?date=${encodeURIComponent(date.value)}`);
  // 回包后必须再核一次：切换批次/日期或卸载后，旧回包不得清掉新批次的提示与定时器
  if (runId.value !== id || gen !== followSeq) return;
  if (!tl.ok) return;
  const mine = tl.data.items.find((item) => item.run_id === id);
  if (mine && !ACTIVE.includes(mine.status)) {
    stopFollow("");
    if (runId.value === id) await loadDetail(id, { writeUrl: true });
    return;
  }
  if (mine) followNote.value = `跟随中（运行 #${id}）：${statusLabels[mine.status] ?? mine.status}`;
}

async function loadDetail(id: string, options: { writeUrl?: boolean } = {}): Promise<void> {
  const seq = ++selectionSeq;
  loading.value = true; error.value = ""; notice.value = "";
  verify.value = null; receipt.value = null; adoptError.value = "";
  const res = await apiClient.get<RunDetail>(`/api/workbench/analysis/sector/runs/${id}`);
  if (seq !== selectionSeq) return;
  loading.value = false;
  if (!res.ok) {
    detail.value = null; legacy.value = null;
    error.value = res.code === "NOT_FOUND" ? `未找到运行 ${id}（不属于板块域）。` : res.message;
    return;
  }
  detail.value = res.data;
  legacy.value = null;
  const run = res.data.run;
  // 旧协议结果：按原运行号在同一分析日的旧列表里精确取，不拿别的号顶替。
  // 有的旧链运行带冻结身份但没有发布的新协议结果，页面的分支只是 unknown 占位，
  // 这时同样去旧工件里取正文，不能拿占位分支当结论展示。
  if (res.data.run.data_mode !== "tool_evidence"
    && (res.data.branches.length === 0 || isLegacyBranchPlaceholders(run, res.data.branches))) {
    const olds = await apiClient.get<LegacyRun[]>(`/api/workbench/sectors/runs?date=${run.target_date}&limit=100`);
    if (seq !== selectionSeq) return;
    legacy.value = olds.ok ? (olds.data.find((item) => item.run_id === id) ?? null) : null;
    if (legacy.value) void resolveNames(legacy.value.branches);
  }
  const preferred = res.data.branches.find((item) => item.completed) ?? res.data.branches[0];
  if (!res.data.branches.some((item) => item.branch_id === branchId.value)) branchId.value = preferred?.branch_id ?? "";
  if (options.writeUrl) writeUrl();
  await loadQuota({ id, seq });
  // 等额度期间可能已经切到别的批次：旧请求不得再启动/重启跟随
  if (seq !== selectionSeq || runId.value !== id) return;
  if (ACTIVE.includes(run.status)) startFollow(id); else stopFollow();
}

/**
 * 额度只属于发起时的那个运行：按 runId + 选中代次锁定，迟到回包直接丢弃，
 * 避免切批次后把旧运行的额度/资格挂到新运行上。
 */
async function loadQuota(expected: { id: string; seq: number } = { id: runId.value, seq: selectionSeq }): Promise<void> {
  quota.value = null;
  if (!expected.id || isEvidence2.value) return; // 2.0 只读：不查询采纳额度
  const res = await apiClient.get<QuotaState>(`/api/workbench/analysis/runs/${expected.id}/adopt`);
  if (expected.id !== runId.value || expected.seq !== selectionSeq) return;
  if (res.ok) quota.value = res.data;
}

async function selectRun(id: string, meta: { user?: boolean } = {}): Promise<void> {
  if (meta.user === false && lockedRun.value && lockedRun.value !== id) return;
  if (meta.user !== false) lockedRun.value = null;
  runId.value = id;
  // 用户点击才写地址；载入默认/深链不写
  await loadDetail(id, { writeUrl: meta.user !== false });
}

function selectBranch(id: string): void {
  branchId.value = id;
  verify.value = null; receipt.value = null;
  writeUrl();
}

/** 打开核对面板：先把候选身份、分支、回执与冻结证据摆出来，不写入。 */
async function openVerify(target: BranchView, candidate: Candidate): Promise<void> {
  if (isEvidence2.value) return; // 2.0 只读结论，不打开采纳核对
  verifyReturnFocus = (document.activeElement as HTMLElement | null) ?? null;
  verify.value = { branch: target, candidate };
  receipt.value = null; adoptError.value = "";
  const seqAtOpen = selectionSeq;
  await loadQuota({ id: runId.value, seq: seqAtOpen });
  if (seqAtOpen !== selectionSeq || !verify.value) return;
  await nextTick();
  verifyPanel.value?.focus();
}
async function cancelVerify(): Promise<void> {
  // 取消不写任何东西，只收起面板，并把焦点还给打开它的按钮
  verify.value = null; receipt.value = null; adoptError.value = "";
  verifyReturnFocus?.focus?.();
  verifyReturnFocus = null;
}
async function confirmAdopt(): Promise<void> {
  const target = verify.value;
  if (!target || adopting.value) return;
  if (adoptBlocker.value) { adoptError.value = adoptBlocker.value; return; }
  // 写操作绑定发起时的运行与代次：切换批次后回包只用于提示，不落到当前视图
  const id = runId.value;
  const seq = selectionSeq;
  adopting.value = true; adoptError.value = "";
  const res = await apiClient.post<Receipt>(`/api/workbench/analysis/runs/${id}/adopt`, {
    action: "add_to_pool",
    instrument_code: target.candidate.instrument_code,
    board_code: target.candidate.board_code ?? target.branch.boards?.[0]?.board_code ?? "",
    branch_id: target.branch.branch_id,
    submission_id: target.candidate.submission_id,
  });
  adopting.value = false;
  const stale = id !== runId.value || seq !== selectionSeq;
  if (!res.ok) {
    if (stale) { notice.value = `运行 #${id} 的采纳请求已返回失败，当前已切换到其它批次，未改动本页状态`; return; }
    adoptError.value = res.code === "RUN_ADOPT_QUOTA_EXHAUSTED"
      ? `本次运行已采纳 ${String(res.extra?.used ?? 2)} 只，达到上限：证据仍可查看，不会再写入`
      : res.code === "ADOPT_RUN_EXPIRED" ? "该运行不是今天，已超过可采纳范围（证据仍可查看）"
        : res.code === "ADOPT_BRANCH_INCOMPLETE" ? "这个分支还没有最终完成回执，不能采纳"
          : res.message;
    await loadQuota();
    return;
  }
  if (stale) {
    notice.value = `已按运行 #${id} 受理采纳（${res.data.instrument_code}），当前已切换到其它批次：请回原批次查看回执`;
    return;
  }
  receipt.value = res.data;
  await loadQuota({ id, seq });
  if (id !== runId.value || seq !== selectionSeq) return;
  // 重复确认只回显服务端回读的首次归属；旧记录没有首次证据时如实说"未记录"，不拿本次选中的分支顶替
  const origin = res.data.provenance_known && res.data.branch_id
    ? `分支 ${res.data.branch_id}`
    : "首次来源未记录（旧记录）";
  notice.value = res.data.created
    ? `已加入关注池：${res.data.instrument_code}（分支 ${res.data.branch_id ?? "—"}），剩余 ${res.data.remaining} 只`
    : `之前已采纳过，返回原归属：${res.data.instrument_code}（${origin}），剩余 ${res.data.remaining} 只`;
  await refreshBranches(id, seq);
}
/** 采纳后按同一 run 重读分支视图，不改选中、不跳号；切走就丢弃。 */
async function refreshBranches(id = runId.value, seq = selectionSeq): Promise<void> {
  const res = await apiClient.get<RunDetail>(`/api/workbench/analysis/sector/runs/${id}`);
  if (!res.ok || runId.value !== id || seq !== selectionSeq) return;
  detail.value = res.data;
}

async function retryFailed(): Promise<void> {
  notice.value = "";
  if (retrying.value) return; // 防重复点击：同一时刻只允许一次受理
  const state = detail.value?.run.status ?? "";
  // 只允许原号、失败/部分状态、且当前实例可写；其余禁止发请求
  if (!runId.value || loading.value || !canWrite.value || !["partial", "failed"].includes(state)) {
    notice.value = loading.value ? "正在读取运行，暂不可重试"
      : !canWrite.value ? "只读实例：不能重试" : "当前运行不可重试（只在失败或部分成功时提供）";
    return;
  }
  // 受理与刷新都锁定发起时的运行号：切批次后不拿旧回包刷新新批次
  const id = runId.value;
  const seq = selectionSeq;
  retrying.value = true;
  const res = await apiClient.post<{ run_id: string; retried: boolean; attempt: number }>(
    `/api/workbench/analysis/sector/runs/${id}/retry`,
  );
  retrying.value = false;
  if (id !== runId.value || seq !== selectionSeq) {
    notice.value = res.ok
      ? `已按运行 #${id} 受理续跑（第 ${res.data.attempt} 次），当前已切换到其它批次：请回原批次查看状态`
      : `运行 #${id} 的续跑请求已返回失败，当前已切换到其它批次，未改动本页状态`;
    return;
  }
  if (!res.ok) { notice.value = res.code === "RUN_NOT_RETRYABLE" ? "本次运行不可重试（没有未完成分支或仍在途）" : res.message; return; }
  // 受理与终态分开说：2.0 只回放原证据、只续未完成分支，不重新取数
  const accepted = isEvidence2.value
    ? `已受理续跑（运行 #${res.data.run_id}，第 ${res.data.attempt} 次）：只回放原证据、只续未完成分支`
    : `已受理重试（运行 #${res.data.run_id}，第 ${res.data.attempt} 次）：按原冻结快照只重试失败分支`;
  notice.value = accepted;
  await loadDetail(id);
  if (id !== runId.value || seq !== selectionSeq) return;
  const nowState = detail.value?.run.status ?? "";
  notice.value = `${accepted}；当前${ACTIVE.includes(nowState) ? "仍在执行" : `已到终态：${statusLabels[nowState] ?? nowState}`}`;
}

async function loadDate(day: string, options: { ignoreRouteRun?: boolean } = {}): Promise<void> {
  if (options.ignoreRouteRun) lockedRun.value = null;
  const seq = ++selectionSeq;
  date.value = day; loading.value = true; error.value = ""; detail.value = null; legacy.value = null;
  verify.value = null; receipt.value = null;
  const tl = await apiClient.get<TimelineData>(`/api/workbench/analysis/sector/timeline?date=${encodeURIComponent(day)}`);
  if (seq !== selectionSeq) return;
  if (!tl.ok) { loading.value = false; error.value = tl.message; return; }
  loading.value = false;
  const fromRoute = options.ignoreRouteRun ? "" : (typeof route.query.run === "string" ? route.query.run : "");
  // 地址里的运行优先；不存在就明示，不回落默认
  if (fromRoute) {
    lockedRun.value = fromRoute;
    if (!tl.data.items.some((item) => item.run_id === fromRoute)) {
      runId.value = fromRoute;
      error.value = `未找到运行 ${fromRoute}（${day} 的板块时点里没有它），未切换到其它运行。`;
      return;
    }
    runId.value = fromRoute;
    return void loadDetail(fromRoute);
  }
  const target = tl.data.default_run_id ?? tl.data.items.at(-1)?.run_id ?? "";
  if (!target) { loading.value = false; return; }
  runId.value = target;
  await loadDetail(target);
}

async function readCapability(): Promise<void> {
  const res = await apiClient.get<{ can_write: boolean; write_reason: string | null }>("/api/workbench/instance");
  if (res.ok) {
    canWrite.value = res.data.can_write !== false;
    writeReason.value = res.data.write_reason ?? (canWrite.value ? "" : "该实例为只读，不能采纳");
  }
}

onMounted(async () => {
  await readCapability();
  const requested = linkedDay(route.query.date);
  if (typeof route.query.branch === "string") branchId.value = route.query.branch;
  if (requested) { await loadDate(requested); return; }
  const latest = await apiClient.get<TimelineData>(`/api/workbench/analysis/sector/timeline?date=${today("Asia/Shanghai").toString()}`);
  const day = latest.ok && latest.data.items.length
    ? latest.data.date
    : (await apiClient.get<TimelineData>(`/api/workbench/analysis/sector/timeline?date=${today("Asia/Shanghai").toString()}`)).ok
      ? today("Asia/Shanghai").toString() : today("Asia/Shanghai").toString();
  await loadDate(day);
});
/** Esc 收起核对面板：读证据时不用鼠标也能退出。 */
function onKeydown(event: KeyboardEvent): void {
  if (event.key === "Escape" && verify.value) {
    event.preventDefault();
    void cancelVerify();
  }
}
onMounted(() => { window.addEventListener("keydown", onKeydown); });
onUnmounted(() => { window.removeEventListener("keydown", onKeydown); stopFollow(); });
</script>

<template>
  <div class="page">
    <section class="card">
      <div class="card-head">
        <h1 class="page-title">板块分析</h1>
        <div class="head-actions">
          <UiDatePicker :model-value="date" aria-label="分析日期" @update:model-value="(day) => { lockedRun = null; void router.replace({ query: { date: day } }).then(() => loadDate(day, { ignoreRouteRun: true })); }" />
          <button class="btn" type="button" @click="loadDate(date)">刷新</button>
        </div>
      </div>
      <!-- 日期 + 时点是唯一一套选择：所选运行同时驱动正文、冻结与采纳 -->
      <AnalysisTimePoints domain="sector" :date="date" :selected="runId" :show-snapshot="false"
        @select="selectRun" @complete="selectRun" />
      <p v-if="followNote" class="muted" role="status" data-testid="follow-note">{{ followNote }}</p>
      <p v-if="notice" class="muted" role="status" data-testid="notice">{{ notice }}</p>
      <p v-if="error" role="alert" class="bad" data-testid="page-error">{{ error }}</p>
      <p v-if="loading" role="status">正在读取运行…</p>

      <template v-else-if="runId && (detail || legacy) && !error">
        <div class="run-meta" data-testid="run-meta">
          <button type="button" class="run-link" data-testid="sectors-run"
                  :aria-label="`查看运行 #${runId} 的执行详情`"
                  @click="openTaskRunDrawer({ runId, kind: 'agent' })">运行 #{{ runId }}</button>
          <span v-if="detail">· {{ phaseLabels[detail.run.session_phase ?? ""] ?? "分析" }} · {{ statusLabels[detail.run.status] ?? detail.run.status }}
            <template v-if="detail.run.formal"> · 正式</template></span>
          <span v-if="detail">· 分析时点 {{ clockFull(detail.run.analysis_at) }}</span>
          <span v-if="isEvidence2">· 行情 {{ evidenceMarketAsOf }} · 适用 {{ evidenceForDate }}</span>
          <span v-else-if="detail?.snapshot">· 冻结 #{{ detail.snapshot.snapshot_id }} · 行情 {{ clockFull(detail.snapshot.as_of) }}
            · 抓取 {{ clockFull(detail.snapshot.captured_at) }}</span>
          <span v-else class="muted">· 本次未记录冻结数据</span>
        </div>
        <p v-if="isEvidence2" class="muted readonly-note" data-testid="readonly-2">
          2.0 只读报告（非正式、零副作用）：只展示已发布且完成分支的结论；不提供采纳入口，也不查询采纳额度。
        </p>
        <details v-if="isEvidence2 && runGaps.length" class="gap-banner" data-testid="run-gaps-2">
          <summary>本次运行有 {{ runGaps.length }} 项数据缺口（展开查看）</summary>
          <ul>
            <li v-for="(gap, idx) in runGaps" :key="idx">{{ gap.summary }}</li>
          </ul>
        </details>
        <details v-else-if="!isEvidence2 && parsedSnapshotGaps.length" class="gap-banner">
          <summary>
            本次快照有 {{ parsedSnapshotGaps.length }} 项数据缺口（不影响已成功分支查阅，展开查看）
          </summary>
          <ul>
            <li v-for="(gap, idx) in parsedSnapshotGaps" :key="idx">{{ gap.summary }}</li>
          </ul>
        </details>

        <!-- 旧协议：按原 run 号读取，明示没有冻结证据，不提供新契约写入 -->
        <section v-if="legacy" class="legacy" data-testid="legacy-run">
          <p class="muted">旧版结果（运行 #{{ legacy.run_id }}）：没有冻结快照与候选回执，只能查阅；如需采纳请用盘中新运行。</p>
          <article v-for="b in legacy.branches" :key="b.agent_id" class="branch-block">
            <h3>Agent #{{ b.agent_id }} · v{{ b.version_no }} · {{ statusLabels[b.status] ?? b.status }}</h3>
            <p v-if="b.error" class="bad">{{ b.error }}</p>
            <template v-if="b.output">
              <p v-if="b.output.sectors?.length" class="muted">板块：{{ b.output.sectors.map((sector) => sector.board_name || sector.board_code).join("、") }}</p>
              <ul class="list">
                <li v-for="pick in b.output.instruments || []" :key="pick.code">
                  <button type="button" class="link-code" @click="open(pick.code, pick.name, 'stock')">{{ instrumentName(pick.code, pick.name) }}</button>
                  <span class="muted"> · {{ pick.reason }}</span>
                </li>
              </ul>
              <p v-if="!b.output.instruments?.length" class="muted">空名单：{{ b.output.empty_reason || "当次未记录原因" }}</p>
            </template>
          </article>
        </section>

        <template v-else-if="detail">
          <div class="branches" role="group" aria-label="冻结分支">
            <button v-for="b in detail.branches || []" :key="b.branch_id" type="button" class="btn small branch-tab"
              :class="{ primary: b.branch_id === branchId }" :aria-pressed="b.branch_id === branchId"
              data-testid="branch-tab" @click="selectBranch(b.branch_id)">
              <span>{{ branchLabel(b) }}</span>
              <span v-if="b.status === 'success'" class="tab-count">{{ b.candidates?.length ?? 0 }} 只</span>
              <span v-else class="pill" :class="b.status === 'failed' ? 'bad' : 'warn'">{{ statusLabels[b.status] ?? b.status }}</span>
            </button>
          </div>
          <p v-if="(detail.branches?.length ?? 0) === 0" class="muted">本次运行没有冻结分支。</p>

          <section v-if="branch" class="branch-block" data-testid="branch-panel">
            <div class="card-head">
              <h3>{{ branchLabel(branch) }}</h3>
              <div class="branch-head-meta">
                <span class="muted">模型版本 v{{ branch.version_no }}</span>
                <span class="pill" :class="branch.status === 'failed' ? 'bad' : branch.status === 'success' ? 'ok' : 'warn'">
                  {{ statusLabels[branch.status] ?? branch.status }}
                </span>
              </div>
            </div>
            <div v-if="branchErrorInfo" class="branch-error-box" role="alert">
              <p class="bad">{{ branchErrorInfo.headline }}</p>
              <details v-if="branchErrorInfo.technical && branchErrorInfo.technical !== branchErrorInfo.headline" class="raw-err-fold">
                <summary>查看技术报错明细</summary>
                <code>{{ branchErrorInfo.technical }}</code>
              </details>
            </div>
            <div v-if="branch.boards?.length" class="boards">
              <p v-for="board in branch.boards" :key="board.board_code" class="inline-hint">
                <button type="button" class="link-code" @click="open(board.board_code, board.name, 'board')">{{ boardLabel(board.board_code) }}</button>
                <span class="muted"> · {{ namedText(board.reason) }}</span>
              </p>
            </div>
            <div v-if="branch.candidates?.length" class="table-wrap">
              <div class="table-scroll" role="region" aria-label="分支候选" tabindex="0">
                <table class="table sector-table">
                  <thead>
                    <tr>
                      <th class="col-stock">标的</th>
                      <th class="col-board">板块</th>
                      <th class="col-reason">入选理由</th>
                      <th class="col-inv">失效条件</th>
                      <th class="col-op">操作</th>
                    </tr>
                  </thead>
                  <tbody>
                    <tr v-for="candidate in branch.candidates" :key="`${candidate.board_code}:${candidate.instrument_code}`" data-testid="candidate-row">
                      <td class="col-stock">
                        <button type="button" class="link-code" @click="open(candidate.instrument_code, candidate.name, 'stock')">
                          {{ instrumentName(candidate.instrument_code, candidate.name) }}
                        </button>
                        <code class="muted code-sub">{{ candidate.instrument_code }}</code>
                      </td>
                      <td class="col-board">{{ boardLabel(candidate.board_code) }}</td>
                      <td class="col-reason">{{ namedText(candidate.reason ?? "") }}</td>
                      <td class="col-inv">{{ namedText(candidate.invalidation ?? "") || "未记录" }}</td>
                      <td class="col-op">
                        <span v-if="isEvidence2" class="muted">只读</span>
                        <button v-else type="button" class="btn small" data-testid="verify-open" @click="openVerify(branch, candidate)">核对</button>
                      </td>
                    </tr>
                  </tbody>
                </table>
              </div>
              <p class="mobile-scroll-hint muted">左右滑动表格可查看完整理由与操作 →</p>
            </div>
            <p v-else class="muted" data-testid="branch-empty">
              {{ branch.completed
                ? (branch.empty_reason ? `已显式完成，空名单：${branch.empty_reason}` : "已显式完成，本次没有候选标的")
                : (isEvidence2
                  ? "该分支未完成或未发布：只显示状态，不展示中间候选。"
                  : "该分支尚未产出有效结论，暂无可采纳候选。") }}
            </p>
            <p v-if="!branch.completed" class="muted">其他已完成分支仍可正常查看；只重试未完成分支不会影响已成功结果。</p>
          </section>

          <p v-if="detail.run.status === 'partial' || detail.run.status === 'failed'" class="muted retry-bar" data-testid="retry-bar">
            <span v-if="isEvidence2">有分支未完成：可续跑未完成分支，只回放原证据、不重新取数；已成功分支的回执不变。</span>
            <span v-else>有分支未完成：可只重试失败分支，成功分支的回执与快照保持不变。</span>
            <button type="button" class="btn small" data-testid="retry-failed" :disabled="!canWrite || retrying" @click="retryFailed">
              {{ isEvidence2 ? "续未完成分支" : "只重试失败分支" }}
            </button>
          </p>

          <!-- 核对与确认抽屉：右侧固定滑出，先看证据再写入；取消不写 -->
          <Teleport to="body">
            <div v-if="verify && !isEvidence2" class="verify-backdrop" @click.self="cancelVerify">
              <aside ref="verifyPanel" class="verify-drawer" role="dialog" aria-modal="true"
                aria-label="核对并确认采纳" tabindex="-1" data-testid="verify-panel">
                <div class="verify-head">
                  <div>
                    <h3>核对候选 · {{ instrumentName(verify.candidate.instrument_code, verify.candidate.name) }}</h3>
                    <p class="muted verify-sub">
                      <code>{{ verify.candidate.instrument_code }}</code> ·
                      {{ boardLabel(verify.candidate.board_code) }} ·
                      {{ branchLabel(verify.branch) }}
                    </p>
                  </div>
                  <button type="button" class="btn small" @click="cancelVerify">关闭</button>
                </div>
                <div class="verify-body">
                  <dl class="kv">
                    <div><dt>对象</dt><dd>{{ instrumentName(verify.candidate.instrument_code, verify.candidate.name) }} <code>{{ verify.candidate.instrument_code }}</code></dd></div>
                    <div><dt>板块</dt><dd>{{ boardLabel(verify.candidate.board_code) }} <code v-if="verify.candidate.board_code">{{ verify.candidate.board_code }}</code></dd></div>
                    <div><dt>来源</dt><dd>运行 #{{ runId }} · {{ branchLabel(verify.branch) }}（v{{ verify.branch.version_no }}）</dd></div>
                    <div><dt>行情时点</dt><dd>{{ verifyMarketAsOf }}</dd></div>
                    <div><dt>额度</dt><dd data-testid="verify-quota">{{ isLegacy ? "旧版结果不计入手动采纳额度" : `本次运行已采纳 ${quota?.used ?? 0}/${quota?.limit ?? 2} 只，剩余 ${quota?.remaining ?? "—"} 只` }}</dd></div>
                  </dl>
                  <div class="verify-block">
                    <h4>入选理由与风险</h4>
                    <p class="inline-hint"><strong>入选理由：</strong>{{ namedText(verify.candidate.reason ?? "") || "本次未记录" }}</p>
                    <p v-if="verify.candidate.counter_evidence?.length" class="inline-hint">
                      <strong>反证：</strong>{{ namedText(verify.candidate.counter_evidence.join("；")) }}
                    </p>
                    <p v-if="verify.candidate.invalidation" class="inline-hint"><strong>失效条件：</strong>{{ namedText(verify.candidate.invalidation) }}</p>
                    <ul v-if="verify.candidate.indicators?.length" class="list">
                      <li v-for="item in verify.candidate.indicators" :key="`${item.name}-${item.value}`">
                        {{ item.name }}：{{ item.value }}{{ item.unit ? ` ${item.unit}` : "" }}
                      </li>
                    </ul>
                  </div>
                  <div class="verify-block" data-testid="verify-basis">
                    <h4>采纳依据</h4>
                    <p class="muted">业务页面不展示冻结分段、内部引用或原始载荷；采纳依据以上方候选理由、指标与运行回执为准。</p>
                  </div>
                  <p v-if="adoptBlocker" class="bad" data-testid="adopt-blocker">{{ adoptBlocker }}</p>
                  <p v-if="adoptError" class="bad" role="alert" data-testid="adopt-error">{{ adoptError }}</p>
                  <div v-if="receipt" class="receipt" data-testid="adopt-receipt">
                    <strong>{{ receipt.created ? "已加入关注池" : "已在池中（返回原归属）" }}</strong>
                    <p class="muted">
                      标的 {{ receipt.instrument_code }} · 板块 {{ receipt.board_code ?? "未记录" }} · 来源运行 #{{ receipt.source_run_id }} ·
                      分支 {{ receipt.branch_id ?? "未记录" }} · 记录 #{{ receipt.entry_id }} ·
                      本次运行 {{ receipt.used }}/{{ receipt.limit }} 只
                    </p>
                    <p v-if="receipt.reason" class="muted">{{ receipt.reason }}</p>
                  </div>
                </div>
                <div class="verify-foot">
                  <button type="button" class="btn primary" data-testid="adopt-confirm" :disabled="Boolean(adoptBlocker) || adopting" @click="confirmAdopt">
                    {{ adopting ? "提交中…" : "确认加入关注池" }}
                  </button>
                  <button type="button" class="btn" data-testid="adopt-cancel" @click="cancelVerify">取消（不写入）</button>
                </div>
              </aside>
            </div>
          </Teleport>
        </template>
      </template>
      <p v-else-if="!loading && !error" class="muted">该日还没有板块分析记录，换一天或发起盘中分析。</p>
    </section>
  </div>
</template>

<style scoped>
@media(max-width:720px) {
  .kv div { display:block }
  .kv dd { display:block;margin-left:0 }
  .table-wrap:after { content:"";position:absolute;top:0;right:0;bottom:26px;width:22px;pointer-events:none;background:linear-gradient(to right,transparent,var(--hs-bg-canvas)) }
  .table-scroll table.table { min-width:680px }
  .mobile-scroll-hint { display:block }
}
.run-meta { display:flex;flex-wrap:wrap;gap:8px;align-items:baseline;margin:8px 0;font-size:13px }
/* 运行号入口：行内可点，直开全站执行详情抽屉（§4.6） */
.run-link {
  padding:0;border:0;background:none;font:inherit;font-weight:600;color:var(--hs-accent-text);
  cursor:pointer;border-radius:4px;text-decoration:underline;text-underline-offset:3px;
  text-decoration-color:var(--hs-accent-border);
}
.run-link:hover { text-decoration-color:currentColor }
.run-link:focus-visible { outline:2px solid var(--hs-accent);outline-offset:2px }
.gap-banner { margin:8px 0 10px;padding:9px 12px;border-radius:9px;background:var(--hs-accent-soft);border:1px solid var(--hs-accent-border);font-size:13px }
.gap-banner summary { cursor:pointer;color:var(--hs-status-warn);font-weight:500 }
.gap-banner ul { margin:8px 0 0;padding-left:18px;display:grid;gap:4px;color:var(--ink);font-size:12px }
.branches { display:flex;flex-wrap:wrap;gap:8px;margin:12px 0 }
.branch-tab { display:inline-flex;align-items:center;gap:6px }
.tab-count { font-size:11px;opacity:.85 }
.branch-block { border-top:1px solid var(--line);padding-top:12px;margin-top:10px }
.branch-block h3 { margin:0;font-size:16px }
.branch-head-meta { display:inline-flex;align-items:center;gap:8px;font-size:12px }
.branch-error-box { margin:8px 0 10px;padding:10px 12px;border-radius:9px;background:var(--hs-danger-soft);border:1px solid var(--hs-status-danger) }
.branch-error-box p { margin:0;font-size:13px }
.raw-err-fold { margin-top:6px;font-size:12px;color:var(--ink-2) }
.raw-err-fold summary { cursor:pointer }
.raw-err-fold code { display:block;margin-top:6px;word-break:break-word;font-size:11px }
.boards { margin:8px 0 10px;display:grid;gap:4px }
.table-wrap { position:relative }
.sector-table { width:100% }
.sector-table th,.sector-table td { vertical-align:top }
.sector-table th,.sector-table td { vertical-align:top }
.col-stock { width:138px;min-width:120px }
.col-board { width:108px;min-width:92px;white-space:nowrap }
.col-reason { min-width:240px }
.col-inv { min-width:180px }
.col-op { width:72px;white-space:nowrap;text-align:right }
.code-sub { display:block;font-size:11px;margin-top:2px }
.mobile-scroll-hint { display:none;margin:6px 0 0;font-size:12px }
.readonly-note { margin:6px 0 0;font-size:12px }
.retry-bar { display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;margin-top:12px;padding-top:10px;border-top:1px dashed var(--line);font-size:13px }
.verify-backdrop { position:fixed;inset:0;z-index:125;background:#1f1d1a5c;display:flex;justify-content:flex-end }
.verify-drawer { width:min(560px,100vw);height:100%;background:var(--panel);color:var(--ink);border-left:1px solid var(--line);display:flex;flex-direction:column;box-shadow:-8px 0 28px #1f1d1a29 }
.verify-drawer:focus { outline:none }
.verify-head { display:flex;justify-content:space-between;align-items:flex-start;gap:12px;padding:16px 18px;border-bottom:1px solid var(--line) }
.verify-head h3 { margin:0;font-size:16px }
.verify-sub { margin:4px 0 0;font-size:12px }
.verify-body { flex:1;overflow-y:auto;padding:14px 18px 20px }
.verify-foot { display:flex;gap:10px;align-items:center;flex-wrap:wrap;padding:12px 18px;border-top:1px solid var(--line);background:var(--panel) }
.verify-foot>.btn+.btn { margin-left:0 }
.verify-block { margin-top:14px;padding-top:12px;border-top:1px solid var(--line) }
.verify-block h4 { margin:0 0 8px;font-size:14px }
.kv { display:grid;gap:6px;margin:0;font-size:13px }
.kv dt { font-weight:600;color:var(--ink-2);display:inline }
.kv dd { display:inline;margin:0 0 0 6px }
.kv div { display:block }
.evidence-details { margin-top:8px }
.evidence-details summary { cursor:pointer;color:var(--ink-2);font-size:12px }
.evidence-tags { display:flex;flex-wrap:wrap;gap:6px;margin-top:6px }
.evidence-tag { padding:2px 8px;border-radius:999px;background:var(--hs-bg-inset);color:var(--ink-2);font-size:12px }
.parts-list { list-style:none;margin:0;padding:0;display:grid;gap:8px }
.verify-part-card { border:1px solid var(--line);border-radius:9px;padding:10px 12px;background:var(--hs-bg-surface) }
.verify-part-head { display:flex;justify-content:space-between;align-items:baseline;gap:8px;flex-wrap:wrap;font-size:13px }
.verify-part-head span { font-size:12px }
.verify-part-summary { margin:6px 0 0;font-size:13px;line-height:1.5 }
.part-fields { display:grid;grid-template-columns:repeat(auto-fill,minmax(128px,1fr));gap:6px 12px;margin:8px 0 0;padding:8px 10px;border-radius:7px;background:var(--bg);font-size:12px }
.part-fields div { display:flex;flex-direction:column;gap:1px }
.part-fields dt { color:var(--ink-2);font-size:11px }
.part-fields dd { margin:0;font-weight:600;color:var(--ink);font-variant-numeric:tabular-nums }
.raw-json-fold { margin-top:6px;font-size:12px;color:var(--ink-2) }
.raw-json-fold summary { cursor:pointer }
.part-body { max-height:200px;overflow:auto;font-size:12px;background:var(--bg);border:1px solid var(--line);padding:8px;border-radius:6px;margin:6px 0 0;white-space:pre-wrap;word-break:break-word }
.receipt { border-inline-start:3px solid var(--accent);padding:8px 10px;margin-top:10px;background:var(--hs-accent-soft);border-radius:0 8px 8px 0;font-size:13px }
.link-code { font:inherit;color:var(--accent);font-weight:600;cursor:pointer;background:none;border:0;padding:0;text-align:left }
.legacy .branch-block h3 { font-size:14px }
</style>
