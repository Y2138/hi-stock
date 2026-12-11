<script setup lang="ts">
// 首页的报告、消息和行情各自标明时点。盘中只轮询指数行情。
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { RouterLink, useRoute, useRouter } from "vue-router";
import { today } from "@internationalized/date";
import { apiClient } from "../api/client";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import { linkedDay } from "../utils/briefing";
import { openTaskRunDrawer } from "../utils/task-run-drawer";

interface Point { at: string; price: number }
interface Coverage { bars: number; first_at: string; last_at: string; breaks: number }
interface IndexRow {
  code: string; name: string; price: number | null; change_pct: number | null;
  bar_date: string | null; as_of: string | null; fetched_at: string | null;
  price_source: "close" | "intraday" | "quote" | "day" | null; points: Point[]; segments: Point[][];
  freq: "5m" | "30m" | "60m" | null; coverage: Coverage | null; gap: string | null;
}
interface GapItem { code: string; label: string; impact: string | null }
interface Report {
  run_id: string; status: string; formal: boolean; trigger_kind: string;
  target_date: string; for_date: string | null; session_phase: string | null;
  analysis_at: string; market_as_of: string | null;
  headline: string | null; commentary: string | null; findings: string[];
  status_label: string; material_gaps: GapItem[]; source: "pipeline" | "legacy";
}
interface Failure {
  run_id: string; status: string; target_date: string | null;
  finished_at: string | null; code: string | null; label: string;
}
interface NewsBias {
  label: string; as_of: string | null; summary: string | null;
  target_date: string | null; stale: boolean;
  previous: { label: string; target_date: string; captured_at: string; summary: string } | null;
}
interface BlockStatus { state: "ok" | "empty" | "error"; message: string | null }
interface IndexBoardView { indices: IndexRow[]; main_index_code: string | null; refresh_indices: boolean }
interface Quick { key: string; label: string; to: string; hint: string }
/** 业务状态与读面状态分开：state 只说这一块读没读成，status 说到底有没有结论。 */
type BusinessStatus = "published" | "partial" | "no_candidates" | "no_work" | "pending" | "failed" | "unpublished";
interface SectorBoard { board_code: string; name: string }
interface SectorToday {
  status: BusinessStatus; reason: string | null; message: string;
  target_date: string; produced_date: string | null; run_id: string | null; run_status: string | null;
  formal: boolean | null; trigger_kind: string | null; for_date: string | null;
  for_date_source: "recorded" | "calendar" | null; protocol: "legacy" | "pipeline" | "evidence" | null;
  branches_total: number | null; branches_done: number | null; candidates: number | null;
  boards: SectorBoard[]; link: string | null;
  later_failure: { run_id: string; status: string; finished_at: string | null; link: string } | null;
}
/** 当日结果：业务状态在 status 里，未知计数保持 null。 */
interface DailyBase {
  status: BusinessStatus; reason: string | null; message: string; target_date: string;
  run_id: string | null; run_status: string | null; trigger_kind: string | null; link: string | null;
}
interface RecapRow extends DailyBase {
  formal: boolean | null; artifact_class: string | null;
  deviations: number | null; facts: number | null; gaps: number | null; summary: string | null;
}
interface PoolRow extends DailyBase {
  counts: { total: number; success: number; failed: number; pending: number; skipped: number; invalidated: number } | null;
}
interface WatchRow extends DailyBase {
  reports: { total: number; success: number; partial: number; failed: number; active: number } | null;
  item_id: string | null; instrument_code: string | null;
}
type DailyKey = "recap" | "pool_review" | "watch_research";
interface Briefing extends IndexBoardView {
  generated_at: string;
  view_date: string;
  historical: boolean;
  blocks: {
    market: BlockStatus; indices: BlockStatus; news: BlockStatus; sector_today: BlockStatus;
    recap: BlockStatus; pool_review: BlockStatus; watch_research: BlockStatus;
  };
  latest_market: Report | null; latest_failure: Failure | null;
  news_bias: NewsBias; quick_entries: Quick[];
  sector_today: SectorToday | null;
  daily_results: { recap: RecapRow | null; pool_review: PoolRow | null; watch_research: WatchRow | null } | null;
}

const route = useRoute();
const router = useRouter();
const currentDay = ref(today("Asia/Shanghai").toString());
const selectedDay = computed(() => {
  const date = linkedDay(route.query.date);
  return date && date < currentDay.value ? date : "";
});
const data = ref<Briefing | null>(null);
const viewDay = computed(() => data.value?.view_date ?? (selectedDay.value || currentDay.value));
const loading = ref(true);
const error = ref("");
const selected = ref<string>("");
const newsOpen = ref(false);
const pillRef = ref<HTMLButtonElement | null>(null);
const popRef = ref<HTMLElement | null>(null);
let seq = 0;
let indexTimer: ReturnType<typeof setInterval> | undefined;
let indicesLoading = false;

async function refreshIndices() {
  if (loading.value || indicesLoading || selectedDay.value || !data.value?.refresh_indices || document.hidden) return;
  if (currentDay.value !== today("Asia/Shanghai").toString()) { void load(); return; }
  const id = seq;
  indicesLoading = true;
  const result = await apiClient.get<IndexBoardView & { status: BlockStatus }>("/api/workbench/home/indices");
  indicesLoading = false;
  if (id !== seq || !data.value) return;
  if (!result.ok || result.data.status.state === "error") {
    data.value.blocks.indices = { state: "error", message: "最新行情读取失败，稍后自动重试" };
    return;
  }
  const { status, ...indexBoard } = result.data;
  Object.assign(data.value, indexBoard);
  data.value.blocks.indices = status;
}

async function load(): Promise<void> {
  currentDay.value = today("Asia/Shanghai").toString();
  const id = ++seq;
  loading.value = true; error.value = "";
  const date = selectedDay.value;
  const res = await apiClient.get<Briefing>(`/api/workbench/home/briefing${date ? `?date=${encodeURIComponent(date)}` : ""}`);
  if (id !== seq) return;
  loading.value = false;
  if (!res.ok) { error.value = res.message || "首页读面暂时不可用"; return; }
  data.value = res.data;
  if (!selected.value || !res.data.indices.some((row) => row.code === selected.value)) {
    selected.value = res.data.main_index_code ?? res.data.indices[0]?.code ?? "";
  }
}

