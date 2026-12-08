<script setup lang="ts">
// 统一分析入口的时点条：当日按时间点的触发、状态、深链、冻结快照与板块候选采纳。
// 只读接口 + 显式触发/采纳；盘中未出结果时不给可用采纳按钮。
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { apiClient } from "../api/client";
import UiCheckbox from "./forms/UiCheckbox.vue";
import {
  PHASE_LABELS,
  STATUS_LABELS,
  dataSourceLabel,
  parseGapItem,
  partLabel,
  shanghaiClock,
  type AnalysisTimeline,
  type AnalysisTimePoint,
} from "../utils/analysis-format";
import { isTerminalFailure } from "../utils/market-report";

interface SnapshotPart { part_key: string; data_source: string; as_of: string; fetched_at: string | null; row_count: number }
interface SnapshotSummary {
  snapshot_id: number; as_of: string; captured_at: string; session_phase: string;
  complete: boolean; digest: string; gaps: string[]; parts: SnapshotPart[];
}
interface RunDetail {
  run: {
    run_id: string; status: string; session_phase: string | null; analysis_at: string;
    /** 新旧按服务端协议识别：tool_evidence=2.0 按需证据，不再用有没有快照猜。 */
    data_mode?: string;
  };
  snapshot: SnapshotSummary | null;
  result: null | { gaps_json?: string[] };
}

const props = withDefaults(defineProps<{
  domain: "market" | "sector";
  date: string;
  selected?: string;
  timeline?: AnalysisTimeline | null;
  /** 大盘 2.0 页面没有快照入口；默认 true 保持板块等既有调用方不变。 */
  showSnapshot?: boolean;
}>(), { showSnapshot: true });
const route = useRoute();
/** 只接受最后一次请求的结果，避免过旧响应覆盖当前时点。 */
let requestSeq = 0;
const emit = defineEmits<{
  (event: "select", runId: string, meta: { user: boolean }): void;
  (event: "complete", runId: string): void;
}>();

const items = ref<AnalysisTimePoint[]>([]);
const loading = ref(false);
const error = ref("");
const notice = ref("");
const detail = ref<RunDetail | null>(null);
const openSnapshot = ref(false);
const openPart = ref<string | null>(null);
const partPayload = ref<{ part_key: string; payload: unknown } | null>(null);
const partError = ref("");

const phaseLabels = PHASE_LABELS;
const statusLabels = STATUS_LABELS;
const listRef = ref<HTMLElement | null>(null);
const snapshotBtnRef = ref<HTMLButtonElement | null>(null);
const drawerRef = ref<HTMLElement | null>(null);
const clockTick = ref(Date.now());
let clockTimer: ReturnType<typeof setInterval> | null = null;

const nowClock = computed(() => shanghaiClock(new Date(clockTick.value)));
const isTodaySelected = computed(() => !props.date || props.date === nowClock.value.date);
const isFutureSelected = computed(() => Boolean(props.date) && props.date > nowClock.value.date);
const isIntradayWindow = computed(() =>
  isTodaySelected.value
  && nowClock.value.isWeekday
  && nowClock.value.minutes >= 9 * 60 + 30
  && nowClock.value.minutes <= 15 * 60,
);
const canPostcloseRerun = computed(() => {
  if (isFutureSelected.value) return false;
  if (isTodaySelected.value && nowClock.value.minutes < 15 * 60) return false;
  return true;
});
const intradayDisabledReason = computed(() => {
  if (!canWrite.value) return writeReason.value || "当前实例为只读，不能触发分析";
  if (!isTodaySelected.value) return "仅当日交易时段可发起盘中实时分析";
  if (!nowClock.value.isWeekday) return "非交易日不能发起盘中实时分析";
  if (!isIntradayWindow.value) return "当前不在交易时段（09:30–15:00），请改用盘后补跑";
  return "";
});
const postcloseDisabledReason = computed(() => {
  if (!canWrite.value) return writeReason.value || "当前实例为只读，不能触发分析";
  if (isFutureSelected.value) return "所选日期尚未到达，不能发起补跑";
  if (isTodaySelected.value && nowClock.value.minutes < 15 * 60) return "当日 15:00 收盘后可发起盘后补跑";
  return "";
});
const activeRunId = computed(() => props.selected || detail.value?.run.run_id || "");
/** 2.0 工具证据运行：没有快照入口，也不请求快照分段。 */
const isEvidenceMode = computed(() => detail.value?.run.data_mode === "tool_evidence");
const snapshotAvailable = computed(() => Boolean(
  props.showSnapshot && !isEvidenceMode.value && detail.value?.snapshot,
));
const taskRunRoute = computed(() => {
  if (!activeRunId.value) return null;
  const point = items.value.find((item) => item.run_id === activeRunId.value);
  const code = point?.job_code ?? (props.domain === "market" ? "market_postclose_expectation" : "workbench_sector_analysis");
  return { path: "/tasks", query: { code, run: point?.task_run_id ?? activeRunId.value } };
});
const parsedSnapshotGaps = computed(() => (detail.value?.snapshot?.gaps ?? []).map(parseGapItem));

