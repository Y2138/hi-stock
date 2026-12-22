<script setup lang="ts">
import HomeBreadth from '../components/HomeBreadth.vue';
import HomeForecast from '../components/HomeForecast.vue';
import HomeBoards from '../components/HomeBoards.vue';
import HomeStocks from '../components/HomeStocks.vue';
import HomeEvents from '../components/HomeEvents.vue';
import {shanghaiClock} from '../utils/analysis-format';
import {homePhase,signedPct,boardLeaders,type Pulse} from '../utils/home-market';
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
  freq: "1m" | "5m" | "30m" | "60m" | null; coverage: Coverage | null; gap: string | null;
  quote_provider?:string; chart_provider?:string;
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
  latest_failure: Failure | null;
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
  if (!result.ok) {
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
  const day=date||currentDay.value;
  now.value=new Date();risks.value=[];highlights.value='';pulse.value=null;previous.value='';nextRun.value='';next.value='';plan.value=false;chart.value=false;
  void loadPulse(day);void sessions(day,id);refreshKey.value++;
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
  indexTimer = setInterval(updateClock, 60_000);
  document.addEventListener("mousedown", onDocumentPointer);
  document.addEventListener("keydown", onDocumentKey);
  document.addEventListener("visibilitychange", updateClock);
});
onBeforeUnmount(() => {
  clearInterval(indexTimer);
  document.removeEventListener("mousedown", onDocumentPointer);
  document.removeEventListener("keydown", onDocumentKey);
  document.removeEventListener("visibilitychange", updateClock);
  seq += 1;
});

const blocks = computed(() => data.value?.blocks ?? null);
const indicesError = computed(() => blocks.value?.indices.state === "error");
const newsError = computed(() => blocks.value?.news.state === "error");

const mainIndex = computed(() => data.value?.indices.find((row) => row.code === selected.value)
  ?? data.value?.indices.find((row) => row.code === data.value?.main_index_code)
  ?? null);
const failure = computed(() => data.value?.latest_failure ?? null);
const news = computed<NewsBias>(() => data.value?.news_bias
  ?? { label: "未知", as_of: null, summary: null, target_date: null, stale: true, previous: null });
// 首页只报大盘盘后任务的最新失败（服务端同口径）；任务页需要任务码才能定位到该运行。
const FAILURE_JOB_CODE = "market_postclose_expectation";
const failureLink = computed(() => failure.value
  ? `/tasks?code=${FAILURE_JOB_CODE}&run=${failure.value.run_id}` : null);

/** 首页所有批次号 / 运行号：点击直接打开全站执行详情抽屉，不再跳页。 */
function openRun(runId: string | number | null | undefined): void {
  openTaskRunDrawer({ runId: String(runId ?? ""), kind: "agent" });
}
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
  if (row.price_source === "quote") return `${row.quote_provider==='tencent'?'腾讯报价':'最新报价'} ${clockShort(row.as_of)}`;
  if (row.price_source === "intraday") return `分时截至 ${clockShort(row.as_of)}`;
  if (row.price_source === "day") return `${row.bar_date} 日线时点未确认`;
  return row.gap || "暂无可用行情";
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
const now = ref(new Date());
const pulse=ref<Pulse|null>(null), pulseError=ref(false), pulseBusy=ref(false), refreshKey=ref(0), risks=ref<string[]>([]);
const previous=ref(''), next=ref(''), nextRun=ref(''), plan=ref(false),chart=ref(false);
const phase=computed(()=>homePhase(shanghaiClock(now.value).minutes,pulse.value?.open,!!selectedDay.value));
const sectorRun=computed(()=>plan.value&&nextRun.value?nextRun.value:sector.value?.run_id??'');
const lead=computed(()=>boardLeaders(pulse.value,'领涨行业')[0]);
const highlights=ref('');
const pickLabel=ref('');
function indexAmount(code:string){
 const value=pulse.value?.index_amounts?.[code],previous=pulse.value?.previous_amounts?.[code];
 if(!value)return '';
 return `成交 ${(value/1e8).toFixed(0)} 亿${previous?` · 较前日 ${signedPct((value/previous-1)*100)}`:''}`;
}
const modules=computed(()=>{
 if(phase.value==='盘前计划')return ['events','forecast','boards','stocks'];
 if(['早盘观察','午后跟踪','午间回顾'].includes(phase.value))return ['boards','stocks','forecast','events'];
 if(phase.value==='晚间复盘')return ['boards','forecast','stocks','events'];
 if(phase.value==='休市')return ['events','boards','stocks','forecast'];
 return ['forecast','boards','stocks','events'];
});
let pulseSeq=0;
async function loadPulse(day:string,retry=false){
 const id=++pulseSeq;pulseBusy.value=true;
 const r=await apiClient.get<Pulse>(`/api/workbench/home/pulse?date=${day}${retry?'&retry=1':''}`);
 if(id!==pulseSeq)return;
 pulseBusy.value=false;pulseError.value=!r.ok||r.data.date!==day;
 pulse.value=r.ok&&r.data.date===day?r.data:null;
}
async function sessions(day:string,id:number){
 const [b,n,t]=await Promise.all([
  apiClient.get<{prev_open_date:string|null}>(`/api/workbench/index-board?date=${day}`),
  apiClient.get<{for_date:string}>(`/api/workbench/expectations/next-open?date=${day}`),
  apiClient.get<{items:{session_phase:string;formal:boolean;published:boolean;run_id:string}[]}>(`/api/workbench/analysis/sector/timeline?date=${day}`)
 ]);
 if(id!==seq)return;
 previous.value=b.ok?b.data.prev_open_date??'':'';next.value=n.ok?n.data.for_date??'':'';
 nextRun.value=next.value&&t.ok?[...t.data.items].reverse().find(r=>r.published&&r.formal&&r.session_phase==='postclose')?.run_id??'':'';
 plan.value=!!nextRun.value&&!selectedDay.value;
}
function jump(id:string){
 const target=document.getElementById(id);
 if(!target)return;
 target.tabIndex=-1;
 target.focus({preventScroll:true});
 target.scrollIntoView({block:'start'});
}
function updateClock(){
 if(document.hidden||loading.value)return;
 const before=phase.value;now.value=new Date();
 if(currentDay.value!==today('Asia/Shanghai').toString()||before!==phase.value){void load();return}
 if(!selectedDay.value&&data.value?.refresh_indices){void refreshIndices();if(!pulseBusy.value)void loadPulse(viewDay.value)}
}
</script>