function selectDay(date: string): void {
  const query = { ...route.query, date: date && date < currentDay.value ? date : undefined };
  void router.replace({ query });
}

watch(selectedDay, () => {
  closeNews();
  selected.value = "";
  data.value = null;
  void load();
});

function closeNews(returnFocus = false): void {
  if (!newsOpen.value) return;
  newsOpen.value = false;
  if (returnFocus) pillRef.value?.focus();
}

function onDocumentPointer(event: MouseEvent): void {
  if (!newsOpen.value) return;
  const target = event.target as Node | null;
  if (!target) return;
  if (popRef.value?.contains(target) || pillRef.value?.contains(target)) return;
  closeNews(false);
}

function onDocumentKey(event: KeyboardEvent): void {
  if (event.key === "Escape" && newsOpen.value) {
    event.stopPropagation();
    closeNews(true);
  }
}

onMounted(() => {
  void load();
  indexTimer = setInterval(() => void refreshIndices(), 60_000);
  document.addEventListener("mousedown", onDocumentPointer);
  document.addEventListener("keydown", onDocumentKey);
  document.addEventListener("visibilitychange", refreshIndices);
});
onBeforeUnmount(() => {
  clearInterval(indexTimer);
  document.removeEventListener("mousedown", onDocumentPointer);
  document.removeEventListener("keydown", onDocumentKey);
  document.removeEventListener("visibilitychange", refreshIndices);
  seq += 1;
});

const blocks = computed(() => data.value?.blocks ?? null);
const marketError = computed(() => blocks.value?.market.state === "error");
const indicesError = computed(() => blocks.value?.indices.state === "error");
const newsError = computed(() => blocks.value?.news.state === "error");

const mainIndex = computed(() => data.value?.indices.find((row) => row.code === selected.value)
  ?? data.value?.indices.find((row) => row.code === data.value?.main_index_code)
  ?? null);
const report = computed(() => data.value?.latest_market ?? null);
const failure = computed(() => data.value?.latest_failure ?? null);
const news = computed<NewsBias>(() => data.value?.news_bias
  ?? { label: "未知", as_of: null, summary: null, target_date: null, stale: true, previous: null });
const reportLink = computed(() => report.value
  ? `/expectation?date=${report.value.target_date}&run=${report.value.run_id}` : null);
// 首页只报大盘盘后任务的最新失败（服务端同口径）；任务页需要任务码才能定位到该运行。
const FAILURE_JOB_CODE = "market_postclose_expectation";
const failureLink = computed(() => failure.value
  ? `/tasks?code=${FAILURE_JOB_CODE}&run=${failure.value.run_id}` : null);

/** 首页所有批次号 / 运行号：点击直接打开全站执行详情抽屉，不再跳页。 */
function openRun(runId: string | number | null | undefined): void {
  openTaskRunDrawer({ runId: String(runId ?? ""), kind: "agent" });
}
const formalLabel = computed(() => {
  const item = report.value;
  if (!item) return "";
  if (item.formal) return "正式";
  return item.trigger_kind === "manual" ? "手动 · 非正式" : "非正式";
});
const PHASE_LABELS: Record<string, string> = { preopen: "盘前", intraday: "盘中", postclose: "盘后", recap: "复盘" };
const phaseLabel = computed(() => {
  const phase = report.value?.session_phase;
  return phase ? PHASE_LABELS[phase] ?? "" : "";
});
const commentaryHead = computed(() => {
  const text = report.value?.commentary ?? "";
  const at = text.indexOf("。");
  return at > 0 ? text.slice(0, at + 1) : text;
});
const commentaryRest = computed(() => {
  const text = report.value?.commentary ?? "";
  const at = text.indexOf("。");
  return at > 0 ? text.slice(at + 1).trim() : "";
});
/** 当日结果的目标日：服务端按北京时间给出；取不到时留空，不用本机日期顶替。 */
const todayLabel = computed(() => {
  const target = data.value?.daily_results?.recap?.target_date
    ?? data.value?.daily_results?.pool_review?.target_date
    ?? data.value?.daily_results?.watch_research?.target_date
    ?? data.value?.sector_today?.target_date ?? "";
  return target ? `目标日 ${target}` : "";
});
const sector = computed(() => data.value?.sector_today ?? null);
const sectorError = computed(() => blocks.value?.sector_today.state === "error");
const SECTOR_STATUS_TEXT: Record<BusinessStatus, string> = {
  published: "已发布", partial: "部分成功", no_candidates: "无候选", no_work: "无待复核",
  pending: "进行中", failed: "失败", unpublished: "未发布",
};
const sectorStatusText = computed(() => sector.value ? SECTOR_STATUS_TEXT[sector.value.status] : "");
const sectorTriggerLabel = computed(() => {
  const item = sector.value;
  if (!item) return "";
  const trigger = item.trigger_kind === "cron" ? "定时" : item.trigger_kind === "manual" ? "手动" : item.trigger_kind === "retry" ? "重试" : "";
  if (item.formal === true) return trigger ? `${trigger} · 正式` : "正式";
  if (item.formal === false) return trigger ? `${trigger} · 非正式` : "非正式";
  return trigger;
});
/** 三行当日结果：每行自己拼一句可核的摘要，读面失败只影响这一行。 */
interface DailyRowView {
  key: DailyKey; label: string; state: BlockStatus["state"]; status: BusinessStatus | "";
  text: string; data: DailyBase | null; linkLabel: string;
}
const DAILY_LABELS: Record<DailyKey, string> = { recap: "复盘", pool_review: "关注池复核", watch_research: "自选研究" };
function statusToneOf(status: BusinessStatus | ""): string {
  if (status === "published" || status === "no_candidates" || status === "no_work") return "ok";
  if (status === "partial" || status === "pending") return "warn";
  if (status === "failed") return "bad";
  return "";
}
function statusTextOf(key: DailyKey, status: BusinessStatus): string {
  if (key === "pool_review" && status === "no_work") return "无待复核";
  if (status === "published") return key === "recap" ? "已产出" : "已完成";
  return SECTOR_STATUS_TEXT[status];
}
const dailyRows = computed<DailyRowView[]>(() => {
  const results = data.value?.daily_results ?? null;
  const current = blocks.value;
  const row = (
    key: DailyKey, block: BlockStatus | undefined, item: DailyBase | null | undefined,
    textOf: (item: DailyBase) => string, linkLabel: (item: DailyBase) => string,
  ): DailyRowView => {
    const state = block?.state ?? "empty";
    const typed = item ?? null;
    return {
      key, label: DAILY_LABELS[key], state,
      status: state === "error" || !typed ? "" : typed.status,
      text: state === "error" ? (block?.message ?? "") : typed ? textOf(typed) : "",
      data: state === "error" ? null : typed, linkLabel: typed ? linkLabel(typed) : "",
    };
  };
  if (!results || !current) return [];
  // 有产物才说「查看产物」；进行中、失败、未执行时链接指向的是那次运行。
  const productLink = (item: DailyBase, label: string): string =>
    (item.status === "published" || item.status === "partial" ? label : "查看该次运行");
  return [
    row("recap", current.recap, results.recap, (item) => {
      const recap = item as RecapRow;
      const tag = recap.formal === true ? "正式" : recap.formal === false ? "非正式" : "";
      const tally = recap.deviations === null ? "" : ` · 偏离 ${recap.deviations} 条${recap.gaps ? ` · 缺项 ${recap.gaps} 项` : ""}`;
      return `${recap.summary ?? recap.message ?? ""}${tag ? `（${tag}）` : ""}${tally}`;
    }, (item) => productLink(item, "查看复盘")),
    row("pool_review", current.pool_review, results.pool_review, (item) => item.message ?? "", () => "查看该次复核"),
    row("watch_research", current.watch_research, results.watch_research, (item) => {
      const watch = item as WatchRow;
      return [watch.message ?? "", watch.instrument_code ? `最新：${watch.instrument_code}` : ""].filter(Boolean).join(" · ");
    }, (item) => productLink(item, "查看最新报告")),
  ];
});
const gapSummary = computed(() => {
  if (!report.value) return "暂无可评估缺项的报告。";
  const list = report.value?.material_gaps ?? [];
  if (!list.length) return "本次报告没有记录影响判断的缺项。";
  return `${list.length} 项数据缺口，按条列出，不猜测补数。`;
});
const freqLabel = computed(() => mainIndex.value?.freq ? `${parseInt(mainIndex.value.freq, 10)} 分钟线` : "无分时");
const coverageText = computed(() => {
  const row = mainIndex.value;
  if (!row?.coverage) return "";
  const breaks = row.coverage.breaks > 0 ? ` · 中间缺 ${row.coverage.breaks} 段不连线` : "";
  return `${freqLabel.value} ${row.coverage.bars} 根 · ${row.coverage.first_at}–${row.coverage.last_at}${breaks}`;
});