function scrollActivePointIntoView(): void {
  void nextTick(() => {
    const active = listRef.value?.querySelector<HTMLElement>(".point.active");
    active?.scrollIntoView({ inline: "nearest", block: "nearest" });
  });
}

function pillClass(status: string): string {
  if (status === "success") return "ok";
  if (status === "failed") return "bad";
  if (status === "partial" || status === "queued" || status === "acquiring" || status === "running" || status === "committing") {
    return "warn";
  }
  return "";
}

function toggleSnapshotDrawer(open: boolean): void {
  openSnapshot.value = open;
  if (open) {
    void nextTick(() => drawerRef.value?.focus());
  } else {
    openPart.value = null;
    partPayload.value = null;
    void nextTick(() => snapshotBtnRef.value?.focus());
  }
}

/** 冻结时点必须可核到北京时间，不能直接显示 UTC 的 Z 串。 */
function clockFull(iso: string): string {
  const at = new Date(iso);
  if (!Number.isFinite(at.getTime())) return iso;
  return new Intl.DateTimeFormat("sv-SE", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(at);
}
function clockOf(iso: string): string {
  const date = new Date(iso);
  return new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(date);
}
const label = (point: AnalysisTimePoint): string =>
  `${clockOf(point.analysis_at)} · ${phaseLabels[point.session_phase ?? ""] ?? "分析"}${point.formal ? " · 正式" : ""}`;

async function load(): Promise<void> {
  if (props.domain === "market") return;
  if (!props.date) return;
  const token = ++requestSeq;
  loading.value = true;
  error.value = "";
  const result = await apiClient.get<AnalysisTimeline>(
    `/api/workbench/analysis/${props.domain}/timeline?date=${encodeURIComponent(props.date)}`,
  );
  if (token !== requestSeq) return;
  if (!result.ok) {
    error.value = result.code === "DB_UNAVAILABLE" ? "数据库不可用，稍后刷新" : result.message;
    items.value = [];
    loading.value = false;
    return;
  }
  items.value = result.data.items;
  // 地址里指定的 run 优先：刷新后必须保持同一条，不被默认时点顶掉
  const fromRoute = typeof route.query.run === "string" ? route.query.run : undefined;
  const wanted = [props.selected, fromRoute].find((id) => id && items.value.some((item) => item.run_id === id));
  const target = wanted ?? (result.data.default_run_id ?? items.value.at(-1)?.run_id ?? null);
  loading.value = false;
  // 载入时只把默认/地址里的运行告诉父页，不当作"用户点击"，也不改写地址
  if (target) await select(target, { syncRoute: false, user: false });
}

async function select(runId: string, options: { syncRoute?: boolean; user?: boolean } = {}): Promise<void> {
  const token = ++requestSeq;
  emit("select", runId, { user: options.user !== false });
  if (props.domain === "market") return;
  // 地址由父页统一维护（单一选择源）：这里只上报选中的运行，不改路由
  openPart.value = null;
  const result = await apiClient.get<RunDetail>(`/api/workbench/analysis/${props.domain}/runs/${runId}`);
  if (token !== requestSeq) return;
  detail.value = result.ok ? result.data : null;
}

/** 跟随中的在途运行：每 6 秒按真实 HTTP 刷新一次，直到终态或被用户换走。 */
/** 强刷开关：原型默认关，只有用户显式勾选才穿透盘中短缓存。 */
const forceRefresh = ref(false);
const followRun = ref<string | null>(null);
/** 实例写入能力：只读时入口禁用并给出原因，但仍可查看报告与冻结。 */
const canWrite = ref(true);
const writeReason = ref("");
const followNote = ref("");
let followTimer: ReturnType<typeof setInterval> | null = null;

function stopFollow(reason = ""): void {
  if (followTimer) { clearInterval(followTimer); followTimer = null; }
  followRun.value = null;
  followNote.value = reason;
}

async function followTick(runId: string): Promise<void> {
  // 用户已经改看别的运行时放弃跟随，绝不把选择抢回来
  if (props.selected && props.selected !== runId) { stopFollow(""); return; }
  const tl = await apiClient.get<AnalysisTimeline>(`/api/workbench/analysis/${props.domain}/timeline?date=${encodeURIComponent(props.date ?? "")}`);
  if (followRun.value !== runId) return;
  if (tl.ok) {
    items.value = tl.data.items;
    const mine = tl.data.items.find((item) => item.run_id === runId);
    if (mine && ["success", "partial", "failed", "missed", "cancelled"].includes(mine.status)) {
      const stillMine = !props.selected || props.selected === runId;
      stopFollow("");
      // 仍在看本次：按这条运行显示报告；否则保持用户当前选择
      // 跟随到终态且用户没换走：切到这条运行的报告，地址也落到同一个号
      if (stillMine) {
        if (props.domain === "market") emit("complete", runId);
        else emit("select", runId, { user: true });
      }
      return;
    }
  }
  const detailRes = await apiClient.get<RunDetail>(`/api/workbench/analysis/${props.domain}/runs/${runId}`);
  if (followRun.value !== runId) return;
  if (detailRes.ok) {
    const status = detailRes.data.run.status;
    if (props.domain === "market" && (isTerminalFailure(status) || ["success", "partial"].includes(status))) {
      const fallback = tl.ok ? tl.data.default_run_id : props.timeline?.default_run_id;
      stopFollow(`运行 #${runId} 未发布结论，可在任务执行记录中查看。`);
      emit("select", fallback ?? "", { user: false });
      return;
    }
    detail.value = detailRes.data;
    followNote.value = `跟随中（运行 #${runId}）：${detailRes.data.run.status === "running" ? "执行中" : detailRes.data.run.status}`;
  }
}

function moveSelection(step: number): void {
  const list = items.value;
  if (list.length === 0) return;
  const current = list.findIndex((item) => item.run_id === (props.selected ?? ""));
  const next = current < 0 ? 0 : (current + step + list.length) % list.length;
  const target = list[next];
  if (target) { emit("select", target.run_id, { user: true }); }
}

function onBarKey(event: KeyboardEvent): void {
  if (event.key === "ArrowRight" || event.key === "ArrowDown") { event.preventDefault(); moveSelection(1); return; }
  if (event.key === "ArrowLeft" || event.key === "ArrowUp") { event.preventDefault(); moveSelection(-1); }
}

function startFollow(runId: string): void {
  stopFollow();
  followRun.value = runId;
  followNote.value = `已受理（运行 #${runId}），每 6 秒刷新一次进度`;
  followTimer = setInterval(() => { void followTick(runId); }, 6000);
}

async function trigger(mode: "intraday" | "postclose_rerun"): Promise<void> {
  notice.value = "";
  const result = await apiClient.post<{ run_id: string; analysis_at: string; session_phase: string }>(
    `/api/workbench/analysis/${props.domain}/trigger`,
    // 只有勾选强刷才带 true；没勾就走共享短缓存，不额外外采
    { mode, target_date: props.date, force_refresh: mode === "intraday" && forceRefresh.value === true },
  );
  if (!result.ok) {
    const active = result.extra?.active_run_id;
    if (result.code === "RUN_IN_PROGRESS") {
      notice.value = typeof active === "string" || typeof active === "number"
        ? `同范围已有在途运行（#${String(active)}），先跟随这条`
        : "同任务同范围已有在途运行，先看那条";
      // 回到同一条在途 run：直接跟随，不再新建
      if (typeof active === "string" || typeof active === "number") {
        await select(String(active), { user: false });
        startFollow(String(active));
      }
      return;
    }
    notice.value = result.code === "DOMAIN_NOT_READY" ? "这个域还没接入统一入口"
      : result.code === "PHASE_NOT_SUPPORTED" ? "该时段暂不支持"
      : result.message;
    return;
  }
  notice.value = `已受理（运行 #${result.data.run_id}），时点以冻结为准`;
  await select(result.data.run_id, { user: false });
  startFollow(result.data.run_id);
  // 不再 load()：重新拉目录会把选中退回默认时点，导致完成时判定"用户已换走"而不切换
}

async function readInstanceCapability(): Promise<void> {
  const res = await apiClient.get<{ can_write: boolean; write_reason: string | null; mode: string }>("/api/workbench/instance");
  if (res.ok) {
    canWrite.value = res.data.can_write !== false;
    writeReason.value = res.data.write_reason ?? (canWrite.value ? "" : "该实例为只读，不能触发分析");
  }
}

async function loadPart(partKey: string): Promise<void> {
  if (!props.showSnapshot) return; // 调用方 opt-out 时永不构造快照请求
  if (!snapshotAvailable.value) return;
  const snapshotId = detail.value?.snapshot?.snapshot_id;
  if (!snapshotId) return;
  if (openPart.value === partKey) { openPart.value = null; partPayload.value = null; return; }
  openPart.value = partKey;
  partError.value = "";
  const result = await apiClient.get<{ part_key: string; payload: unknown }>(
    `/api/workbench/analysis/snapshots/${snapshotId}?part=${encodeURIComponent(partKey)}`,
  );
  if (result.ok) partPayload.value = result.data;
  else { partPayload.value = null; partError.value = result.message; }
}

function onGlobalKeydown(event: KeyboardEvent): void {
  if (event.key !== "Escape") return;
  if (openPart.value) { openPart.value = null; return; }
  if (openSnapshot.value) {
    event.preventDefault();
    toggleSnapshotDrawer(false);
  }
}

onMounted(() => {
  window.addEventListener("keydown", onGlobalKeydown);
  clockTimer = setInterval(() => { clockTick.value = Date.now(); }, 30000);
});

onUnmounted(() => {
  stopFollow();
  window.removeEventListener("keydown", onGlobalKeydown);
  if (clockTimer) { clearInterval(clockTimer); clockTimer = null; }
});

watch(() => [props.selected, detail.value?.run.run_id, items.value.length], scrollActivePointIntoView);
watch(() => [props.domain, props.date], () => { stopFollow(); void load(); }, { immediate: true });
watch(() => props.timeline, (timeline) => {
  if (props.domain === "market") items.value = timeline?.items ?? [];
}, { immediate: true });
void readInstanceCapability();
defineExpose({ reload: load, current: () => detail.value });
</script>

<template>
  <section class="analysis-points">
    <div class="points-head">
      <strong>分析时点</strong>
      <span v-if="loading" class="muted">读取中…</span>
      <span v-else-if="error" class="bad">{{ error }}</span>
      <span v-else class="muted">{{ items.length }} 个时点</span>
      <router-link v-if="taskRunRoute" :to="taskRunRoute" class="task-link">
        查看任务运行 #{{ taskRunRoute.query.run }}
      </router-link>
    </div>
    <div v-if="items.length" class="points-list-wrap">
      <ol ref="listRef" class="points-list" data-testid="time-points" tabindex="0" @keydown="onBarKey">
        <li v-for="point in items" :key="point.run_id">
          <button type="button" class="point num" :class="{ active: activeRunId === point.run_id }" :aria-pressed="activeRunId === point.run_id"
            @click="select(point.run_id)">
            {{ label(point) }}
            <span class="pill" :class="pillClass(point.status)">
              {{ statusLabels[point.status] ?? point.status }}
            </span>
            <span v-if="point.awaiting_data" class="muted">待取数</span>
          </button>
        </li>
      </ol>
    </div>
    <p v-else-if="!loading" class="muted">该日还没有分析时点。</p>

    <div class="points-actions">
      <button type="button" class="btn" :class="{ primary: isIntradayWindow }"
              :disabled="!canWrite || !isIntradayWindow" :title="intradayDisabledReason"
              :aria-disabled="!canWrite || !isIntradayWindow" data-testid="trigger-intraday"
              @click="trigger('intraday')">盘中实时分析</button>
      <button type="button" class="btn" :class="{ primary: !isIntradayWindow }"
              :disabled="!canWrite || !canPostcloseRerun" :title="postcloseDisabledReason"
              :aria-disabled="!canWrite || !canPostcloseRerun"
              @click="trigger('postclose_rerun')">当日盘后补跑</button>
      <button v-if="snapshotAvailable" ref="snapshotBtnRef" type="button" class="btn ghost"
              :aria-expanded="openSnapshot" @click="toggleSnapshotDrawer(!openSnapshot)">
        查看冻结数据（{{ detail?.snapshot?.parts.length ?? 0 }} 段）
      </button>
      <label class="muted force-toggle" :class="{ muted: !isIntradayWindow }"
             :title="isIntradayWindow ? '跳过盘中短缓存，重新拉取最新行情' : '仅盘中实时分析生效'">
        <UiCheckbox v-model="forceRefresh" :disabled="!canWrite || !isIntradayWindow" data-testid="force-refresh" />
        强制刷新行情
      </label>
    </div>
    <p v-if="!isIntradayWindow && canWrite && isTodaySelected" class="muted phase-hint">
      当前已收盘（仅交易日 09:30–15:00 支持盘中实时分析），如需重算请使用「当日盘后补跑」。
    </p>
    <p v-if="notice" class="muted" role="status">{{ notice }}</p>
    <p v-if="followNote" class="muted" role="status" data-testid="follow-note">{{ followNote }}</p>
    <p v-if="!canWrite" class="muted" role="status" data-testid="readonly-reason">只读实例：{{ writeReason }}</p>

    <Teleport to="body">
      <div v-if="snapshotAvailable && openSnapshot && detail?.snapshot" class="drawer-backdrop" @click.self="toggleSnapshotDrawer(false)">
        <aside ref="drawerRef" class="snapshot-drawer" role="dialog" aria-modal="true"
               aria-label="冻结数据快照" tabindex="-1">
          <div class="drawer-head">
            <div>
              <h3>冻结数据快照 #{{ detail.snapshot.snapshot_id }}</h3>
              <p class="muted drawer-sub">
                {{ phaseLabels[detail.snapshot.session_phase] ?? detail.snapshot.session_phase }} ·
                行情截至 {{ clockFull(detail.snapshot.as_of) }} ·
                冻结于 {{ clockFull(detail.snapshot.captured_at) }}
              </p>
            </div>
            <button type="button" class="btn small" @click="toggleSnapshotDrawer(false)">关闭</button>
          </div>
          <div class="drawer-body">
            <div class="drawer-meta">
              <span class="pill" :class="detail.snapshot.complete ? 'ok' : 'warn'">
                {{ detail.snapshot.complete ? "数据完整" : `有 ${parsedSnapshotGaps.length || 1} 项缺口` }}
              </span>
              <span class="muted">共 {{ detail.snapshot.parts.length }} 个数据分段</span>
            </div>
            <details v-if="parsedSnapshotGaps.length" class="gap-box">
              <summary>查看 {{ parsedSnapshotGaps.length }} 项快照缺口</summary>
              <ul>
                <li v-for="(gap, idx) in parsedSnapshotGaps" :key="idx">{{ gap.summary }}</li>
              </ul>
            </details>
            <ul class="part-list">
              <li v-for="part in detail.snapshot.parts" :key="part.part_key" class="part-item">
                <div class="part-row">
                  <div>
                    <strong>{{ partLabel(part.part_key) }}</strong>
                    <span class="muted part-sub">
                      {{ dataSourceLabel(part.data_source) }} · {{ part.row_count }} 行
                    </span>
                    <div class="muted part-times">
                      行情 {{ clockOf(part.as_of) }} · 抓取 {{ part.fetched_at ? clockOf(part.fetched_at) : "本地已有" }}
                    </div>
                  </div>
                  <button type="button" class="btn small" @click="loadPart(part.part_key)">
                    {{ openPart === part.part_key ? "收起原始数据" : "查看原始数据" }}
                  </button>
                </div>
                <pre v-if="openPart === part.part_key && partPayload" class="part-body">{{ JSON.stringify(partPayload.payload, null, 2).slice(0, 2000) }}</pre>
                <p v-if="openPart === part.part_key && partError" class="bad">{{ partError }}</p>
              </li>
            </ul>
          </div>
        </aside>
      </div>
    </Teleport>
  </section>
</template>

<style scoped>
@media(max-width:720px) {
  .points-list { padding-right:20px;-webkit-mask-image:linear-gradient(to right,#000 calc(100% - 20px),transparent);mask-image:linear-gradient(to right,#000 calc(100% - 20px),transparent) }
}
.analysis-points { margin:2px 0 12px }
.points-head { display:flex;align-items:center;gap:8px;flex-wrap:wrap;font-size:13px;color:var(--ink-2);margin-bottom:8px }
.points-head strong { color:var(--ink);font-weight:600 }
.task-link { margin-left:auto;font-size:12px;color:var(--accent);text-decoration:none }
.task-link:hover { text-decoration:underline }
.points-list-wrap { position:relative }
.points-list { display:flex;gap:8px;list-style:none;margin:0;padding:0 2px 2px 0;overflow-x:auto;overscroll-behavior-x:contain;scrollbar-width:thin }
.points-list li { flex:0 0 auto }
.point { display:inline-flex;align-items:center;gap:8px;height:34px;padding:0 12px;border:1px solid var(--line);border-radius:9px;background:var(--hs-bg-surface);color:var(--ink);font:inherit;font-weight:500;white-space:nowrap;cursor:pointer;transition:background .15s,border-color .15s }
.point:hover { background:var(--hs-bg-surface-hover);border-color:var(--hs-border-strong) }
.point.active { border-color:var(--accent);background:var(--hs-accent-soft);font-weight:600 }
.point:focus-visible { outline:2px solid var(--accent);outline-offset:2px }
.points-actions { display:flex;flex-wrap:wrap;align-items:center;gap:10px;margin-top:10px;font-size:13px }
.points-actions>.btn+.btn { margin-left:0 }
.force-toggle { display:inline-flex;align-items:center;gap:6px;font-size:12px;cursor:pointer }
.phase-hint { margin:6px 0 0;font-size:12px }
.drawer-backdrop { position:fixed;inset:0;z-index:120;background:#1f1d1a57;display:flex;justify-content:flex-end }
.snapshot-drawer { width:min(560px,100vw);height:100%;background:var(--panel);color:var(--ink);border-left:1px solid var(--line);display:flex;flex-direction:column;box-shadow:-8px 0 28px #1f1d1a24 }
.snapshot-drawer:focus { outline:none }
.drawer-head { display:flex;justify-content:space-between;align-items:flex-start;gap:12px;padding:16px 18px;border-bottom:1px solid var(--line) }
.drawer-head h3 { margin:0;font-size:16px }
.drawer-sub { margin:4px 0 0;font-size:12px }
.drawer-body { flex:1;overflow-y:auto;padding:14px 18px 24px }
.drawer-meta { display:flex;align-items:center;gap:10px;margin-bottom:12px;font-size:13px }
.gap-box { margin-bottom:12px;padding:10px 12px;border-radius:9px;background:var(--hs-accent-soft);border:1px solid var(--hs-accent-border);font-size:12px }
.gap-box summary { cursor:pointer;color:var(--hs-status-warn);font-weight:500 }
.gap-box ul { margin:8px 0 0;padding-left:18px;display:grid;gap:4px;color:var(--ink) }
.part-list { list-style:none;margin:0;padding:0;display:grid;gap:8px }
.part-item { border:1px solid var(--line);border-radius:10px;padding:10px 12px;background:var(--hs-bg-surface) }
.part-row { display:flex;justify-content:space-between;align-items:center;gap:10px;flex-wrap:wrap }
.part-sub { margin-left:8px;font-size:12px }
.part-times { font-size:12px;margin-top:2px }
.part-body { width:100%;margin:10px 0 0;padding:10px;max-height:280px;overflow:auto;background:var(--bg);border:1px solid var(--line);border-radius:8px;font-size:12px;white-space:pre-wrap;word-break:break-word }
</style>