<template>
  <div class="home" data-testid="home-cockpit">
    <div class="home-head">
      <div>
        <h1>市场驾驶舱 <span class="phase">{{phase}}</span></h1>
      </div>
      <div class="head-actions">
        <div class="date-actions">
          <UiDatePicker :model-value="viewDay" :max="currentDay" aria-label="驾驶舱日期" @update:model-value="selectDay" />
          <button v-if="selectedDay" class="btn small" type="button" @click="selectDay('')">回到今天</button>
        </div>
        <div v-if="news.label!=='未知'||newsError" class="news-actions">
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

    <div v-if="loading" class="skeleton-home" role="status" aria-label="正在读取驾驶舱" data-testid="home-skeleton">
        <div class="matrix">
          <div v-for="card in 4" :key="card" class="sk-index">
            <span class="hs-skeleton sk-line"></span>
            <span class="hs-skeleton sk-line head"></span>
            <span class="hs-skeleton sk-mini"></span>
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

        <section class="matrix" role="group" aria-label="四指数" data-testid="home-indices">
          <button v-for="row in data.indices" :key="row.code" type="button" class="index-card"
                  :disabled="!miniPaths(row).length" :class="{ active: chart && row.code === selected }" :aria-pressed="chart && row.code === selected"
                  :data-testid="`index-card-${row.code}`" @click="chart = selected!==row.code || !chart; selected=row.code">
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
            <span class="asof muted num">{{ priceLabel(row) }}{{row.freq ? ` · ${row.chart_provider==='tencent'?'腾讯 ':''}${row.freq}` : '' }}</span>
            <span v-if="indexAmount(row.code)" class="asof num">{{indexAmount(row.code)}}</span>
          </button>
        </section>
      <div v-if="(chart && mainPaths.length) || indicesError">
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

      </div>

      <div v-if="pulseError" class="block-error">市场广度读取失败 <button class="btn small" @click="loadPulse(viewDay)">重试</button></div>
      <div v-else-if="!pulse" role="status" class="muted">正在核对市场广度及量能…</div>
      <div v-else-if="!pulse.open || phase==='盘前计划'" class="card">{{phase==='休市'?'当日休市':phase==='盘前计划'?'尚未开盘，先看事件和交易计划。':'交易日历未确认'}} <button v-if="previous" class="btn small" @click="selectDay(previous)">回看 {{previous}}</button></div>
      <HomeBreadth v-else :pulse="pulse" :time="clockShort(pulse.as_of)" />
      <div v-if="pulse?.open && phase!=='盘前计划' && (pulse.up==null || !pulse.industries?.length || pulse.limit_up==null || pulse.limit_down==null || pulse.broken==null)" class="block-error" role="status">{{[pulse.up==null?'个股行情':'',!pulse.industries?.length?'行业行情':'',pulse.limit_up==null||pulse.limit_down==null||pulse.broken==null?'涨跌停或炸板':''].filter(Boolean).join('、')}}暂缺 <button class="btn small" :disabled="pulseBusy" @click="loadPulse(viewDay,true)">{{pulseBusy?'读取中…':'重试'}}</button></div>
      <nav class="highlights" aria-label="重点速览">
        <a href="#directions" @click.prevent="jump('directions')"><span>领涨行业</span><b v-if="lead">{{lead.name}} <em class="num">{{signedPct(lead.change_pct)}}</em></b><b v-else>板块强弱</b></a>
        <a href="#directions" @click.prevent="jump('directions')"><span>研究方向</span><b>{{highlights||'查看板块研究'}}</b></a>
        <a href="#ideas" @click.prevent="jump('ideas')"><span>重点个股</span><b>{{pickLabel||'查看名单'}} →</b></a>
        <a href="#stories" @click.prevent="jump('stories')"><span>市场消息</span><b>事件与商品 →</b></a>
      </nav>
      <div v-if="risks.length || sector?.later_failure || sectorError" class="card alerts" role="status">
        <strong>风险提醒</strong><span v-for="r in risks.slice(0,3)" :key="r">{{r}}</span><RouterLink v-if="risks.length>3" to="/pool">其余 {{risks.length-3}} 项 →</RouterLink>
        <a v-if="sector?.later_failure" :href="sector.later_failure.link">板块 #{{sector.later_failure.run_id}} 失败</a>
        <button v-if="sectorError" class="btn small" @click="load">板块读取失败，重试</button>
      </div>
      <template v-for="section in modules" :key="section">
        <HomeForecast v-if="section==='forecast'" :day="viewDay" :previous="previous" :phase="phase" :indices="data.indices" :refresh-key="refreshKey" />
        <template v-if="section==='boards'">
          <div v-if="nextRun" class="head-actions"><button class="btn small" :aria-pressed="!plan" @click="plan=false">当日关注 · {{viewDay}}</button><button class="btn small" :aria-pressed="plan" @click="plan=true">下期计划 · {{next}}</button></div>
          <HomeBoards id="directions" :run="sectorRun" :day="viewDay" :applies="plan?next:viewDay" :produced="plan?viewDay:sector?.produced_date??''" :message="sector?.message??''" :pulse="pulse" :loading="pulseBusy" :refresh-key="refreshKey" @highlight="highlights=$event" @pick-label="pickLabel=$event" />
        </template>
        <HomeStocks id="ideas" v-if="section==='stocks'" :day="viewDay" :historical="!!selectedDay" :sector-run="sectorRun" :refresh-key="refreshKey" :quote-key="pulse?.as_of" @risks="risks=$event" />
        <HomeEvents id="stories" v-if="section==='events'" :day="viewDay" :historical="!!selectedDay" :refresh-key="refreshKey" />
      </template>
        <section class="card daily hoverable" aria-label="研究进度" data-testid="home-daily">
          <div class="card-head">
            <h2>研究进度</h2>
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
  .date-actions { width:auto }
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
.matrix { display:grid; grid-template-columns:repeat(4, minmax(0,1fr)); gap:10px; align-content:start }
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

