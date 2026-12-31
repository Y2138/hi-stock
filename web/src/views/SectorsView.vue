<script setup lang="ts">
// 06 · 板块分析：日期与时点、运行、分支共用一套选中；
// 旧协议运行按原 run 号兼容读取，没有冻结就明示，不拿别的运行冒充。
import { computed, nextTick, onMounted, onUnmounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { today } from "@internationalized/date";
import { DialogRoot, DialogPortal, DialogOverlay, DialogContent, DialogTitle, DialogDescription, DialogClose } from "reka-ui";
import { getFormalRerun, startFormalRerun, type FormalRerun } from "../api/sector-actions";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import AnalysisTimePoints from "../components/AnalysisTimePoints.vue";
import SectorOverview from '../components/SectorOverview.vue';
import SectorBranchLanes from '../components/SectorBranchLanes.vue';
import SectorShortlist, {type SectorReview} from '../components/SectorShortlist.vue';
import {referencePrice, type Pick as SectorPick} from '../utils/sector-overview';
import { studyFor } from '../utils/market-report';
import RecomputedFacts from '../components/RecomputedFacts.vue';
import { apiClient } from "../api/client";
import { linkedDay } from "../utils/briefing";
import { instrumentName, namedText, resolveNames } from "../utils/instrument-names";
import { openMarketDrawer } from "../utils/market-drawer";
import { openTaskRunDrawer } from "../utils/task-run-drawer";
import {
  PHASE_LABELS,
  STATUS_LABELS,
  friendlyBranchError,
  intradayAge,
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
interface Candidate extends SectorPick {
  evidence_refs: string[]; submission_id: string; receipt_version_no: number;
}
interface SectorBoard { board_code: string; name: string | null; reason: string; evidence_refs: string[] }
interface BranchView {
  opinions?: import('../utils/sector-overview').SectorOpinion[];
  shortlist?: import('../utils/sector-overview').BranchShortlist | null;
  branch_id: string; agent_id: string; agent_name: string | null; version_no: number;
  status: string; error: string | null; completed: boolean; empty_reason: string | null;
  boards: SectorBoard[]; candidates: Candidate[];
}
interface RunDetail {
  review?:SectorReview|null;
  run: {
    run_id: string; status: string; target_date: string; session_phase: string | null;
    analysis_at: string; side_effect_policy: string; formal: boolean; trigger_kind: string;
    simulation?: boolean;
    started_at?: string | null; finished_at?: string | null;
    scope_key: string; gaps: string[]; log: string;
    /** 服务端协议标识：tool_evidence=2.0 按需证据；snapshot=旧冻结。 */
    data_mode?: string;
    /** 统一流水线协议；旧链运行没有这一列。 */
    pipeline_protocol?: string | null;
  };
  /** 2.0 报告的最小投影：行情截至（未绑定为 null）与适用日。 */
  market_as_of?: string | null;
  gaps?: string[];
  for_date?: string | null;
  snapshot: SnapshotSummary | null;
  result: null | { branches_json?: { branches?: Array<{ branch_id: string; status: string; error?: string }> }; gaps_json?: string[] };
  branches: BranchView[];
  candidates?: Candidate[];
}
interface LegacyRun {
  run_id: string; date: string; status: string;
  branches: Array<{
    agent_id: string; version_no: number; status: string; error: string | null;
    output?: {
      sectors: Array<{ board_code: string; board_name: string; reason: string; evidence: string[]; counter_evidence: string[]; invalidation: string }>;
      instruments: Array<{ code: string; name: string; sector_code: string; reason: string; evidence: string[]; invalidation: string; close: number | null }>;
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
const applicable=ref<RunDetail|null>(null);
const planError=ref('');
const planBusy=ref(false);
const original=ref<HTMLElement>();
const expandedRun=ref('');
const invalidScope=computed(()=>detail.value?.run.status==='failed' && detail.value?.run.log?.includes('SECTOR_FROZEN_SCOPE_INVALID') && !detail.value.market_as_of && !detail.value.branches?.length);
const legacy = ref<LegacyRun | null>(null);
const loading = ref(true);
const error = ref("");
const notice = ref("");
const followNote = ref("");
const canWrite = ref(false); // 能力未查明一律按禁写

/** 深链指定了运行号时，先按它定位；定位前不接受时点条上报的默认选择。 */
const lockedRun = ref<string | null>(null);
const retrying = ref(false);
const retryingBranch = ref("");
const canRetryBranch = computed(
  () =>
    canWrite.value &&
    isEvidence2.value &&
    !inProgress.value &&
    !invalidScope.value &&
    !simulation.value &&
    !loading.value &&
    ["success", "partial", "failed"].includes(detail.value?.run.status ?? ""),
);

const phaseLabels = PHASE_LABELS;
const statusLabels = STATUS_LABELS;
const ACTIVE = ["prechecking", "acquiring", "running", "committing"];
const inProgress = computed(() => ACTIVE.includes(detail.value?.run.status ?? ""));
const published = computed(() => ["success", "partial"].includes(detail.value?.run.status ?? ""));
const intraday = computed(() => detail.value?.run.session_phase === "intraday");
const now = ref(new Date());
const freshness = computed(() => intradayAge(detail.value?.market_as_of ?? detail.value?.snapshot?.as_of, now.value));
const branch = computed(() => detail.value?.branches.find((item) => item.branch_id === branchId.value) ?? null);
const parsedSnapshotGaps = computed(() => (detail.value?.snapshot?.gaps ?? []).map(parseGapItem));
const branchErrorInfo = computed(() => friendlyBranchError(branch.value?.error ?? null));
const verifyMarketAsOf = computed(() => {
  if (isEvidence2.value) return "未记录";
  const at = detail.value?.snapshot?.as_of ?? null;
  return at ? clockFull(at) : "未记录";
});
const isEvidence2 = computed(() => detail.value?.run.data_mode === "tool_evidence");
const isBranchShortlistMode = computed(() => !detail.value?.review && (detail.value?.branches ?? []).some((b) => b.completed && Boolean(b.shortlist)));
const simulation = computed(() => detail.value?.run.simulation === true);
/** 2.0 的缺项来自运行本身；旧协议仍看冻结快照。 */
const runGaps = computed(() => (detail.value?.gaps ?? detail.value?.run.gaps ?? []).map(parseGapItem));
const evidenceMarketAsOf = computed(() => {
  const at = detail.value?.market_as_of ?? null;
  return at ? clockFull(at) : "未记录（本次运行没有绑定行情锚点）";
});
const evidenceForDate = computed(() => detail.value?.for_date ?? "未记录");
function clockFull(iso: string): string {
  const at = new Date(iso);
  if (!Number.isFinite(at.getTime())) return iso;
  return new Intl.DateTimeFormat("sv-SE", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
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
const timePoints = ref<InstanceType<typeof AnalysisTimePoints> | null>(null);
const formal = ref<FormalRerun | null>(null);
const formalError = ref("");
const formalOpen = ref(false);
const rerunning = ref(false);
function ratioText(ratio: number, price: number, stop?: number) {
  const distance = stop && price > stop ? ` · 距止损 ${(price - stop).toFixed(2)} 元` : "";
  return `盈亏比 ${ratio.toFixed(2)}（未扣费）${distance}`;
}
async function loadFormal() {
  formal.value = null;
  formalError.value = "";
  if (date.value !== today("Asia/Shanghai").toString()) return;
  const seq = selectionSeq;
  const res = await getFormalRerun();
  if (seq !== selectionSeq) return;
  if (res.ok) formal.value = res.data;
  else formalError.value = res.message;
}
async function confirmFormal() {
  if (!formalOpen.value || !formal.value?.source_run_id || rerunning.value || !canWrite.value) return;
  const seq = selectionSeq;
  formalOpen.value = false;
  rerunning.value = true;
  const res = await startFormalRerun(formal.value.source_run_id);
  rerunning.value = false;
  if (!res.ok) { notice.value = res.message; void loadFormal(); return; }
  const id = String(res.data.run_id);
  if (seq === selectionSeq) {
    lockedRun.value = id;
    runId.value = id;
    await loadDetail(id, { writeUrl: true });
    if (runId.value === id) void timePoints.value?.reload();
  } else notice.value = `已受理正式补跑 #${id}，请在任务记录查看进度。`;
}
let followTimer: ReturnType<typeof setInterval> | null = null;
/** 跟随代次：每次开始/停止跟随都递增，用来让迟到的轮询回包失效。 */
let followSeq = 0;

function writeUrl() {
  return router.push({ query: { ...route.query, date: date.value, run: runId.value, ...(branchId.value ? { branch: branchId.value } : {}) } });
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
  let pending = false;
  followTimer = setInterval(async () => {
    if (pending) return;
    pending = true;
    try { await followTick(id, gen); } finally { pending = false; }
  }, 6000);
}
async function followTick(id: string, gen: number): Promise<void> {
  // 进入前先核对：原号 + 代次都对才是当前批次的轮询
  if (runId.value !== id || gen !== followSeq) return;
  const res = await apiClient.get<RunDetail>(`/api/workbench/analysis/sector/runs/${id}`);
  // 回包后必须再核一次：切换批次/日期或卸载后，旧回包不得清掉新批次的提示与定时器
  if (runId.value !== id || gen !== followSeq) return;
  if (!res.ok) {
    followNote.value = `运行 #${id} 进度更新失败：${res.message}，6 秒后重试`;
    return;
  }
  const { run, branches } = res.data;
  if (!ACTIVE.includes(run.status)) {
    void timePoints.value?.reload(true);
    await loadDetail(id, { writeUrl: true });
    return;
  }
  detail.value = res.data;
  if (!branch.value) branchId.value = branches.find(b => b.completed)?.branch_id ?? "";
  followNote.value = `跟随中（运行 #${id}）：${statusLabels[run.status] ?? run.status}，已完成 ${branches.filter(b => b.completed).length} 个分支，发布前仅供查阅。`;
}

async function loadDetail(id: string, options: { writeUrl?: boolean } = {}): Promise<void> {
  stopFollow();
  const seq = ++selectionSeq;
  formal.value = null; formalOpen.value = false; formalError.value = "";
  loading.value = true; error.value = ""; notice.value = "";
  const res = await apiClient.get<RunDetail>(`/api/workbench/analysis/sector/runs/${id}`);
  if (seq !== selectionSeq) return;
  loading.value = false;
  if (!res.ok) {
    detail.value = null; legacy.value = null;
    error.value = res.code === "NOT_FOUND" ? `未找到运行 ${id}（不属于板块域）。` : res.message;
    return;
  }
  detail.value = res.data;
  if(published.value && res.data.run.session_phase==='postclose' && !applicable.value) void loadPlan(date.value,seq);
  if (!ACTIVE.includes(res.data.run.status)) void loadFormal();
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
  if (seq !== selectionSeq || runId.value !== id) return;
  if (ACTIVE.includes(run.status)) startFollow(id); else stopFollow();
}

async function selectRun(id: string, meta: { user?: boolean } = {}): Promise<void> {
  if (meta.user === false && lockedRun.value && lockedRun.value !== id) return;
  if (meta.user !== false) lockedRun.value = null;
  runId.value = id;
  // 用户点击才写地址；载入默认/深链不写
  await loadDetail(id, { writeUrl: meta.user !== false });
}

async function selectBranch(id: string) {
  expandedRun.value=runId.value;
  branchId.value = id;
  await writeUrl();
  await nextTick();
  requestAnimationFrame(()=>{
    if(branchId.value!==id)return;
    original.value?.focus({preventScroll:true});
    original.value?.scrollIntoView({block:'start'});
  });
}

async function openPlan(id=''){
  const prior=applicable.value;
  if(prior){
    branchId.value=id;
    const day=prior.run.target_date;
    await router.push({query:{date:day,run:prior.run.run_id,branch:id||undefined}});
    await loadDate(day);
  }
}
async function goToSource(id:string){
  if(!detail.value)await openPlan(id);
  if(detail.value?.branches.some(b=>b.branch_id===id))await selectBranch(id);
}

// Keep the selected date and its actions intact. The previous session's plan
// is a separate read-only view, only when its recorded applicability matches.
async function loadPlan(day:string,seq:number){
  planBusy.value=true;planError.value='';
  const home=await apiClient.get<{sector_today?:{run_id:string;produced_date:string;for_date:string;formal:boolean};blocks:{sector_today:{state:string}}}>(`/api/workbench/home/briefing?date=${day}`);
  if(seq!==selectionSeq)return;
  const p=home.ok?home.data.sector_today:null;
  if(!home.ok||home.data.blocks.sector_today.state==='error') planError.value='适用计划读取失败';
  if(p?.run_id && p.formal && p.for_date===day && p.produced_date<day){
    const res=await apiClient.get<RunDetail>(`/api/workbench/analysis/sector/runs/${p.run_id}`);
    if(seq!==selectionSeq)return;
    if(!res.ok) planError.value='原计划读取失败';
    else if(res.data.run.run_id===p.run_id && res.data.run.target_date===p.produced_date && res.data.run.formal && res.data.for_date===day && ['success','partial'].includes(res.data.run.status)) applicable.value=res.data;
  }
  planBusy.value=false;
}

async function retryBranch(targetBranchId: string): Promise<void> {
  notice.value = "";
  if (retrying.value || retryingBranch.value) return;
  if (!runId.value || !canRetryBranch.value) {
    notice.value = !canWrite.value ? "只读实例：不能重跑本派" : "当前运行暂不支持按派重跑";
    return;
  }
  const id = runId.value;
  const seq = selectionSeq;
  retryingBranch.value = targetBranchId;
  const res = await apiClient.post<{ run_id: string; retried: boolean; attempt: number; branch_id?: string }>(
    `/api/workbench/analysis/sector/runs/${id}/retry`,
    { branch_id: targetBranchId },
  );
  retryingBranch.value = "";
  if (id !== runId.value || seq !== selectionSeq) {
    notice.value = res.ok
      ? `已按运行 #${id} 受理重跑 ${targetBranchId}（第 ${res.data.attempt} 次），当前已切换到其它批次`
      : `运行 #${id} 重跑 ${targetBranchId} 失败，未改动当前批次`;
    return;
  }
  if (!res.ok) {
    notice.value = res.code === "RUN_NOT_RETRYABLE" ? "当前运行暂不支持重跑本派（可能正在执行或协议不兼容）" : res.message;
    return;
  }
  const label = detail.value?.branches.find((b) => b.branch_id === targetBranchId)?.agent_name ?? targetBranchId;
  const accepted = `已受理重跑「${label}」（运行 #${res.data.run_id}，第 ${res.data.attempt} 次）：按原截止时点重新分析与计算，其他已完成派别保持不变`;
  notice.value = accepted;
  await loadDetail(id);
  if (id !== runId.value || seq !== selectionSeq) return;
  const nowState = detail.value?.run.status ?? "";
  notice.value = `${accepted}；当前${ACTIVE.includes(nowState) ? "仍在执行" : `已到终态：${statusLabels[nowState] ?? nowState}`}`;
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
  applicable.value=null;planError.value='';planBusy.value=false;
  formalOpen.value = false; formal.value = null; formalError.value = "";
  runId.value = ""; stopFollow();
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
  if (!target) { loading.value = false; void loadFormal(); await loadPlan(day,seq); return; }
  runId.value = target;
  await loadDetail(target);
}

async function readCapability(): Promise<void> {
  const res = await apiClient.get<{ can_write: boolean; write_reason: string | null }>("/api/workbench/instance");
  if (res.ok) {
    canWrite.value = res.data.can_write !== false;
  }
}

onMounted(async () => {
  await readCapability();
  const requested = linkedDay(route.query.date);
  if(route.query.branch&&typeof route.query.run==='string')expandedRun.value=route.query.run;
  if (typeof route.query.branch === "string") branchId.value = route.query.branch;
  await loadDate(requested || today('Asia/Shanghai').toString());
});
let clockTimer: ReturnType<typeof setInterval>;
onMounted(() => {
  clockTimer = setInterval(() => { now.value = new Date(); }, 10_000);
});
onUnmounted(() => {
  ++selectionSeq;
  clearInterval(clockTimer);
  stopFollow();
});
</script>

<template>
  <div class="page">
    <section class="card">
      <div class="card-head">
        <h1 class="page-title">机会发现</h1>
        <div class="head-actions">
          <UiDatePicker :model-value="date" aria-label="分析日期" @update:model-value="(day) => { lockedRun = null; void router.replace({ query: { date: day } }).then(() => loadDate(day, { ignoreRouteRun: true })); }" />
          <button class="btn" type="button" @click="loadDate(date)">刷新</button>
        </div>
      </div>
      <!-- 日期 + 时点是唯一一套选择：所选运行同时驱动正文、冻结与采纳 -->
      <AnalysisTimePoints ref="timePoints" domain="sector" :date="date" :selected="runId" :show-snapshot="false"
        @select="selectRun" @complete="selectRun" />
      <div v-if="formal?.source_run_id || formalError || rerunning" class="form-actions">
        <button type="button" class="btn" :disabled="!formal?.source_run_id || !canWrite || rerunning || loading || retrying"
          @click="formalOpen = true">{{ rerunning ? '正在提交…' : '正式补跑' }}</button>
        <span v-if="formalError" role="alert" class="bad">{{ formalError }}</span>
        <span v-else-if="formal" class="muted">{{ formal.source_run_id ? `定时任务 #${formal.source_run_id} 失败，可补跑发布正式结论` : formal.reason }}</span>
        <button v-if="formalError" type="button" class="btn small" @click="loadFormal">重新检查</button>
      </div>
      <DialogRoot v-model:open="formalOpen">
        <DialogPortal><DialogOverlay class="action-overlay" /><DialogContent class="action-panel">
          <DialogTitle>确认正式补跑</DialogTitle>
          <DialogDescription>重新执行 {{ date }} 盘后定时任务 #{{ formal?.source_run_id }}，发布正式结论。</DialogDescription>
          <div class="form-actions"><DialogClose class="btn">取消</DialogClose>
            <button type="button" class="btn primary" :disabled="!canWrite || !formal?.source_run_id || rerunning" @click="confirmFormal">确认正式补跑</button></div>
        </DialogContent></DialogPortal>
      </DialogRoot>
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
            <template v-if="simulation"> · 试跑 · 仅供查阅</template><template v-else-if="detail.run.formal && published"> · 正式</template><template v-else-if="published"> · 非正式</template></span>
          <template v-if="intraday && detail">
            <span>发起 {{ detail.run.started_at ? clockFull(detail.run.started_at) : '未记录' }}</span>
            <span>行情截至 {{ isEvidence2 ? evidenceMarketAsOf : verifyMarketAsOf }}</span>
            <span>{{ inProgress ? '尚未完成' : `完成 ${detail.run.finished_at ? clockFull(detail.run.finished_at) : '未记录'}` }}</span>
            <strong :class="{ 'stale-quote': freshness.warn }" data-testid="quote-age">{{ freshness.text }}</strong>
          </template>
          <span v-else-if="detail">· 分析时点 {{ clockFull(detail.run.analysis_at) }}</span>
          <span v-if="isEvidence2 && !intraday">行情 {{ evidenceMarketAsOf }}</span><span v-if="isEvidence2">适用 {{ evidenceForDate }}</span>
          <span v-else-if="!intraday && detail?.snapshot">· 行情截至 {{ clockFull(detail.snapshot.as_of) }}</span>
          <span v-else-if="!intraday" class="muted">· 行情截至时间未记录</span>
          <button v-if="!intraday && applicable && published" type="button" class="run-link prior-plan" @click="openPlan()">对照 {{date.slice(5)}} 适用计划 #{{applicable.run.run_id}} →</button>
        </div>
        <div v-if="invalidScope && detail" class="branch-error-box" role="alert">
          <strong>本次未生成板块结论</strong>
          <p>{{clockFull(detail.run.analysis_at).slice(0,10)>date?'资料截止时点超出所选交易日。':'板块摘要的版本、时点或内容校验未通过。'}}没有可供原号续跑的冻结资料。</p>
          <button class="btn small" @click="router.replace({query:{date}}).then(()=>loadDate(date,{ignoreRouteRun:true}))">查看当日默认批次</button>
        </div>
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
          <SectorBranchLanes
            v-if="isBranchShortlistMode"
            :branches="detail.branches"
            :run-id="runId"
            :applies="detail.for_date ?? ''"
            :produced="detail.run.target_date"
            :live="inProgress"
            :can-retry-branch="canRetryBranch"
            :retrying-branch="retryingBranch"
            @retry-branch="retryBranch"
          />
          <template v-else>
          <SectorShortlist v-if="detail.review" :key="'review'+runId" :review="detail.review" :branches="detail.branches" :applies="detail.for_date??''" :run="runId" />
          <SectorOverview v-if="detail.branches.some(b=>b.completed)" :key="runId" :branches="detail.branches" :run="runId" :applies="detail.for_date??''" :produced="detail.run.target_date" :live="inProgress" @source="goToSource" />
          <button v-if="detail.review && published" class="btn small" type="button" :aria-expanded="expandedRun===runId" @click="expandedRun=expandedRun===runId?'':runId">{{expandedRun===runId?'收起各派原文 ↑':'查看各派原文 ↓'}}</button>
          <div v-show="!detail.review || !published || expandedRun===runId">
          <div v-if="detail.branches.length" ref="original" class="original" tabindex="-1"><h2>各派研判</h2><span class="muted">选择派别查看原始理由与介入条件</span></div>
          <div class="branches" role="group" aria-label="研究派别">
            <button v-for="b in detail.branches || []" :key="b.branch_id" type="button" class="btn small branch-tab"
              :class="{ primary: b.branch_id === branchId }" :aria-pressed="b.branch_id === branchId"
              data-testid="branch-tab" @click="selectBranch(b.branch_id)">
              <span>{{ branchLabel(b) }}</span>
              <span v-if="b.status === 'success' && b.shortlist" class="tab-count num">精选 {{ (b.shortlist.items ?? []).filter(i => i.rank > 0).length }}/{{ b.candidates?.length ?? 0 }}</span>
              <span v-else-if="b.status === 'success'" class="tab-count">{{ b.candidates?.length ?? 0 }} 只</span>
              <span v-else class="pill" :class="b.status === 'failed' ? 'bad' : 'warn'">{{ statusLabels[b.status] ?? b.status }}</span>
            </button>
          </div>
          <p v-if="!invalidScope && (detail.branches?.length ?? 0) === 0" class="muted">{{ inProgress ? '等待首个分支完成，结论将自动显示。' : '本次运行没有分支结论。' }}</p>

          <section v-if="branch" class="branch-block" data-testid="branch-panel">
            <div class="card-head">
              <h3>{{ branchLabel(branch) }}</h3>
              <div class="branch-head-meta">
                <span class="muted">模型版本 v{{ branch.version_no }}</span>
                <span class="pill" :class="branch.status === 'failed' ? 'bad' : branch.status === 'success' ? 'ok' : 'warn'">
                  {{ statusLabels[branch.status] ?? branch.status }}
                </span>
                <button
                  v-if="canRetryBranch"
                  type="button"
                  class="btn small"
                  :disabled="Boolean(retrying || retryingBranch)"
                  :data-testid="`retry-branch-${branch.branch_id}`"
                  @click="retryBranch(branch.branch_id)"
                >
                  {{ retryingBranch === branch.branch_id ? "提交中…" : "重跑本派" }}
                </button>
              </div>
            </div>
            <div v-if="branchErrorInfo" class="branch-error-box" role="alert">
              <p class="bad">{{ branchErrorInfo.headline }}</p>
              <details v-if="branchErrorInfo.technical && branchErrorInfo.technical !== branchErrorInfo.headline" class="raw-err-fold">
                <summary>查看技术报错明细</summary>
                <code>{{ branchErrorInfo.technical }}</code>
              </details>
            </div>
            <details v-if="branch.boards?.length" class="boards" :key="branch.branch_id">
              <summary>{{branch.boards.map(b=>b.name||b.board_code).join(' · ')}}　查看板块理由</summary>
              <p v-for="board in branch.boards" :key="board.board_code" class="inline-hint">
                <button type="button" class="link-code" @click="open(board.board_code, board.name, 'board')">{{ boardLabel(board.board_code) }}</button>
                <span class="muted"> · {{ namedText(board.reason) }}</span>
              </p>
            </details>
            <details v-if="branch.completed && branch.opinions?.length" class="boards" :key="'opinions:'+runId+':'+branch.branch_id">
              <summary>未提名意见 · {{ branch.opinions.length }} 只</summary>
              <p v-for="opinion in branch.opinions" :key="opinion.code" class="inline-hint">
                <strong class="num">{{ opinion.code }}</strong> · {{ boardLabel(opinion.board_code) }} ·
                {{ opinion.decision === 'oppose' ? '反对当前介入' : '证据不足' }}：{{ namedText(opinion.reason) }}
              </p>
            </details>
            <p v-if="branch.completed && branch.shortlist" class="muted">
              本派自对比精选 {{ (branch.shortlist.items ?? []).filter(i => i.rank > 0).length }} 只（初选 {{ branch.candidates?.length ?? 0 }} 只）<template v-if="branch.shortlist.shortfall"> · {{ namedText(branch.shortlist.shortfall) }}</template>
            </p>
            <div v-if="branch.candidates?.length" class="table-wrap">
              <div class="table-scroll" role="region" aria-label="分支候选" tabindex="0">
                <table class="table sector-table">
                  <thead>
                    <tr>
                      <th class="col-stock">标的</th>
                      <th class="col-board">板块</th>
                      <th class="col-reason">介入条件与依据</th>
                      <th class="col-inv">失效条件</th>
                    </tr>
                  </thead>
                  <tbody>
                    <tr v-for="candidate in branch.candidates" :key="`${candidate.board_code}:${candidate.instrument_code}`" data-testid="candidate-row">
                      <td class="col-stock">
                        <span v-if="candidate.shortlist_rank && candidate.shortlist_rank > 0" class="pill ok num">精选 #{{ candidate.shortlist_rank }}</span>
                        <span v-else-if="candidate.shortlist_rank === 0" class="pill">初选未入选</span>
                        <button type="button" class="link-code" @click="open(candidate.instrument_code, candidate.name, 'stock')">
                          {{ instrumentName(candidate.instrument_code, candidate.name) }}
                        </button>
                        <code class="muted code-sub">{{ candidate.instrument_code }}</code>
                        <small v-if="referencePrice(candidate)" class="num">原价 {{referencePrice(candidate)}} 元</small>
                      </td>
                      <td class="col-board" data-label="板块">{{ boardLabel(candidate.board_code) }}</td>
                      <td class="col-reason" data-label="介入条件"><strong>{{namedText(candidate.shortlist_item?.condition || candidate.entry?.condition || '未记录介入条件')}}</strong>
                        <p v-if="candidate.shortlist_item?.reason" class="inline-hint">{{ namedText(candidate.shortlist_item.reason) }}</p>
                        <details :key="runId+branch.branch_id+candidate.instrument_code" class="logic"><summary>初选理由、反证和指标</summary>
                          <p>{{namedText(candidate.reason||'未记录理由')}}</p>
                          <RecomputedFacts :label="branch.agent_name || candidate.instrument_code" :items="candidate.recomputed" :impact="candidate.case_impact"
                            :study="studyFor(candidate.study, candidate.instrument_code, '个股前复权日线')" />
                          <p v-for="r in candidate.counter_evidence" :key="r">本派反证 · {{namedText(r)}}</p>
                          <p v-if="!candidate.counter_evidence?.length" class="muted">本派未记录反证，不代表没有风险。</p>
                          <div v-for="(m,i) in candidate.indicators" :key="i" class="num">{{m.name}} · {{m.value??'—'}} {{m.unit}}</div>
                        </details>
                        <small v-if="candidate.entry?.target_evidence && candidate.entry.target_price" class="quote-check">
                          原分析 · 前复权强压力 {{ candidate.entry.target_price.toFixed(2) }} 元 · {{ candidate.entry.target_evidence }}
                          <template v-if="candidate.entry.stop_price && candidate.entry.risk_reward != null"> · 止损 {{ candidate.entry.stop_price.toFixed(2) }} 元 · 原{{ ratioText(candidate.entry.risk_reward, Number(candidate.indicators.find(i => i.name === '最新价')?.value), candidate.entry.stop_price) }}</template>
                          <template v-else> · 缺有效止损，不计算盈亏比</template>
                        </small>
                      </td>
                      <td class="col-inv" data-label="失效条件">{{ namedText(candidate.shortlist_item?.risk || candidate.entry?.invalidation || candidate.invalidation || '未记录') }}<p v-if="!candidate.shortlist_item?.risk && candidate.entry?.invalidation && candidate.invalidation && candidate.entry.invalidation!==candidate.invalidation">{{namedText(candidate.invalidation)}}</p></td>
                    </tr>
                  </tbody>
                </table>
              </div>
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

          </div>
          </template>
          <p v-if="!invalidScope && (detail.run.status === 'partial' || detail.run.status === 'failed')" class="muted retry-bar" data-testid="retry-bar">
            <span v-if="detail.review?.status==='failed'">仅使用原候选重试主 Agent 复核，已完成派别不重跑。</span>
            <span v-else-if="isEvidence2">可续跑未完成分支，只回放原证据、不重新取数；已成功分支的回执不变。</span>
            <span v-else>有分支未完成：可只重试失败分支，成功分支的回执与快照保持不变。</span>
            <button type="button" class="btn small" data-testid="retry-failed" :disabled="!canWrite || retrying" @click="retryFailed">
              {{ detail.review?.status==='failed'?'重试精选':isEvidence2 ? "续未完成分支" : "只重试失败分支" }}
            </button>
          </p>
        </template>
      </template>
      <template v-else-if="!loading && !error">
        <p v-if="planBusy" role="status">正在核对适用本日的正式计划…</p>
        <p v-else-if="planError" role="alert">{{planError}} <button class="btn small" @click="loadDate(date)">重试</button></p>
        <template v-else-if="applicable">
          <SectorShortlist v-if="applicable.review" :review="applicable.review" :branches="applicable.branches" :applies="date" :run="applicable.run.run_id" />
          <SectorOverview v-else :branches="applicable.branches" :run="applicable.run.run_id" :produced="applicable.run.target_date" :applies="date" readonly-plan @source="goToSource" />
          <button class="btn" @click="goToSource(applicable.branches.find(b=>b.completed)?.branch_id??'')">查看原批次 #{{applicable.run.run_id}} 的全部派别 →</button>
          <details v-if="applicable.gaps?.length" class="gap-banner"><summary>原计划数据缺项 · {{applicable.gaps.length}} 项</summary><p v-for="g in applicable.gaps" :key="g">{{parseGapItem(g).summary}}</p></details>
        </template>
        <p v-else class="muted">该日暂无适用的正式计划，可选择其他交易日查看。</p>
      </template>
    </section>
  </div>
</template>

<style scoped>
@media(max-width:720px) {
  .kv div { display:block }
  .kv dd { display:block;margin-left:0 }
  .table-scroll table.sector-table, .sector-table tbody, .sector-table tr { display:block;min-width:0 }
  .sector-table thead { display:none }
  .sector-table tr { padding:10px 0;border-top:1px solid var(--hs-border-subtle) }
  .sector-table.table td { display:block;width:auto;min-width:0;padding:4px 0;white-space:normal;border:0;text-align:left;overflow-wrap:anywhere }
  .sector-table td[data-label]::before { content:attr(data-label) ' · ';color:var(--hs-text-secondary) }
  .sector-table .btn,.pool-actions .btn { min-height:44px }
  .branch-block .card-head { flex-wrap:wrap }
}
.run-meta { display:flex;flex-wrap:wrap;gap:8px;align-items:baseline;margin:8px 0;font-size:13px;font-variant-numeric:tabular-nums }
.quote-check { display:block;white-space:normal;overflow-wrap:anywhere;margin-top:6px;padding:6px 8px;border-left:2px solid var(--hs-accent);background:var(--hs-accent-soft);color:var(--hs-text-primary);font-size:12px;font-variant-numeric:tabular-nums }
.stale-quote { color:var(--hs-status-warn);font-variant-numeric:tabular-nums }
.pool-actions { display:flex;flex-wrap:wrap;align-items:center;gap:8px }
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
.original{scroll-margin-top:68px;display:flex;align-items:baseline;gap:8px;flex-wrap:wrap;font-size:13px}.original h2{font-size:17px;margin:0}.boards,.logic{font-size:13px;line-height:1.65;overflow-wrap:anywhere}.boards{margin:8px 0;padding:8px 10px;background:var(--hs-bg-inset);border-radius:var(--hs-radius-inset)}.boards summary,.logic summary{color:var(--hs-accent-text);cursor:pointer}.logic{margin-top:6px}.sector-table .col-reason,.sector-table .col-inv{white-space:normal;overflow-wrap:anywhere;line-height:1.65}.sector-table .col-inv{color:var(--hs-text-secondary)}.gap-banner{background:transparent;border:0;padding:0}.sector-table .col-stock small{display:block;margin-top:6px}
.table-wrap { position:relative }
.sector-table { width:100% }
.sector-table th,.sector-table td { vertical-align:top }
.sector-table th,.sector-table td { vertical-align:top }
.col-stock { width:138px;min-width:120px }
.col-board { width:108px;min-width:92px;white-space:nowrap }
.col-reason { min-width:240px }
.col-inv { min-width:180px }
.col-op { min-width:108px;max-width:180px;overflow-wrap:anywhere;text-align:right }
.code-sub { display:block;font-size:11px;margin-top:2px }
.pool-actions { margin:10px 0;font-size:13px }
.action-overlay { position:fixed;inset:0;z-index:126;background:var(--hs-scrim) }
.action-panel { position:fixed;z-index:127;top:50%;left:50%;transform:translate(-50%,-50%);width:min(460px,calc(100% - 24px));max-height:88dvh;overflow:auto;padding:18px;border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-panel);background:var(--hs-bg-popover);color:var(--hs-text-primary);font-size:14px;overflow-wrap:anywhere }
.action-panel h2 { margin:0;font-size:17px }
.action-panel .form-actions { margin-top:14px;justify-content:flex-end }
.choice { display:flex;align-items:center;gap:10px;padding:10px 0;min-height:44px;border-top:1px solid var(--hs-border-subtle) }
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