const SESSION_START = 9 * 60 + 30;
const SESSION_SPAN = 4 * 60;

function minuteOf(clock: string): number | null {
  const hit = /^(\d{1,2}):(\d{2})$/u.exec(clock.trim());
  if (!hit) return null;
  return Number(hit[1]) * 60 + Number(hit[2]);
}
function xOf(clock: string): number {
  const minute = minuteOf(clock);
  if (minute === null) return 0;
  const elapsed = minute >= 780 ? minute - SESSION_START - 90 : Math.min(120, minute - SESSION_START);
  return Math.max(0, Math.min(100, (elapsed / SESSION_SPAN) * 100));
}
function scaleOf(points: Point[]): { min: number; span: number } {
  const prices = points.map((item) => item.price);
  const min = Math.min(...prices), max = Math.max(...prices);
  return { min, span: max - min || 1 };
}
function segmentPath(segment: Point[], scale: { min: number; span: number }, height: number, pad: number): string {
  return segment.map((item, index) => {
    const x = xOf(item.at);
    const y = height - pad - ((item.price - scale.min) / scale.span) * (height - pad * 2);
    return `${index === 0 ? "M" : "L"}${x.toFixed(2)},${y.toFixed(2)}`;
  }).join(" ");
}
function segmentsOf(row: IndexRow | null): Point[][] {
  if (!row) return [];
  if (row.segments?.length) return row.segments.filter((item) => item.length > 0);
  return row.points?.length ? [row.points] : [];
}
function chartPaths(height = 38, pad = 4): string[] {
  const row = mainIndex.value;
  if (!row?.points.length) return [];
  const scale = scaleOf(row.points);
  return segmentsOf(row).filter((item) => item.length > 1)
    .map((item) => segmentPath(item, scale, height, pad));
}
function miniPaths(row: IndexRow): string[] {
  if (!row.points.length) return [];
  const scale = scaleOf(row.points);
  return segmentsOf(row).filter((item) => item.length > 1)
    .map((item) => segmentPath(item, scale, 16, 2));
}
const mainPaths = computed(() => chartPaths());
const mainDot = computed(() => dotOf(mainIndex.value));

function priceLabel(row: IndexRow): string {
  if (row.price_source === "close") return `${row.bar_date} 收盘 15:00`;
  if (row.price_source === "quote") return `最新报价 ${clockShort(row.as_of)}`;
  if (row.price_source === "intraday") return `分时截至 ${clockShort(row.as_of)}`;
  if (row.price_source === "day") return `${row.bar_date} 日线时点未确认`;
  return "暂无可用行情";
}

function dotOf(row: IndexRow | null): { x: number; y: number } | null {
  const last = row?.points.at(-1);
  if (!row || !last) return null;
  const scale = scaleOf(row.points);
  return {
    x: xOf(last.at),
    y: 38 - 4 - ((last.price - scale.min) / scale.span) * (38 - 8),
  };
}