.phase{font-size:13px;color:var(--hs-accent-text);background:var(--hs-accent-soft);padding:4px 9px;border-radius:var(--hs-radius-inset);vertical-align:middle}
.home>*{min-width:0}.index-card:disabled{opacity:1;cursor:default}.index-top,.index-mid{width:100%;justify-content:space-between}.index-mid .price{font-size:23px}.index-mid .pct{font-size:15px}.index-top .name{font-weight:600;font-size:14px}.asof{font-size:12px}.daily-list{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:16px}.daily-row,.daily-row:first-child{border:0;padding:6px 0}.alerts{display:flex;flex-wrap:wrap;gap:12px;font-size:13px;color:var(--hs-status-warn);border-left:3px solid var(--hs-status-warn)}.head-actions [aria-pressed=true]{background:var(--hs-accent-soft);color:var(--hs-accent-text)}.block-error{color:var(--hs-status-danger)}
@media(max-width:950px){.matrix{grid-template-columns:repeat(2,minmax(0,1fr))}.daily-list{grid-template-columns:minmax(0,1fr);gap:6px}.index-mid .price{font-size:18px}.index-mid .pct{font-size:13px}.index-top .code{display:none}.index-card{padding:10px 9px}.index-mid{gap:3px;flex-wrap:wrap}.asof{font-size:11px}}
.highlights{display:grid;grid-template-columns:1.35fr 1.25fr 1fr 1fr;border:1px solid var(--hs-accent-border);background:var(--hs-accent-soft);border-radius:var(--hs-radius-panel)}.highlights a{display:flex;flex-wrap:wrap;gap:4px 10px;align-items:center;color:var(--hs-text-primary);padding:12px 14px;text-decoration:none;font-size:14px}.highlights span{font-size:12px;color:var(--hs-accent-text)}.highlights em{color:var(--hs-market-up);font-style:normal}.highlights a:hover{text-decoration:underline}.home [id]{scroll-margin-top:70px}@media(max-width:900px){.highlights{grid-template-columns:1fr 1fr}.highlights a{flex-direction:column;align-items:start;font-size:13px;padding:8px 10px}}
</style>