function clockFull(iso: string | null): string {
  if (!iso) return "未记录";
  const at = new Date(iso);
  if (!Number.isFinite(at.getTime())) return "未记录";
  return new Intl.DateTimeFormat("sv-SE", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(at);
}
function clockShort(iso: string | null): string {
  const full = clockFull(iso);
  return full === "未记录" ? full : full.slice(5);
}
function signed(value: number | null): string {
  if (value === null || !Number.isFinite(value)) return "—";
  return `${value > 0 ? "+" : ""}${value.toFixed(2)}%`;
}
function tone(value: number | null): string {
  if (value === null || !Number.isFinite(value) || value === 0) return "";
  return value > 0 ? "up" : "down";
}
function statusTone(status: string): string {
  if (status === "success") return "ok";
  if (status === "partial") return "warn";
  return "bad";
}
</script>

<template>
  <div class="home" data-testid="home-cockpit">
    <div class="home-head">
      <div>
        <h1>驾驶舱</h1>
        <p class="muted head-note num">{{ selectedDay ? "历史回看" : "今日 · 北京时间" }}</p>
      </div>
      <div class="head-actions">
        <div class="date-actions">
          <UiDatePicker :model-value="viewDay" :max="currentDay" aria-label="驾驶舱日期" @update:model-value="selectDay" />
          <button v-if="selectedDay" class="btn small" type="button" @click="selectDay('')">回到今天</button>
        </div>
        <div class="news-actions">
        <button ref="pillRef" type="button" class="bias-pill num" data-testid="home-news" :disabled="loading"
                :aria-expanded="newsOpen" aria-controls="home-news-popover"
                @click="newsOpen = !newsOpen">
          <span class="bias-label">消息偏向 · {{ news.label }}</span>
          <span aria-hidden="true">{{ newsOpen ? "▴" : "▾" }}</span>
        </button>
        <div v-if="newsOpen" id="home-news-popover" ref="popRef" class="popover" role="dialog"
             aria-label="消息偏向详情" data-testid="home-news-popover">
          <p class="pop-title">{{ selectedDay ? '历史消息偏向' : '消息偏向' }} · {{ news.label }}</p>
          <p class="muted small num">
            采集时点 {{ clockFull(news.as_of) }}<template v-if="news.target_date"> · 适用 {{ news.target_date }}</template>
          </p>
          <p v-if="news.summary" class="pop-body">{{ news.summary }}</p>
          <p v-else-if="newsError" class="pop-body gap-text" data-testid="home-news-error">
            {{ blocks?.news.message }}
            <button type="button" class="btn small" data-testid="home-news-retry" @click="load">重试</button>
          </p>
          <p v-else class="pop-body muted">{{ viewDay }} 暂无可核的消息偏向。</p>
          <div v-if="news.previous" class="pop-history" data-testid="home-news-previous">
            <p class="small">
              当日尚无可靠偏向；最近可核快照 {{ news.previous.target_date }} · {{ news.previous.label }}（采集 {{ clockFull(news.previous.captured_at) }}）
            </p>
            <p v-if="news.previous.summary" class="muted small">{{ news.previous.summary }}</p>
          </div>
          <RouterLink class="pop-link" :to="{ path: '/news', query: selectedDay ? { date: selectedDay } : {} }"
                      @click="closeNews(false)">打开完整市场消息流 →</RouterLink>
        </div>
        </div>
        <button class="btn small" type="button" data-testid="home-refresh" :disabled="loading" @click="load">刷新</button>
      </div>
    </div>

    <!-- 首屏加载：按真实驾驶舱骨架（主分时 / 四指矩阵 / 解析 / 缺项 / 磁贴）占位，不跳版（DESIGN.md §6.2） -->
    <div v-if="loading" class="skeleton-home" role="status" aria-label="正在读取驾驶舱" data-testid="home-skeleton">
      <div class="stage">
        <div class="card sk-focus">
          <span class="hs-skeleton sk-line head"></span>
          <span class="hs-skeleton sk-chart"></span>
          <div class="sk-slots">
            <span v-for="slot in 3" :key="slot" class="hs-skeleton sk-slot"></span>
          </div>
        </div>
        <div class="matrix">
          <div v-for="card in 4" :key="card" class="sk-index">
            <span class="hs-skeleton sk-line"></span>
            <span class="hs-skeleton sk-line head"></span>
            <span class="hs-skeleton sk-mini"></span>
          </div>
        </div>
      </div>
      <div class="stage">
        <div v-for="block in 2" :key="block" class="card sk-block">
          <span class="hs-skeleton sk-line head"></span>
          <span class="hs-skeleton sk-line"></span>
          <span class="hs-skeleton sk-line"></span>
          <span class="hs-skeleton sk-line short"></span>
        </div>
      </div>
      <div class="tiles">
        <div v-for="tile in 4" :key="tile" class="sk-tile">
          <span class="hs-skeleton sk-line"></span>
          <span class="hs-skeleton sk-line short"></span>
        </div>
      </div>
      <span class="sk-note muted">正在读取驾驶舱…</span>
    </div>
    <div v-else-if="error" class="card error-card" role="alert" data-testid="home-error">
      <strong>首页读面读取失败</strong>
      <p class="muted">{{ error }}</p>
      <button class="btn small" type="button" data-testid="home-retry" @click="load">重试</button>
    </div>

    <template v-else-if="data">
      <p v-if="failure" class="card failure-card" role="status" data-testid="home-failure">
        <strong>{{ failure.label }}</strong>
        <span class="num">
          <button type="button" class="run-link" :aria-label="`查看运行 #${failure.run_id} 的执行详情`"
                  data-testid="home-failure-run" @click="openRun(failure.run_id)">运行 #{{ failure.run_id }}</button>
          <template v-if="failure.target_date"> · 分析日 {{ failure.target_date }}</template>
          · {{ failure.code ?? "未记录错误码" }} · 结束于 {{ clockFull(failure.finished_at) }}
        </span>
        <a v-if="failureLink" :href="failureLink" data-testid="home-failure-link">查看该次运行</a>
      </p>

      <div class="stage">
        <section class="card focus hoverable" data-testid="home-chart"
                 :data-state="blocks?.indices.state">
          <div class="card-head">
            <h2>{{ mainIndex?.name ?? "指数" }} 主分时</h2>
            <span class="code num">{{ mainIndex?.code ?? "—" }}</span>
            <span class="price num">{{ mainIndex?.price === null || mainIndex?.price === undefined ? "—" : mainIndex.price.toFixed(2) }}</span>
            <span class="pct num" :class="tone(mainIndex?.change_pct ?? null)">{{ signed(mainIndex?.change_pct ?? null) }}</span>
          </div>
          <p class="muted small num chart-meta">{{ mainIndex ? priceLabel(mainIndex) : '暂无可用行情' }}
            <template v-if="mainIndex?.fetched_at"> · 获取时间 {{ clockShort(mainIndex.fetched_at) }}</template>
          </p>
          <div v-if="indicesError" class="block-error" data-testid="home-indices-error">
            <p>{{ blocks?.indices.message }}</p>
            <button type="button" class="btn small" data-testid="home-indices-retry" @click="load">重试</button>
          </div>
          <template v-if="!indicesError || mainDot">
            <svg v-if="mainDot" class="spark" viewBox="0 0 100 38" preserveAspectRatio="none"
                 role="img" :aria-label="`${mainIndex?.name ?? ''} 当日分时`" data-testid="home-chart-line">
              <line v-for="row in [9.5, 19, 28.5]" :key="row" class="grid" x1="0" :y1="row" x2="100" :y2="row" />
              <path v-for="(d, index) in mainPaths" :key="index" :d="d" fill="none"
                    stroke="currentColor" stroke-width="0.9" vector-effect="non-scaling-stroke" />
              <circle v-if="mainDot" :cx="mainDot.x" :cy="mainDot.y" r="0.9"
                      fill="currentColor" />
            </svg>
            <p v-else class="muted chart-empty" data-testid="home-chart-empty">
              {{ mainIndex?.gap ?? `${viewDay} 暂无可绘制的分时行情。` }}
            </p>
            <p v-if="mainDot && mainIndex?.gap" class="muted small">{{ mainIndex.gap }}</p>
            <div class="axis num small muted" aria-hidden="true">
              <span>09:30</span><span>11:30–13:00</span><span>15:00</span>
            </div>
            <div class="slots">
              <div class="slot">
                <span class="slot-label">行情日</span>
                <span class="num">{{ mainIndex?.bar_date ?? "未记录" }}</span>
              </div>
              <div class="slot">
                <span class="slot-label">分时覆盖</span>
                <span class="num">{{ coverageText || "无分时" }}</span>
              </div>
              <div class="slot">
                <span class="slot-label">数据口径</span>
                <span>{{ mainIndex?.price_source === "close" ? "收盘行情"
                  : mainIndex?.price_source === "quote" ? "分时线与最新报价"
                  : mainIndex?.price_source === "intraday" ? "已收线区间"
                    : mainIndex?.price_source === "day" ? "日线（收盘未确认）" : "无行情" }}</span>
              </div>
            </div>
          </template>
        </section>

        <section class="matrix" role="group" aria-label="四指数" data-testid="home-indices">
          <button v-for="row in data.indices" :key="row.code" type="button" class="index-card"
                  :class="{ active: row.code === selected }" :aria-pressed="row.code === selected"
                  :data-testid="`index-card-${row.code}`" @click="selected = row.code">
            <span class="index-top">
              <span class="name">{{ row.name }}</span>
              <span class="code num">{{ row.code }}</span>
            </span>
            <span class="index-mid">
              <span class="price num">{{ row.price === null ? "—" : row.price.toFixed(2) }}</span>
              <span class="pct num" :class="tone(row.change_pct)">{{ signed(row.change_pct) }}</span>
            </span>
            <svg v-if="miniPaths(row).length" class="mini" viewBox="0 0 100 16" preserveAspectRatio="none"
                 aria-hidden="true">
              <path v-for="(d, index) in miniPaths(row)" :key="index" :d="d" fill="none"
                    stroke="currentColor" stroke-width="1" vector-effect="non-scaling-stroke" />
            </svg>
            <span v-else class="mini-empty muted">无分时</span>
            <span class="asof muted num">{{ priceLabel(row) }}</span>
          </button>
        </section>
      </div>

      <div class="stage">
        <section class="card report hoverable" data-testid="home-report" :data-state="blocks?.market.state">
          <div class="card-head">
            <h2>大盘核心解析<template v-if="report"> ·
              <button type="button" class="run-link num" data-testid="home-report-run"
                      @click="openRun(report.run_id)">批次 #{{ report.run_id }}</button></template></h2>
            <a v-if="reportLink" class="head-link" :href="reportLink" data-testid="home-report-link">查看完整大盘结论 →</a>
          </div>
          <div v-if="marketError" class="block-error" data-testid="home-market-error">
            <p>{{ blocks?.market.message }}</p>
            <button type="button" class="btn small" data-testid="home-market-retry" @click="load">重试</button>
          </div>
          <template v-else-if="report">
            <p class="report-meta num">
              <button type="button" class="run-link num" data-testid="home-report-run-meta"
                      @click="openRun(report.run_id)">运行 #{{ report.run_id }}</button>
              <span class="pill" :class="statusTone(report.status)">{{ report.status_label }}</span>
              <span>{{ formalLabel }}</span>
              <span v-if="phaseLabel">{{ phaseLabel }}</span>
              <span>分析日 {{ report.target_date }}</span>
              <span>适用日 {{ report.for_date ?? "未记录" }}</span>
              <span v-if="report.source === 'legacy'" class="pill">旧协议报告</span>
            </p>
            <p class="report-times num small muted">
              <span>行情截至 {{ clockFull(report.market_as_of) }}</span>
              <span>分析时点 {{ clockFull(report.analysis_at) }}</span>
            </p>
            <p v-if="commentaryHead" class="headline">{{ commentaryHead }}</p>
            <p v-if="commentaryRest" class="commentary">{{ commentaryRest }}</p>
            <p v-else-if="!commentaryHead" class="muted">本次报告没有可读正文摘要。</p>
            <ul v-if="report.findings.length" class="findings" data-testid="home-report-findings">
              <li v-for="item in report.findings" :key="item">{{ item }}</li>
            </ul>
          </template>
          <p v-else class="muted" data-testid="home-report-empty">
            {{ selectedDay ? `${viewDay} 暂无已发布的大盘报告。` : "暂无已发布且有正文的大盘报告。" }}
          </p>
        </section>

        <section class="card gaps hoverable" data-testid="home-gaps">
          <div class="card-head">
            <h2>影响判断的缺项<template v-if="report">（{{ report.material_gaps.length }}）</template></h2>
          </div>
          <p class="muted small">{{ gapSummary }}</p>
          <details v-if="report?.material_gaps.length" class="gap-list">
            <summary>展开明细</summary>
            <ul>
              <li v-for="gap in report.material_gaps" :key="gap.code + gap.label">
                <span class="num">{{ gap.code }}</span>：{{ gap.label }}
              </li>
            </ul>
          </details>
          <p class="muted small gap-foot">
            截至时点 {{ clockFull(report?.market_as_of ?? null) }} · 首页只读结论，不提供快照或原始数据入口。
          </p>
        </section>
      </div>

      <div class="stage">
        <section class="card sector hoverable" data-testid="home-sector" :data-state="blocks?.sector_today.state"
                 :data-status="sector?.status ?? ''">
          <div class="card-head">
            <h2>{{ selectedDay ? '当日关注板块' : '今日关注板块' }}<template v-if="sector?.run_id && sector.branches_done !== null"> ·
              <button type="button" class="run-link num" data-testid="home-sector-run"
                      @click="openRun(sector.run_id)">批次 #{{ sector.run_id }}</button></template></h2>
            <a v-if="sector?.link" class="head-link" :href="sector.link" data-testid="home-sector-link">
              {{ sector.branches_done !== null ? "查看原批次" : "查看该次运行" }} →
            </a>
          </div>
          <div v-if="sectorError" class="block-error" data-testid="home-sector-error">
            <p>{{ blocks?.sector_today.message }}</p>
            <button type="button" class="btn small" data-testid="home-sector-retry" @click="load">重试</button>
          </div>
          <template v-else-if="sector">
            <template v-if="sector.branches_done !== null">
              <p class="report-meta num">
                <span class="pill" :class="sector.status === 'partial' ? 'warn' : sector.status === 'no_candidates' ? '' : 'ok'"
                      data-testid="home-sector-status">{{ sectorStatusText }}</span>
                <span>产出日 {{ sector.produced_date }}</span>
                <span>适用日 {{ sector.for_date ?? "未记录" }}</span>
                <span v-if="sectorTriggerLabel">{{ sectorTriggerLabel }}</span>
              </p>
              <p class="sector-boards" data-testid="home-sector-boards">
                <span v-for="board in sector.boards" :key="board.board_code" class="board-chip">{{ board.name }}</span>
                <span v-if="!sector.boards.length" class="muted">本次结论没有记录板块名称</span>
              </p>
              <p class="muted small num">
                已完成分支 {{ sector.branches_done }}/{{ sector.branches_total }} · 候选 {{ sector.candidates }} 只（跨分支去重，不等于已入池）
                <template v-if="sector.for_date_source === 'calendar'">· 适用日按交易日历推出</template>
              </p>
              <p v-if="sector.message" class="sector-note">{{ sector.message }}</p>
            </template>
            <p v-else class="sector-empty" data-testid="home-sector-empty">
              <span v-if="sector.status === 'pending' || sector.status === 'failed'" class="pill"
                    :class="sector.status === 'pending' ? 'warn' : 'bad'" data-testid="home-sector-status">{{ sectorStatusText }}</span>
              <span class="muted">{{ sector.message }}</span>
            </p>
            <p v-if="sector.later_failure" class="later-failure num" data-testid="home-sector-later-failure">
              <button type="button" class="run-link" data-testid="home-sector-later-run"
                      @click="openRun(sector.later_failure.run_id)">更晚的运行 #{{ sector.later_failure.run_id }}</button>
              失败<template v-if="sector.later_failure.finished_at">（结束于 {{ clockFull(sector.later_failure.finished_at) }}）</template>，不影响上面的批次。
              <a :href="sector.later_failure.link">查看该次运行</a>
            </p>
          </template>
        </section>

        <section class="card daily hoverable" aria-label="其他当日结论" data-testid="home-daily">
          <div class="card-head">
            <h2>其他当日结论</h2>
            <span class="muted small num">{{ todayLabel }}</span>
          </div>
          <ul class="daily-list">
            <li v-for="row in dailyRows" :key="row.key" class="daily-row" :data-testid="`home-daily-${row.key}`"
                :data-state="row.state" :data-status="row.status">
              <div class="daily-head">
                <span class="daily-name">{{ row.label }}</span>
                <span v-if="row.status" class="pill" :class="statusToneOf(row.status)" data-testid="daily-status">{{ statusTextOf(row.key, row.status) }}</span>
              </div>
              <div v-if="row.state === 'error'" class="block-error daily-error">
                <p>{{ row.text }}</p>
                <button type="button" class="btn small" data-testid="daily-retry" @click="load">重试</button>
              </div>
              <template v-else-if="row.data">
                <p class="daily-text">{{ row.text || "暂无说明" }}</p>
                <a v-if="row.data.link" class="daily-link" :href="row.data.link" data-testid="daily-link">{{ row.linkLabel }} →</a>
              </template>
            </li>
          </ul>
        </section>
      </div>

      <nav class="tiles" aria-label="快捷入口" data-testid="home-quick">
        <RouterLink v-for="item in data.quick_entries" :key="item.key" class="tile" :to="item.to">
          <span class="tile-name">{{ item.label }}</span>
          <span class="tile-hint muted">{{ item.hint }}</span>
        </RouterLink>
      </nav>
    </template>
  </div>
</template>

<style scoped>
.home { display:flex; flex-direction:column; gap:14px }
.home-head { display:flex; align-items:flex-start; justify-content:space-between; gap:12px; flex-wrap:wrap }
.home-head h1 { margin:0; font-size:22px }
.head-note { margin:2px 0 0; font-size:12px }
.head-actions, .date-actions { display:flex; align-items:center; gap:8px; flex-wrap:wrap }
.news-actions { position:relative }
.bias-pill {
  display:inline-flex; align-items:center; gap:8px; min-height:34px; padding:6px 12px;
  border-radius:999px; border:1px solid var(--hs-accent-border); background:var(--hs-accent-soft);
  color:var(--hs-accent-text); font-size:13px; cursor:pointer;
}
.bias-pill:hover { background:var(--hs-bg-surface-hover) }
.popover {
  position:absolute; top:calc(100% + 8px); right:0; width:360px; max-width:calc(100vw - 28px);
  padding:14px 16px; border-radius:var(--hs-radius-panel); border:1px solid var(--hs-border-strong);
  background:var(--hs-bg-popover); box-shadow:0 10px 28px var(--hs-focus-ring); z-index:24;
}
.pop-title { margin:0 0 4px; font-size:14px; font-weight:600 }
.pop-body { margin:8px 0 0; font-size:13px }
.pop-history { margin-top:10px; padding-top:10px; border-top:1px dashed var(--hs-border-subtle) }
.pop-history p { margin:0 }
.pop-history p + p { margin-top:4px }
.pop-link { display:inline-block; margin-top:10px; font-size:13px; color:var(--hs-accent-text) }
.small { font-size:12px }
@media (max-width:767px) {
  .head-actions { width:100% }
  .date-actions { width:100% }
  .head-actions :is(button, .control) { min-height:44px }
  .popover { left:0; right:auto }
}
.card {
  background:var(--hs-bg-surface); border:1px solid var(--hs-border-subtle);
  border-radius:var(--hs-radius-panel); padding:14px 16px; box-shadow:var(--hs-shadow);
}
.card-head { display:flex; align-items:center; gap:10px; flex-wrap:wrap; margin-bottom:6px }
.card-head h2 { margin:0; font-size:15px; font-weight:600; letter-spacing:-0.01em }
/* KPI / 大盘 / 板块 / 池子卡片：悬停只提亮 1px 边框，不做位移、不加阴影（DESIGN.md §4.5、§6.3） */
.hoverable { transition:border-color var(--hs-dur-fast) var(--hs-ease-out) }
.hoverable:hover { border-color:var(--hs-border-strong) }
.head-link { margin-left:auto; font-size:13px; color:var(--hs-accent-text) }
.code { font-size:12px; color:var(--hs-text-muted); font-variant-numeric:tabular-nums; letter-spacing:0.04em }
/* Hero Price：30px / 1.10 / 700 / -0.02em（DESIGN.md §3.2），数字全部等宽 */
.price { font-size:30px; font-weight:700; line-height:1.1; letter-spacing:-0.02em; font-variant-numeric:tabular-nums }
.pct { font-size:13px; font-weight:600; font-variant-numeric:tabular-nums }
.pct.up { color:var(--hs-market-up) }
.pct.down { color:var(--hs-market-down) }
.chart-meta { margin:0 }
.spark { width:100%; height:136px; color:var(--hs-accent); margin-top:10px }
.spark .grid { stroke:var(--hs-chart-grid); stroke-width:0.4 }
.chart-empty { margin:14px 0 6px; font-size:13px }
.axis { display:flex; justify-content:space-between; margin-top:2px }
.slots {
  display:grid; grid-template-columns:repeat(3, minmax(0,1fr)); gap:8px; margin-top:12px;
  background:var(--hs-bg-inset); border-radius:var(--hs-radius-inset); padding:10px 12px;
}
.slot { display:flex; flex-direction:column; gap:2px; font-size:12px }
.slot-label { color:var(--hs-text-muted) }
.matrix { display:grid; grid-template-columns:repeat(2, minmax(0,1fr)); gap:10px; align-content:start }
.index-card {
  display:flex; flex-direction:column; gap:4px; text-align:left; cursor:pointer;
  background:var(--hs-bg-surface); border:1px solid var(--hs-border-subtle);
  border-radius:var(--hs-radius-panel); padding:10px 12px; color:inherit;
  transition:background-color 160ms ease, border-color 160ms ease;
}
.index-card:hover { background:var(--hs-bg-surface-hover); border-color:var(--hs-border-strong) }
.index-card.active {
  border-color:var(--hs-accent); box-shadow:inset 0 0 0 1px var(--hs-accent-border);
  background:var(--hs-bg-surface-hover);
}
.index-top { display:flex; align-items:baseline; justify-content:space-between; gap:6px }
.index-top .name { font-size:13px; color:var(--hs-text-secondary) }
.index-mid { display:flex; align-items:baseline; gap:8px }
.index-mid .price { font-size:19px; line-height:1.2; letter-spacing:-0.015em }
.mini { width:100%; height:44px; color:var(--hs-accent); opacity:.85 }
.mini-empty { font-size:11px; line-height:44px }
.asof { font-size:11px; font-variant-numeric:tabular-nums }
.stage { display:grid; grid-template-columns:minmax(0,1.55fr) minmax(0,1fr); gap:14px; align-items:start }
.report-meta { display:flex; flex-wrap:wrap; align-items:center; gap:8px; margin:4px 0 0; font-size:13px; font-variant-numeric:tabular-nums }
.report-times { display:flex; flex-wrap:wrap; gap:14px; margin:6px 0 0 }
/* Lead Conclusion 14px / 1.50 / 600，主标题再大一级；正文 13px / 1.62，拉开阅读呼吸感 */
.headline { margin:12px 0 0; font-size:15px; font-weight:600; line-height:1.5; letter-spacing:-0.005em }
.commentary { margin:6px 0 0; font-size:13px; line-height:1.62; color:var(--hs-text-secondary) }
.findings { margin:8px 0 0; padding-left:18px; font-size:13px; color:var(--hs-text-secondary) }
.findings li + li { margin-top:2px }
.gap-text { display:flex; align-items:center; gap:8px; flex-wrap:wrap }
.gaps .gap-list { margin-top:6px; font-size:13px }
.gaps .gap-list summary { cursor:pointer; color:var(--hs-accent-text) }
.gaps .gap-list ul { margin:6px 0 0; padding-left:18px }
.gap-foot { margin:10px 0 0 }
.block-error { display:flex; align-items:center; gap:10px; flex-wrap:wrap; margin-top:8px; font-size:13px; color:var(--hs-status-danger) }
.block-error p { margin:0 }
.sector-boards { display:flex; flex-wrap:wrap; gap:6px; margin:10px 0 0 }
.board-chip {
  padding:3px 10px; border-radius:999px; font-size:13px; font-weight:600;
  border:1px solid var(--hs-border-strong); background:var(--hs-bg-inset); color:var(--hs-text-primary);
}
.sector-note { margin:8px 0 0; font-size:13px; color:var(--hs-status-warn) }
.sector-empty { margin:0; display:flex; align-items:baseline; flex-wrap:wrap; gap:4px 8px }
.later-failure { margin:8px 0 0; font-size:12px; color:var(--hs-status-danger) }
.later-failure a { color:var(--hs-status-danger); margin-left:4px }
.daily-list { list-style:none; margin:4px 0 0; padding:0 }
.daily-row { padding:10px 0; border-top:1px solid var(--hs-border-subtle) }
.daily-row:first-child { border-top:none; padding-top:4px }
.daily-head { display:flex; align-items:center; justify-content:space-between; gap:8px }
.daily-name { font-size:14px; font-weight:600 }
.daily-text { margin:4px 0 0; font-size:13px; line-height:1.62; color:var(--hs-text-secondary); overflow-wrap:anywhere }
.daily-link { display:inline-block; margin-top:4px; font-size:12px; color:var(--hs-accent-text) }
.daily-error { margin-top:4px }
.tiles { display:grid; grid-template-columns:repeat(4, minmax(0,1fr)); gap:12px }
.tile {
  display:flex; flex-direction:column; gap:6px; padding:12px 14px; min-height:82px;
  border-radius:var(--hs-radius-panel); border:1px solid var(--hs-border-subtle);
  background:var(--hs-bg-surface); color:inherit; text-decoration:none;
  transition:border-color var(--hs-dur-fast) var(--hs-ease-out), background-color var(--hs-dur-fast) var(--hs-ease-out);
}
.tile:hover { border-color:var(--hs-accent-border); background:var(--hs-bg-surface-hover) }
.tile-name { font-size:14px; font-weight:600 }
.tile-hint { font-size:12px }
/* 批次号 / 运行号入口：行内链接样式按钮，点击开抽屉而不是跳页（§4.6 幽灵按钮） */
.run-link {
  display:inline; padding:0; border:0; background:none; font:inherit; font-weight:600;
  color:var(--hs-accent-text); cursor:pointer; border-radius:4px;
  font-variant-numeric:tabular-nums; text-decoration:underline; text-underline-offset:3px;
  text-decoration-color:var(--hs-accent-border);
}
.run-link:hover { text-decoration-color:currentColor; }
.run-link:focus-visible { outline:2px solid var(--hs-accent); outline-offset:2px; }
.later-failure .run-link { color:var(--hs-status-danger); text-decoration-color:currentColor; }
.failure-card, .error-card { display:flex; flex-wrap:wrap; align-items:center; gap:10px; font-size:13px }
.failure-card { border-color:var(--hs-status-warn) }
.error-card { border-color:var(--hs-status-danger) }
.muted { color:var(--hs-text-muted) }
/* 首屏骨架：结构与真实驾驶舱一致，卡片等高，读取完成后位置不跳（DESIGN.md §6.2） */
.skeleton-home { display:flex; flex-direction:column; gap:14px }
.sk-focus, .sk-block, .sk-index, .sk-tile {
  background:var(--hs-bg-surface); border:1px solid var(--hs-border-subtle); border-radius:var(--hs-radius-panel);
}
.sk-focus { padding:14px 16px; display:flex; flex-direction:column; gap:10px }
.sk-chart { height:136px; width:100%; border-radius:var(--hs-radius-inset) }
.sk-slots { display:grid; grid-template-columns:repeat(3, minmax(0,1fr)); gap:8px }
.sk-slot { height:44px; border-radius:var(--hs-radius-inset) }
.sk-index { padding:10px 12px; display:flex; flex-direction:column; gap:8px }
.sk-mini { height:44px; border-radius:var(--hs-radius-inset) }
.sk-block { padding:14px 16px; display:flex; flex-direction:column; gap:10px }
.sk-tile { padding:12px 14px; min-height:82px; display:flex; flex-direction:column; gap:8px }
.sk-line { height:12px; width:100%; display:block }
.sk-line.head { height:15px; width:42% }
.sk-line.short { width:58% }
.sk-note { font-size:12px; margin-top:-4px }
@media (max-width: 1023px) {
  .skeleton-home .tiles { grid-template-columns:repeat(2, minmax(0,1fr)) }
}
@media (max-width: 767px) {
  .sk-slots { grid-template-columns:minmax(0,1fr) }
  .sk-tile { min-height:96px }
}
@media (max-width: 1279px) {
  .stage { grid-template-columns:minmax(0,1.35fr) minmax(0,1fr) }
}
@media (max-width: 1023px) {
  .stage { grid-template-columns:minmax(0,1fr) }
  .tiles { grid-template-columns:repeat(2, minmax(0,1fr)) }
}
@media (max-width: 767px) {
  .home-head h1 { font-size:19px }
  .head-actions { width:100%; justify-content:space-between }
  .bias-pill { min-height:44px; flex:1; justify-content:space-between }
  .head-actions .btn.small { min-height:44px }
  .card { padding:12px 14px }
  .price { font-size:26px }
  .slots { grid-template-columns:minmax(0,1fr); gap:6px }
  .tile { min-height:96px }
  .popover { left:0; right:auto; width:100% }
}
</style>
