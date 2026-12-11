<script setup lang="ts">
// 主题研究（/topics）：商品与行业双维度的盘后研究结论页。
// 口径见 specs/主题研究/评审说明.md 第 5 节：顶部当日汇总简报条 → 主题切换栏 + 操作区 → 主区上栏双图 → 下栏结论表，点行开三层抽屉。
// 只读展示已落库结论与本地行情；唯一写操作是手动触发主题任务（受理后打开全局执行抽屉）。
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { apiClient } from "../api/client";
import SideDrawer from "../components/SideDrawer.vue";
import TopicLineChart, { type LineSeries } from "../components/TopicLineChart.vue";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import { openMarketDrawer } from "../utils/market-drawer";
import { openTaskRunDrawer } from "../utils/task-run-drawer";
import {
  anchorLabel,
  formatBeijingMinute,
  formatPrice,
  formatScore,
  groupTopics,
  isRunActive,
  latestChangePct,
  mailBadge,
  markdownBlocks,
  maPositionText,
  normalizedPoints,
  parseFourDims,
  parseGaps,
  parseHighlights,
  parseMetrics,
  resistanceKindText,
  rrText,
  runStatusLabel,
  scoreBand,
  seriesToneClass,
  signedArrow,
  toneOf,
  unionDates,
  verdictLabel,
  verdictTone,
  type TopicListRow,
} from "../utils/topic-chart.js";

// ---------------------------------------------------------------------------
// 接口结构（对齐 backend/internal/api/workbench/topics.go）
// ---------------------------------------------------------------------------

interface ScorePoint {
  date: string;
  score: number;
}

interface VerdictRow {
  topic_code: string;
  symbol_code: string;
  symbol_name: string;
  trade_date: string;
  run_id: number;
  revision_no: number;
  close_price: number | null;
  ma_position: string;
  tech_score: number | null;
  recommend_score: number | null;
  verdict: string;
  rr_summary: string;
  summary_md: string;
  metrics: unknown;
  four_dims: unknown;
  data_gaps: string[] | null;
  tradable: boolean;
  anchor_type: string;
  anchor_note: string;
}

interface TopicSymbol {
  symbol_code: string;
  symbol_name: string;
  industry_code: string;
  anchor_type: string;
  anchor_note: string;
  tradable: boolean;
}

interface ScoreSeries {
  symbol_code: string;
  symbol_name: string;
  points: ScorePoint[];
}

interface TrendSeries {
  code: string;
  name: string;
  kind: "symbol" | "industry" | "commodity" | string;
  dates: string[];
  close: number[];
  base: number | null;
  norm: number[];
  tradable: boolean;
}

interface TopicListResponse {
  date: string;
  topics: TopicListRow[];
  digest: DigestView | null;
}

interface DigestView {
  trade_date: string;
  run_id: string;
  title: string;
  summary_md: string;
  highlights: unknown;
  missing_topics: unknown;
  mail_status: string;
  mail_error: string | null;
  mail_sent_at: string;
  updated_at: string;
}

interface TopicDetailResponse {
  topic_code: string;
  name: string;
  job_code: string;
  category: string;
  industry_index_code: string;
  commodity_codes: string[] | null;
  focus_prompt: string;
  date: string;
  available_dates: string[];
  symbols: TopicSymbol[];
  verdicts: VerdictRow[];
  run_id: string;
  run_status: string;
  score_history: ScorePoint[];
  score_series: ScoreSeries[];
  trends: TrendSeries[];
  gaps: string[];
}

interface RunAccept {
  run_id: string;
  job_code: string;
  topic_code: string;
  date: string;
  status: string;
  reused: boolean;
  run_table: string;
}

// ---------------------------------------------------------------------------
// 状态
// ---------------------------------------------------------------------------

const route = useRoute();
const router = useRouter();

function parseDateQuery(value: unknown): string {
  const s = typeof value === "string" ? value.trim() : "";
  return /^\d{4}-\d{2}-\d{2}$/.test(s) ? s : "";
}

function shanghaiToday(): string {
  return new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
}

const todayStr = ref(shanghaiToday());
// 空串表示「跟随接口返回的最新有结论日期」，用户手选日期后才固定
const pickedDate = ref(parseDateQuery(route.query.date));
const activeCode = ref(typeof route.query.code === "string" ? route.query.code.trim() : "");

const listLoading = ref(true);
const listError = ref<string | null>(null);
const listData = ref<TopicListResponse | null>(null);

const detailLoading = ref(false);
const detailError = ref<string | null>(null);
const detail = ref<TopicDetailResponse | null>(null);

const runningCode = ref("");
const runNotice = ref<{ tone: "ok" | "warn" | "danger"; text: string; runId?: string } | null>(null);

let listSeq = 0;
let detailSeq = 0;
let pollingTimer: ReturnType<typeof setInterval> | null = null;

// ---------------------------------------------------------------------------
// 取数
// ---------------------------------------------------------------------------

/** 主题列表不可用时的空分组兜底：只用于渲染骨架，不做假数据。 */
const topics = computed<TopicListRow[]>(() => listData.value?.topics ?? []);
const digest = computed<DigestView | null>(() => listData.value?.digest ?? null);
const groups = computed(() => groupTopics(topics.value));
const resolvedDate = computed(() => listData.value?.date ?? "");
const activeTopic = computed(() => topics.value.find((item) => item.topic_code === activeCode.value) ?? null);
const latestRunId = computed(() => detail.value?.run_id || activeTopic.value?.latest_run_id || "");
const runStatus = computed(() => detail.value?.run_status || activeTopic.value?.run_status || "");

async function fetchList(): Promise<void> {
  const seq = ++listSeq;
  if (!listData.value) listLoading.value = true;
  listError.value = null;
  const query = pickedDate.value ? `?date=${encodeURIComponent(pickedDate.value)}` : "";
  const res = await apiClient.get<TopicListResponse>(`/api/workbench/topics${query}`);
  if (seq !== listSeq) return;
  if (res.ok) {
    listData.value = res.data;
    // 首次进入或换过主题后失效时，落到第一个主题
    if (!activeCode.value && res.data.topics.length > 0) activeCode.value = res.data.topics[0]!.topic_code;
  } else {
    listError.value = res.message;
  }
  listLoading.value = false;
}

async function fetchDetail(): Promise<void> {
  if (!activeCode.value) {
    detail.value = null;
    return;
  }
  const seq = ++detailSeq;
  detailLoading.value = true;
  detailError.value = null;
  const query = pickedDate.value ? `?date=${encodeURIComponent(pickedDate.value)}` : "";
  const res = await apiClient.get<TopicDetailResponse>(
    `/api/workbench/topics/${encodeURIComponent(activeCode.value)}${query}`,
  );
  if (seq !== detailSeq) return;
  if (res.ok) {
    detail.value = res.data;
  } else {
    detailError.value = res.message;
    detail.value = null;
  }
  detailLoading.value = false;
}

function syncUrlQuery(): void {
  const next: Record<string, string> = {};
  if (activeCode.value) next.code = activeCode.value;
  if (pickedDate.value) next.date = pickedDate.value;
  const sameCode = (route.query.code ?? "") === (next.code ?? "");
  const sameDate = (route.query.date ?? "") === (next.date ?? "");
  if (sameCode && sameDate) return;
  void router.replace({ query: next });
}

function selectTopic(code: string): void {
  if (activeCode.value === code) return;
  activeCode.value = code;
  selectedRow.value = null;
  runNotice.value = null;
  syncUrlQuery();
  void fetchDetail();
}

function changeDate(value: string): void {
  pickedDate.value = value;
  selectedRow.value = null;
  syncUrlQuery();
  void fetchList().then(() => fetchDetail());
}

function resetToLatest(): void {
  pickedDate.value = "";
  selectedRow.value = null;
  syncUrlQuery();
  void fetchList().then(() => fetchDetail());
}

onMounted(async () => {
  await fetchList();
  syncUrlQuery();
  await fetchDetail();
});

onBeforeUnmount(() => stopPolling());

// ---------------------------------------------------------------------------
// 手动触发
// ---------------------------------------------------------------------------

/** 受理后在途轮询：主题任务跑完自动重读，用户不必手动刷新。 */
function startPolling(): void {
  stopPolling();
  let ticks = 0;
  pollingTimer = setInterval(() => {
    ticks += 1;
    if (ticks > 60) {
      stopPolling();
      return;
    }
    void fetchList().then(() => {
      const stillActive = topics.value.some((item) => isRunActive(item.run_status));
      if (!stillActive) {
        stopPolling();
        runningCode.value = "";
        void fetchDetail();
      }
    });
  }, 15000);
}

function stopPolling(): void {
  if (pollingTimer) clearInterval(pollingTimer);
  pollingTimer = null;
}

async function triggerRun(): Promise<void> {
  const code = activeCode.value;
  if (!code || runningCode.value) return;
  runningCode.value = code;
  runNotice.value = null;
  const body = pickedDate.value ? { date: pickedDate.value } : {};
  const res = await apiClient.post<RunAccept>(`/api/workbench/topics/${encodeURIComponent(code)}/run`, body);
  runningCode.value = "";
  if (!res.ok) {
    runNotice.value = {
      tone: res.code === "EXECUTOR_NOT_CONFIGURED" ? "warn" : "danger",
      text: `未能受理：${res.message}`,
    };
    return;
  }
  const runId = String(res.data.run_id || "").trim();
  runNotice.value = {
    tone: "ok",
    text: res.data.reused
      ? `已复用运行 #${runId}，未重复调用模型`
      : `已受理运行 #${runId}，后台开始执行`,
    runId,
  };
  startPolling();
  void fetchList();
}

function openRun(runId: string | number | null | undefined): void {
  if (!runId) return;
  openTaskRunDrawer({ runId, kind: "agent" });
}

// ---------------------------------------------------------------------------
// 结论表
// ---------------------------------------------------------------------------

const symbolByCode = computed(() => {
  const map = new Map<string, TopicSymbol>();
  for (const symbol of detail.value?.symbols ?? []) map.set(symbol.symbol_code, symbol);
  return map;
});

const verdictRows = computed<VerdictRow[]>(() => {
  const rows = detail.value?.verdicts ?? [];
  // 结论按推荐度从高到低排，缺推荐度的排后面；同分保持接口顺序
  return [...rows].sort((a, b) => (b.recommend_score ?? -1) - (a.recommend_score ?? -1));
});

const verdictTotal = computed(() => detail.value?.verdicts?.length ?? 0);

const selectedRow = ref<VerdictRow | null>(null);

function rowKey(row: VerdictRow): string {
  return `${row.topic_code}:${row.symbol_code}`;
}

function openRow(row: VerdictRow): void {
  selectedRow.value = row;
}

function closeRow(): void {
  selectedRow.value = null;
}

function viewMarket(row: VerdictRow): void {
  openMarketDrawer({ code: row.symbol_code, name: row.symbol_name || row.symbol_code, kind: row.symbol_code.endsWith(".TI") ? "index" : "stock" });
}

// ---------------------------------------------------------------------------
// 上栏双图
// ---------------------------------------------------------------------------

const trends = computed<TrendSeries[]>(() => detail.value?.trends ?? []);
const trendDates = computed(() => unionDates(trends.value));
const hasTrends = computed(() => trends.value.length > 0 && trendDates.value.length > 0);

const trendSeries = computed<LineSeries[]>(() => {
  const dates = trendDates.value;
  return trends.value.map((item, index) => ({
    key: item.code,
    label: item.name || item.code,
    values: normalizedPoints(dates, item.dates, item.close),
    toneClass: item.kind === "commodity" ? "series-d" : item.kind === "industry" ? "series-f" : seriesToneClass(index),
  }));
});

interface TrendLegend {
  key: string;
  label: string;
  code: string;
  kind: string;
  toneClass: string;
  change: number | null;
  changeText: string;
  tone: "up" | "down" | "flat";
  tradable: boolean;
}

const trendLegend = computed<TrendLegend[]>(() => trends.value.map((item, index) => {
  const change = latestChangePct(item.close);
  return {
    key: item.code,
    label: item.name || item.code,
    code: item.code,
    kind: item.kind,
    toneClass: item.kind === "commodity" ? "series-d" : item.kind === "industry" ? "series-f" : seriesToneClass(index),
    change,
    changeText: signedArrow(change),
    tone: toneOf(change),
    tradable: item.tradable,
  };
}));

/** 推荐度折线：把各标的历史序列与主题最高分对齐到同一日期轴；不画主题最高分（与个股重复）。 */
const scoreDates = computed(() => {
  const union = new Set<string>();
  for (const item of detail.value?.score_series ?? []) {
    if (!item.symbol_code) continue;
    for (const point of item.points) union.add(point.date);
  }
  return [...union].sort();
});

const hasScoreHistory = computed(() => scoreDates.value.length > 0);

const scoreSeries = computed<LineSeries[]>(() => {
  const dates = scoreDates.value;
  const list = (detail.value?.score_series ?? []).filter((item) => item.symbol_code);
  return list.map((item, index) => {
    const byDate = new Map(item.points.map((point) => [point.date, point.score]));
    return {
      key: item.symbol_code,
      label: item.symbol_name || item.symbol_code,
      values: dates.map((date) => (byDate.has(date) ? byDate.get(date)! : null)),
      toneClass: seriesToneClass(index),
    };
  });
});

const scoreLegend = computed(() => (detail.value?.score_series ?? [])
  .map((item, index) => ({ item, index }))
  .filter(({ item }) => item.symbol_code)
  .map(({ item, index }) => {
    const last = item.points[item.points.length - 1];
    return {
      key: item.symbol_code,
      label: item.symbol_name || item.symbol_code,
      toneClass: seriesToneClass(index),
      latest: last ? formatScore(last.score) : "—",
    };
  }));

const scoreTick = (value: number) => String(Math.round(value));

// ---------------------------------------------------------------------------
// 简报条
// ---------------------------------------------------------------------------

const digestBadge = computed(() => mailBadge(digest.value?.mail_status));
const digestHighlights = computed(() => parseHighlights(digest.value?.highlights));
const digestMissing = computed(() => parseGaps(digest.value?.missing_topics));
const digestBrief = computed(() => {
  const text = digest.value?.summary_md ?? "";
  const blocks = markdownBlocks(text);
  return blocks
    .filter((block) => block.kind !== "heading")
    .slice(0, 3)
    .map((block) => block.text)
    .join(" ");
});
const digestExpanded = ref(false);

function toggleDigest(): void {
  digestExpanded.value = !digestExpanded.value;
}

// ---------------------------------------------------------------------------
// 抽屉内容
// ---------------------------------------------------------------------------

const drawerOpen = computed(() => selectedRow.value !== null);
const drawerRow = computed<VerdictRow | null>(() => selectedRow.value);
const drawerSymbol = computed<TopicSymbol | null>(() => {
  const row = selectedRow.value;
  return row ? symbolByCode.value.get(row.symbol_code) ?? null : null;
});
const drawerDims = computed(() => parseFourDims(drawerRow.value?.four_dims));
const drawerGaps = computed(() => parseGaps(drawerRow.value?.data_gaps));
const drawerMetrics = computed(() => parseMetrics(drawerRow.value?.metrics));
const drawerSummary = computed(() => markdownBlocks(drawerRow.value?.summary_md));
const drawerVerdictTone = computed(() => verdictTone(drawerRow.value?.verdict ?? ""));

function dimReadingText(dims: ReturnType<typeof parseFourDims>, key: string): string {
  return dims.find((dim) => dim.key === key)?.reading ?? "";
}

function openDrawerRun(): void {
  const runId = drawerRow.value?.run_id;
  if (runId) openRun(runId);
}
</script>

<template>
  <div class="topics-page">
    <!-- 1. 当日汇总简报条 -->
    <section class="tp-digest" :class="{ 'is-empty': !digest }" aria-label="当日汇总简报">
      <template v-if="listLoading && !digest">
        <div class="tp-digest-head">
          <span class="hs-skeleton is-inline" style="width: 9em"></span>
          <span class="hs-skeleton is-inline" style="width: 5em"></span>
        </div>
        <div class="hs-skeleton is-line" style="width: 100%"></div>
        <div class="hs-skeleton is-line" style="width: 70%"></div>
      </template>

      <template v-else-if="digest">
        <header class="tp-digest-head">
          <div class="tp-digest-title">
            <span class="tp-digest-mark" aria-hidden="true"></span>
            <h1 class="tp-digest-name">{{ digest.title || `主题研究晚间汇总 · ${digest.trade_date}` }}</h1>
            <span class="tp-pill" :class="`tone-${digestBadge.tone}`">{{ digestBadge.label }}</span>
            <span v-if="digest.missing_topics && digestMissing.length" class="tp-pill tone-warn">
              缺项 {{ digestMissing.length }}
            </span>
          </div>
          <div class="tp-digest-actions">
            <span class="tp-digest-meta num">交易日 {{ digest.trade_date }}</span>
            <button
              v-if="digest.run_id"
              type="button"
              class="tp-run-link num"
              :aria-label="`打开汇总运行 #${digest.run_id}`"
              @click="openRun(digest.run_id)"
            >运行 #{{ digest.run_id }}</button>
            <button type="button" class="tp-btn" @click="toggleDigest">{{ digestExpanded ? "收起" : "展开" }}</button>
          </div>
        </header>
        <p class="tp-digest-brief">{{ digestBrief || "当日汇总已生成，展开查看完整结论。" }}</p>
        <div v-if="digestExpanded" class="tp-digest-extra">
          <div v-if="digestHighlights.length" class="tp-digest-block">
            <h2 class="tp-mini-title">当日要点</h2>
            <ul class="tp-bullets">
              <li v-for="(item, idx) in digestHighlights" :key="idx">{{ item }}</li>
            </ul>
          </div>
          <div v-if="digestMissing.length" class="tp-digest-block">
            <h2 class="tp-mini-title">缺项提醒</h2>
            <ul class="tp-bullets">
              <li v-for="(item, idx) in digestMissing" :key="idx">{{ item }}</li>
            </ul>
          </div>
          <p v-if="digest.mail_error" class="tp-digest-error">邮件错误：{{ digest.mail_error }}</p>
          <p v-if="digest.mail_sent_at" class="tp-digest-foot num">邮件发送于 {{ formatBeijingMinute(digest.mail_sent_at) }}</p>
        </div>
      </template>

      <template v-else>
        <header class="tp-digest-head">
          <div class="tp-digest-title">
            <span class="tp-digest-mark is-idle" aria-hidden="true"></span>
            <h1 class="tp-digest-name">当日汇总简报待生成</h1>
            <span class="tp-pill tone-muted">待执行</span>
          </div>
          <div class="tp-digest-actions">
            <span class="tp-digest-meta num">交易日 {{ resolvedDate || todayStr }}</span>
          </div>
        </header>
        <p class="tp-digest-brief">
          交易日 20:00 起 5 个主题任务并行执行，全部到达终态后自动汇合并发送邮件；21:00 兜底强制汇总。
          今日尚无汇总记录，可先在下方手动触发单个主题。
        </p>
      </template>
    </section>

    <!-- 列表级错误：单条提示 + 重试，不拖垮下方已取到的模块 -->
    <div v-if="listError" class="tp-error" role="alert">
      <span class="tp-error-tag">读取失败</span>
      <span class="tp-error-text">{{ listError }}</span>
      <button type="button" class="tp-btn" @click="fetchList().then(() => fetchDetail())">重试</button>
    </div>

    <!-- 2. 主题切换栏 + 操作区 -->
    <section class="tp-toolbar" aria-label="主题切换与操作">
      <div v-if="listLoading && topics.length === 0" class="tp-groups">
        <div v-for="i in 5" :key="i" class="hs-skeleton is-block tp-group-skeleton"></div>
      </div>

      <div v-else-if="groups.length" class="tp-groups">
        <div v-for="group in groups" :key="group.key" class="tp-group">
          <span class="tp-group-label">{{ group.label }}</span>
          <div class="tp-group-items" role="tablist" :aria-label="group.label">
            <button
              v-for="topic in group.topics"
              :key="topic.topic_code"
              type="button"
              role="tab"
              class="tp-topic"
              :aria-selected="activeCode === topic.topic_code"
              :class="{ active: activeCode === topic.topic_code }"
              @click="selectTopic(topic.topic_code)"
            >
              <span v-if="isRunActive(topic.run_status)" class="tp-dot" aria-label="任务在途"></span>
              <span class="tp-topic-name">{{ group.topics.length > 1 ? topic.name : "本主题" }}</span>
              <span v-if="topic.top_score !== null" class="tp-topic-score num" :class="`band-${scoreBand(topic.top_score)}`">
                进场 {{ formatScore(topic.top_score) }}
              </span>
              <span v-else class="tp-topic-score is-empty">无结论</span>
            </button>
          </div>
        </div>
      </div>

      <div v-else class="tp-groups-empty">
        <p class="tp-empty-title">主题配置尚未加载</p>
        <p class="tp-empty-desc">8 个主题由后端种子写入，请确认服务已启动或重试读取。</p>
      </div>

      <div class="tp-actions">
        <div class="tp-date-nav">
          <UiDatePicker
            :model-value="pickedDate || resolvedDate || todayStr"
            :max="todayStr"
            aria-label="选择历史有结论的日期"
            @update:model-value="changeDate"
          />
          <button v-if="pickedDate" type="button" class="tp-btn" @click="resetToLatest">回到最新</button>
        </div>
        <button
          type="button"
          class="tp-btn tp-btn-primary"
          :disabled="!activeCode || Boolean(runningCode)"
          @click="triggerRun"
        >
          {{ runningCode ? "提交中…" : "立即研究" }}
        </button>
      </div>
    </section>

    <!-- 触发结果反馈 -->
    <div v-if="runNotice" class="tp-notice" :class="`tone-${runNotice.tone}`" role="status">
      <span class="tp-notice-tag">{{ runNotice.tone === "ok" ? "已受理" : runNotice.tone === "warn" ? "未配置" : "失败" }}</span>
      <span class="tp-notice-text">{{ runNotice.text }}</span>
      <button v-if="runNotice.runId" type="button" class="tp-run-link num" @click="openRun(runNotice.runId)">
        查看执行 #{{ runNotice.runId }}
      </button>
    </div>

    <!-- 3. 主区上栏：双图 -->
    <section class="tp-charts">
      <!-- 左：标的与商品/行业归一化走势对比 -->
      <article class="tp-panel">
        <header class="tp-panel-head">
          <div>
            <h2 class="tp-panel-title">走势对比</h2>
            <p class="tp-panel-sub num">近 60 个交易日 · 起点归一化为 0% · 截至 {{ resolvedDate || "—" }} 收盘</p>
          </div>
        </header>

        <div v-if="detailLoading && !detail" class="hs-skeleton is-panel" style="height: 196px"></div>

        <div v-else-if="detailError" class="tp-state" role="alert">
          <p class="tp-state-title is-danger">走势读取失败</p>
          <p class="tp-state-desc">{{ detailError }}</p>
          <button type="button" class="tp-btn" @click="fetchDetail">重试</button>
        </div>

        <template v-else-if="hasTrends">
          <TopicLineChart
            :series="trendSeries"
            :dates="trendDates"
            :format-tick="(v: number) => `${v.toFixed(1)}%`"
            :height="190"
            label="标的与商品或行业归一化收盘走势对比"
          />
          <ul class="tp-legend">
            <li v-for="item in trendLegend" :key="item.key" class="tp-legend-item">
              <span class="tp-legend-swatch" :class="item.toneClass" aria-hidden="true"></span>
              <span class="tp-legend-label">{{ item.label }}</span>
              <span class="tp-legend-code hs-code num">{{ item.code }}</span>
              <span class="tp-legend-kind">{{ item.kind === "commodity" ? "商品" : item.kind === "industry" ? "行业" : "标的" }}</span>
              <span v-if="!item.tradable" class="tp-micro-tag tone-warn">不可交易</span>
              <span class="tp-legend-change num" :class="`tone-${item.tone}`">{{ item.changeText }}</span>
            </li>
          </ul>
          <p v-if="detail?.gaps && detail.gaps.length" class="tp-chart-gaps">
            走势缺项：{{ detail.gaps.join("；") }}
          </p>
        </template>

        <div v-else class="tp-state">
          <p class="tp-state-title">{{ detail?.date ? "该日期没有可用的走势序列" : "该主题还没有任何结论日期" }}</p>
          <p class="tp-state-desc">
            走势取自本地行情库的近 60 个交易日收盘；主题尚未跑出结论或当日标的与行业均无可信日线时为空。
          </p>
          <button v-if="activeCode" type="button" class="tp-btn" :disabled="Boolean(runningCode)" @click="triggerRun">立即研究</button>
        </div>
      </article>

      <!-- 右：进场推荐度历史折线 -->
      <article class="tp-panel">
        <header class="tp-panel-head">
          <div>
            <h2 class="tp-panel-title">进场推荐度</h2>
            <p class="tp-panel-sub num">1–100 分 · 纵轴固定 0–100 · 上线后逐日累积</p>
          </div>
        </header>

        <div v-if="detailLoading && !detail" class="hs-skeleton is-panel" style="height: 196px"></div>

        <div v-else-if="detailError" class="tp-state" role="alert">
          <p class="tp-state-title is-danger">推荐度读取失败</p>
          <p class="tp-state-desc">{{ detailError }}</p>
          <button type="button" class="tp-btn" @click="fetchDetail">重试</button>
        </div>

        <template v-else-if="hasScoreHistory">
          <TopicLineChart
            :series="scoreSeries"
            :dates="scoreDates"
            :fixed-range="{ min: 0, max: 100 }"
            :format-tick="scoreTick"
            :height="190"
            label="各标的进场推荐度历史折线"
          />
          <ul class="tp-legend">
            <li v-for="item in scoreLegend" :key="item.key" class="tp-legend-item">
              <span class="tp-legend-swatch" :class="item.toneClass" aria-hidden="true"></span>
              <span class="tp-legend-label">{{ item.label }}</span>
              <span class="tp-legend-change num">最新 {{ item.latest }}</span>
            </li>
          </ul>
        </template>

        <div v-else class="tp-state">
          <p class="tp-state-title">上线后首次执行将开始累积推荐度曲线</p>
          <p class="tp-state-desc">推荐度由主题研究员按四面证据综合给出，每日一条；历史按交易日自然累积，不导入旧数据。</p>
          <button v-if="activeCode" type="button" class="tp-btn" :disabled="Boolean(runningCode)" @click="triggerRun">立即研究</button>
        </div>
      </article>
    </section>

    <!-- 4. 主区下栏：每日结论表 -->
    <section class="tp-panel tp-table-panel">
      <header class="tp-panel-head">
        <div>
          <h2 class="tp-panel-title">{{ activeTopic?.name || "主题" }} · 每日结论</h2>
          <p class="tp-panel-sub num">
            交易日 {{ detail?.date || resolvedDate || "—" }} · {{ verdictTotal }} 只标的 · 状态 {{ runStatusLabel(runStatus) }}
            <template v-if="latestRunId"> · </template>
          </p>
        </div>
        <div class="tp-panel-actions">
          <button v-if="latestRunId" type="button" class="tp-run-link num" @click="openRun(latestRunId)">运行 #{{ latestRunId }}</button>
        </div>
      </header>

      <div v-if="detailLoading && !detail" class="tp-table-skeleton">
        <div v-for="i in 5" :key="i" class="hs-skeleton is-line"></div>
      </div>

      <div v-else-if="detailError" class="tp-state" role="alert">
        <p class="tp-state-title is-danger">结论读取失败</p>
        <p class="tp-state-desc">{{ detailError }}</p>
        <button type="button" class="tp-btn" @click="fetchDetail">重试</button>
      </div>

      <div v-else-if="verdictRows.length === 0" class="tp-state">
        <p class="tp-state-title">该主题{{ detail?.date ? `在 ${detail.date}` : "" }}暂无结论</p>
        <p class="tp-state-desc">
          主题研究自上线日起自然累积：交易日 20:00 由定时任务跑批产出，也可点「立即研究」手动触发当日研究。
        </p>
        <div class="tp-state-actions">
          <button v-if="activeCode" type="button" class="tp-btn tp-btn-primary" :disabled="Boolean(runningCode)" @click="triggerRun">
            {{ runningCode ? "提交中…" : "立即研究" }}
          </button>
          <button v-if="pickedDate" type="button" class="tp-btn" @click="resetToLatest">回到最新有结论日期</button>
        </div>
      </div>

      <div v-else class="tp-table-wrap">
        <table class="tp-table">
          <thead>
            <tr>
              <th scope="col">标的</th>
              <th scope="col" class="align-right">当前价</th>
              <th scope="col" class="align-right">进场推荐度</th>
              <th scope="col">均线位置</th>
              <th scope="col">盈亏比</th>
              <th scope="col" class="col-wide">四面读数</th>
              <th scope="col">结论</th>
              <th scope="col" class="align-right">行情</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="row in verdictRows"
              :key="rowKey(row)"
              class="tp-row"
              :class="{ 'is-open': selectedRow && rowKey(selectedRow) === rowKey(row) }"
              tabindex="0"
              role="button"
              :aria-label="`查看 ${row.symbol_name || row.symbol_code} 详细结论`"
              @click="openRow(row)"
              @keydown.enter.prevent="openRow(row)"
              @keydown.space.prevent="openRow(row)"
            >
              <td>
                <div class="tp-symbol">
                  <span class="tp-symbol-name">{{ row.symbol_name || row.symbol_code }}</span>
                  <span class="tp-symbol-code hs-code num">{{ row.symbol_code }}</span>
                </div>
                <div class="tp-symbol-tags">
                  <span class="tp-micro-tag tone-accent">{{ anchorLabel(row.anchor_type) }}</span>
                  <span v-if="!row.tradable" class="tp-micro-tag tone-warn">不可交易 · 仅观察</span>
                </div>
              </td>
              <td class="align-right num">{{ formatPrice(row.close_price) }}</td>
              <td class="align-right">
                <span class="tp-score num" :class="`band-${scoreBand(row.recommend_score)}`">{{ formatScore(row.recommend_score) }}</span>
              </td>
              <td class="tp-cell-text">{{ maPositionText(row.ma_position) }}</td>
              <td class="tp-cell-text tp-rr" :title="row.rr_summary || ''">{{ rrText(row.rr_summary) }}</td>
              <td class="tp-cell-text col-wide">
                <span class="tp-dim-chips">
                  <span
                    v-for="dim in parseFourDims(row.four_dims)"
                    :key="dim.key"
                    class="tp-dim-chip"
                    :class="{ 'is-missing': !dim.reading }"
                    :title="dim.reading || '该面未提交读数'"
                  >{{ dim.label }}</span>
                </span>
                <span class="tp-dim-brief">{{ dimReadingText(parseFourDims(row.four_dims), 'fundamental') || "—" }}</span>
              </td>
              <td>
                <span class="tp-verdict" :class="`tone-${verdictTone(row.verdict)}`">{{ verdictLabel(row.verdict) }}</span>
              </td>
              <td class="align-right tp-cell-action">
                <button type="button" class="tp-btn tp-btn-ghost tp-nowrap" @click.stop="viewMarket(row)">查看行情</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <!-- 5. 三层详情抽屉 -->
    <SideDrawer
      v-if="drawerOpen && drawerRow"
      :title="drawerRow.symbol_name || drawerRow.symbol_code"
      :subtitle="drawerRow.symbol_code"
      @close="closeRow"
    >
      <template #meta>
        <span class="tp-verdict" :class="`tone-${drawerVerdictTone}`">{{ verdictLabel(drawerRow.verdict) }}</span>
        <span class="tp-pill tone-muted num">推荐度 {{ formatScore(drawerRow.recommend_score) }}</span>
        <span v-if="!drawerRow.tradable" class="tp-micro-tag tone-warn">不可交易 · 仅观察</span>
      </template>

      <div class="hs-tiers">
        <!-- 第一层：结论 -->
        <section class="hs-tier">
          <h3 class="hs-tier-title">结论</h3>
          <p class="hs-lead">
            {{ verdictLabel(drawerRow.verdict) }} · 进场推荐度 {{ formatScore(drawerRow.recommend_score) }} / 100
          </p>
          <div class="hs-metrics">
            <div class="hs-metric">
              <small>当前价</small>
              <b class="num">{{ formatPrice(drawerRow.close_price) }}</b>
            </div>
            <div class="hs-metric">
              <small>均线位置</small>
              <b>{{ maPositionText(drawerRow.ma_position) }}</b>
            </div>
            <div class="hs-metric">
              <small>锚定</small>
              <b>{{ anchorLabel(drawerRow.anchor_type) }}</b>
            </div>
            <div class="hs-metric">
              <small>交易日</small>
              <b class="num">{{ drawerRow.trade_date }}</b>
            </div>
          </div>
          <p v-if="drawerSymbol?.anchor_note" class="hs-note">{{ drawerSymbol.anchor_note }}</p>
          <div v-if="drawerSummary.length" class="tp-md">
            <template v-for="(block, idx) in drawerSummary" :key="idx">
              <p v-if="block.kind === 'heading'" class="tp-md-heading">{{ block.text }}</p>
              <p v-else-if="block.kind === 'bullet'" class="tp-md-bullet">· {{ block.text }}</p>
              <p v-else class="hs-body-text">{{ block.text }}</p>
            </template>
          </div>
          <p v-else class="hs-body-text">该标的当次结论没有正文摘要。</p>
        </section>

        <!-- 第二层：四面证据 -->
        <section class="hs-tier">
          <h3 class="hs-tier-title">四面证据</h3>
          <div class="tp-dims">
            <article v-for="dim in drawerDims" :key="dim.key" class="tp-dim-card">
              <header class="tp-dim-head">
                <h4>{{ dim.label }}</h4>
                <span v-if="!dim.reading" class="tp-micro-tag tone-warn">未提交读数</span>
              </header>
              <p class="hs-body-text">{{ dim.reading || "该面本次提交缺读数，按缺项处理，不做推断。" }}</p>
              <ul v-if="dim.evidence.length" class="tp-bullets">
                <li v-for="(item, idx) in dim.evidence" :key="idx">{{ item }}</li>
              </ul>
            </article>
          </div>
          <div v-if="drawerGaps.length" class="tp-gaps">
            <h4 class="tp-mini-title">数据缺项（{{ drawerGaps.length }}）</h4>
            <ul class="tp-bullets">
              <li v-for="(item, idx) in drawerGaps" :key="idx">{{ item }}</li>
            </ul>
          </div>
          <p v-else class="hs-note">本次提交未记录数据缺项。</p>
        </section>

        <!-- 第三层：技术观测与溯源 -->
        <section class="hs-tier">
          <h3 class="hs-tier-title">技术观测与溯源</h3>
          <div class="hs-metrics">
            <div class="hs-metric">
              <small>技术趋势分</small>
              <b class="num">{{ formatScore(drawerRow.tech_score) }}</b>
            </div>
            <div class="hs-metric">
              <small>MA20 / MA60</small>
              <b class="num">{{ drawerMetrics.ma20 }} / {{ drawerMetrics.ma60 }}</b>
            </div>
            <div class="hs-metric">
              <small>ATR14</small>
              <b class="num">{{ drawerMetrics.atr14 }}</b>
            </div>
            <div class="hs-metric">
              <small>20 日高 / 低</small>
              <b class="num">{{ drawerMetrics.high20 }} / {{ drawerMetrics.low20 }}</b>
            </div>
            <div class="hs-metric">
              <small>量能倍数</small>
              <b class="num">{{ drawerMetrics.volumeRatio }}</b>
            </div>
          </div>
          <p class="hs-note">技术趋势分由 Go 硬算（0–100），仅作短期技术观察，不单独作为入场门禁。</p>

          <div class="tp-resistance">
            <h4 class="tp-mini-title">强压力位</h4>
            <p class="hs-body-text">
              <span class="num tp-res-price">{{ drawerMetrics.resistance }}</span>
              <span class="tp-res-kind"> · {{ resistanceKindText(drawerMetrics.resistanceKind) }}</span>
            </p>
            <p v-if="drawerMetrics.targetOpen" class="hs-note">目标开放：当前上方没有确认过的强压力位。</p>
            <p v-if="drawerMetrics.overRange" class="hs-note">超量程提示：目标距离当前价超过 25%，盈亏比需按支撑档位分开看。</p>
            <p v-if="drawerMetrics.resonance" class="hs-note">压力位与连续放量密集区中枢共振，压制强度较高。</p>
          </div>

          <div v-if="drawerMetrics.supports.length" class="tp-supports">
            <h4 class="tp-mini-title">多档参考支撑与扣费盈亏比</h4>
            <table class="tp-mini-table">
              <thead>
                <tr>
                  <th scope="col">支撑</th>
                  <th scope="col" class="align-right">价格</th>
                  <th scope="col" class="align-right">盈亏比</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(support, idx) in drawerMetrics.supports" :key="idx">
                  <td>{{ support.label }}</td>
                  <td class="align-right num">{{ support.price }}</td>
                  <td class="align-right num">{{ support.rr }}</td>
                </tr>
              </tbody>
            </table>
            <p class="hs-note">盈亏比按买 15bp、卖 20bp 扣费计算；目标只取强压力位，MA 与震荡高低点只作观察位。</p>
          </div>
          <p v-else-if="drawerRow.rr_summary" class="hs-body-text">盈亏比摘要：{{ drawerRow.rr_summary }}</p>

          <div class="tp-trace">
            <p class="hs-evidence num">
              交易日 {{ drawerRow.trade_date }} · 修订 r{{ drawerRow.revision_no }} · 行情截至收盘
            </p>
            <button v-if="drawerRow.run_id" type="button" class="tp-run-link num" @click="openDrawerRun">
              运行 #{{ drawerRow.run_id }}
            </button>
            <span v-else class="hs-evidence">本次结论未关联运行号</span>
          </div>
        </section>
      </div>

      <template #footer>
        <button type="button" class="tp-btn" @click="viewMarket(drawerRow)">查看行情</button>
        <button type="button" class="tp-btn" @click="closeRow">关闭</button>
      </template>
    </SideDrawer>
  </div>
</template>

<style scoped>
.topics-page { display: grid; gap: 12px; }

/* ---- 通用按钮与胶囊 ---- */
.tp-btn {
  height: 32px;
  padding: 0 11px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-surface);
  color: var(--hs-text-primary);
  font: inherit;
  font-size: 12.5px;
  cursor: pointer;
  transition: background-color var(--hs-dur-fast) var(--hs-ease-out), border-color var(--hs-dur-fast) var(--hs-ease-out);
}
.tp-btn:hover:not(:disabled) { background: var(--hs-bg-surface-hover); border-color: var(--hs-border-strong); }
.tp-btn:disabled { opacity: 0.45; cursor: not-allowed; }
.tp-btn-primary { background: var(--hs-accent); border-color: var(--hs-accent); color: var(--hs-on-accent); font-weight: 600; }
.tp-btn-primary:hover:not(:disabled) { background: var(--hs-accent); border-color: var(--hs-accent); opacity: 0.92; }
.tp-btn-ghost { background: transparent; border-color: var(--hs-border-subtle); color: var(--hs-text-secondary); }

.tp-pill {
  display: inline-flex;
  align-items: center;
  height: 22px;
  padding: 0 8px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  white-space: nowrap;
}
.tp-pill.tone-ok { background: var(--hs-ok-soft); color: var(--hs-status-ok); }
.tp-pill.tone-warn { background: var(--hs-warn-soft); color: var(--hs-status-warn); }
.tp-pill.tone-danger { background: var(--hs-danger-soft); color: var(--hs-status-danger); }
.tp-pill.tone-muted { background: var(--hs-bg-inset); color: var(--hs-text-muted); }

.tp-micro-tag {
  display: inline-flex;
  align-items: center;
  height: 17px;
  padding: 0 5px;
  border-radius: 4px;
  font-size: 10.5px;
  font-weight: 600;
  white-space: nowrap;
}
.tp-micro-tag.tone-warn { background: var(--hs-warn-soft); color: var(--hs-status-warn); }
.tp-micro-tag.tone-accent { background: var(--hs-accent-soft); color: var(--hs-accent-text); }

.tp-run-link {
  border: 1px solid var(--hs-accent-border);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
  font: inherit;
  font-size: 11.5px;
  font-weight: 600;
  padding: 3px 8px;
  cursor: pointer;
  font-variant-numeric: tabular-nums;
}
.tp-run-link:hover { border-color: var(--hs-accent); }

/* ---- 1. 简报条 ---- */
.tp-digest {
  display: grid;
  gap: 8px;
  padding: 14px 16px;
  border: 1px solid var(--hs-accent-border);
  border-radius: var(--hs-radius-panel);
  background: var(--hs-bg-surface);
  box-shadow: var(--hs-shadow);
}
.tp-digest.is-empty { border-color: var(--hs-border-subtle); }
.tp-digest-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.tp-digest-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; min-width: 0; }
.tp-digest-mark { width: 7px; height: 7px; border-radius: 999px; background: var(--hs-accent); box-shadow: 0 0 0 3px var(--hs-accent-soft); flex: none; }
.tp-digest-mark.is-idle { background: var(--hs-text-muted); box-shadow: none; }
.tp-digest-name { margin: 0; font-size: 15px; font-weight: 700; letter-spacing: -0.01em; color: var(--hs-text-primary); }
.tp-digest-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.tp-digest-meta { font-size: 12px; color: var(--hs-text-muted); }
.tp-digest-brief { margin: 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); }
.tp-digest-extra { display: grid; gap: 8px; padding-top: 8px; border-top: 1px solid var(--hs-border-subtle); }
.tp-digest-block { display: grid; gap: 4px; }
.tp-digest-error { margin: 0; font-size: 12.5px; color: var(--hs-status-danger); }
.tp-digest-foot { margin: 0; font-size: 11.5px; color: var(--hs-text-muted); }
.tp-mini-title { margin: 0; font-size: 11px; font-weight: 600; letter-spacing: 0.04em; color: var(--hs-text-muted); }
.tp-bullets { margin: 0; padding-left: 16px; display: grid; gap: 3px; font-size: 12.5px; line-height: 1.55; color: var(--hs-text-secondary); }

/* ---- 错误提示 ---- */
.tp-error {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  padding: 9px 12px;
  border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-border-subtle);
  background: var(--hs-danger-soft);
  font-size: 12.5px;
}
.tp-error-tag { font-weight: 600; color: var(--hs-status-danger); flex: none; }
.tp-error-text { color: var(--hs-text-primary); flex: 1; min-width: 0; }

/* ---- 2. 主题切换栏 ---- */
.tp-toolbar {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  padding: 10px 12px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  background: var(--hs-bg-surface);
  box-shadow: var(--hs-shadow);
}
.tp-groups { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; min-width: 0; flex: 1; }
.tp-group-skeleton { width: 140px; height: 30px; }
.tp-group { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; min-width: 0; }
.tp-group-label { font-size: 11px; font-weight: 600; letter-spacing: 0.04em; color: var(--hs-text-muted); white-space: nowrap; }
.tp-group-items { display: flex; align-items: center; gap: 4px; flex-wrap: wrap; }
.tp-group + .tp-group {
  padding-left: 10px;
  border-left: 1px solid var(--hs-border-subtle);
}
.tp-topic {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 30px;
  padding: 0 10px;
  border: 1px solid transparent;
  border-radius: var(--hs-radius-inset);
  background: transparent;
  color: var(--hs-text-secondary);
  font: inherit;
  font-size: 12.5px;
  white-space: nowrap;
  cursor: pointer;
  transition: background-color var(--hs-dur-fast) var(--hs-ease-out), border-color var(--hs-dur-fast) var(--hs-ease-out), color var(--hs-dur-fast) var(--hs-ease-out);
}
.tp-topic:hover { background: var(--hs-bg-surface-hover); color: var(--hs-text-primary); }
.tp-topic.active { background: var(--hs-accent-soft); border-color: var(--hs-accent-border); color: var(--hs-accent-text); font-weight: 600; }
.tp-topic-name { font-weight: inherit; }
.tp-topic-score { font-size: 11px; color: var(--hs-text-muted); font-variant-numeric: tabular-nums; }
.tp-topic-score.band-high { color: var(--hs-market-up); font-weight: 600; }
.tp-topic-score.band-mid { color: var(--hs-status-warn); }
.tp-topic-score.is-empty { color: var(--hs-text-muted); opacity: 0.75; }
.tp-topic.active .tp-topic-score { color: var(--hs-accent-text); }

/* 在途呼吸点：2.2s 柔和透明度呼吸，不闪烁 */
.tp-dot {
  width: 6px;
  height: 6px;
  border-radius: 999px;
  background: var(--hs-accent);
  flex: none;
  animation: tp-breathe 2.2s ease-in-out infinite;
}
@keyframes tp-breathe {
  0%, 100% { opacity: 0.35; }
  50% { opacity: 1; }
}

.tp-groups-empty { display: grid; gap: 2px; }
.tp-empty-title { margin: 0; font-size: 13px; font-weight: 600; color: var(--hs-text-primary); }
.tp-empty-desc { margin: 0; font-size: 12px; color: var(--hs-text-muted); }

.tp-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.tp-date-nav { display: inline-flex; align-items: center; gap: 6px; }

/* ---- 反馈条 ---- */
.tp-notice {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  padding: 9px 12px;
  border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-border-subtle);
  font-size: 12.5px;
}
.tp-notice.tone-ok { background: var(--hs-ok-soft); border-color: var(--hs-accent-border); }
.tp-notice.tone-warn { background: var(--hs-warn-soft); }
.tp-notice.tone-danger { background: var(--hs-danger-soft); }
.tp-notice-tag { font-weight: 600; flex: none; }
.tp-notice.tone-ok .tp-notice-tag { color: var(--hs-status-ok); }
.tp-notice.tone-warn .tp-notice-tag { color: var(--hs-status-warn); }
.tp-notice.tone-danger .tp-notice-tag { color: var(--hs-status-danger); }
.tp-notice-text { color: var(--hs-text-primary); }

/* ---- 3. 双图 ---- */
.tp-charts { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
.tp-panel {
  display: grid;
  gap: 10px;
  align-content: start;
  padding: 14px 16px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  background: var(--hs-bg-surface);
  box-shadow: var(--hs-shadow);
  min-width: 0;
}
.tp-panel-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.tp-panel-title { margin: 0; font-size: 15px; font-weight: 700; letter-spacing: -0.01em; color: var(--hs-text-primary); }
.tp-panel-sub { margin: 2px 0 0; font-size: 11.5px; color: var(--hs-text-muted); }
.tp-panel-actions { display: flex; align-items: center; gap: 8px; }

.tp-legend { list-style: none; margin: 0; padding: 0; display: grid; gap: 4px; }
.tp-legend-item { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; font-size: 12px; color: var(--hs-text-secondary); }
.tp-legend-swatch { width: 10px; height: 2px; border-radius: 1px; flex: none; }
.tp-legend-swatch.series-a { background: var(--hs-accent); }
.tp-legend-swatch.series-b { background: var(--hs-market-up); }
.tp-legend-swatch.series-c { background: var(--hs-market-down); }
.tp-legend-swatch.series-d { background: var(--hs-accent-text); }
.tp-legend-swatch.series-e { background: var(--hs-text-secondary); }
.tp-legend-swatch.series-f { background: var(--hs-text-muted); }
.tp-legend-label { color: var(--hs-text-primary); font-weight: 500; }
.tp-legend-code { font-size: 10.5px; }
.tp-legend-kind { font-size: 10.5px; color: var(--hs-text-muted); }
.tp-legend-change { margin-left: auto; font-weight: 600; }
.tp-legend-change.tone-up { color: var(--hs-market-up); }
.tp-legend-change.tone-down { color: var(--hs-market-down); }
.tp-legend-change.tone-flat { color: var(--hs-text-muted); }
.tp-chart-gaps { margin: 0; font-size: 11.5px; line-height: 1.5; color: var(--hs-status-warn); }

/* ---- 状态块（加载 / 空 / 错误） ---- */
.tp-state { display: grid; justify-items: center; gap: 6px; padding: 28px 12px; text-align: center; }
.tp-state-title { margin: 0; font-size: 13.5px; font-weight: 600; color: var(--hs-text-primary); }
.tp-state-title.is-danger { color: var(--hs-status-danger); }
.tp-state-desc { margin: 0; font-size: 12.5px; line-height: 1.6; color: var(--hs-text-muted); max-width: 46em; }
.tp-state-actions { display: flex; gap: 8px; flex-wrap: wrap; justify-content: center; margin-top: 4px; }
.tp-table-skeleton { display: grid; gap: 8px; padding: 8px 0; }

/* ---- 4. 结论表 ---- */
.tp-table-wrap { width: 100%; overflow-x: auto; }
.tp-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.tp-table th {
  padding: 9px 10px;
  text-align: left;
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--hs-text-muted);
  background: var(--hs-bg-inset);
  border-bottom: 1px solid var(--hs-border-subtle);
  white-space: nowrap;
}
.tp-table td {
  padding: 9px 10px;
  border-bottom: 1px solid var(--hs-border-subtle);
  color: var(--hs-text-primary);
  vertical-align: top;
}
.tp-table tbody tr:last-child td { border-bottom: 0; }
.tp-row { cursor: pointer; transition: background-color var(--hs-dur-fast) var(--hs-ease-out); }
.tp-row:hover { background: var(--hs-bg-surface-hover); }
.tp-row:focus-visible { outline: 2px solid var(--hs-accent); outline-offset: -2px; }
.tp-row.is-open { background: var(--hs-accent-soft); box-shadow: inset 2px 0 0 var(--hs-accent); }
.align-right { text-align: right !important; }
.col-wide { min-width: 160px; }

.tp-symbol { display: flex; align-items: baseline; gap: 6px; flex-wrap: wrap; }
.tp-symbol-name { font-weight: 600; color: var(--hs-text-primary); }
.tp-symbol-code { font-size: 10.5px; }
.tp-symbol-tags { display: flex; gap: 4px; flex-wrap: wrap; margin-top: 3px; }

.tp-score { font-weight: 700; font-size: 14px; }
.tp-score.band-high { color: var(--hs-market-up); }
.tp-score.band-mid { color: var(--hs-status-warn); }
.tp-score.band-low { color: var(--hs-text-secondary); }
.tp-score.band-none { color: var(--hs-text-muted); }
.tp-cell-text { color: var(--hs-text-secondary); font-size: 12.5px; }
.tp-rr { max-width: 220px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

.tp-dim-chips { display: inline-flex; gap: 3px; margin-right: 6px; }
.tp-dim-chip {
  padding: 0 4px;
  border-radius: 3px;
  background: var(--hs-bg-inset);
  color: var(--hs-text-secondary);
  font-size: 10.5px;
  line-height: 16px;
}
.tp-dim-chip.is-missing { color: var(--hs-text-muted); opacity: 0.7; }
.tp-dim-brief {
  display: inline-block;
  max-width: 240px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--hs-text-secondary);
  font-size: 12px;
  vertical-align: middle;
}

.tp-nowrap { white-space: nowrap; }
.tp-cell-action { white-space: nowrap; }
.tp-verdict {
  display: inline-flex;
  align-items: center;
  height: 22px;
  padding: 0 8px;
  border-radius: 4px;
  font-size: 11.5px;
  font-weight: 600;
  white-space: nowrap;
}
.tp-verdict.tone-strong { background: var(--hs-market-up-fill); color: var(--hs-market-up); border: 1px solid var(--hs-accent-border); }
.tp-verdict.tone-soft { background: var(--hs-accent-soft); color: var(--hs-accent-text); border: 1px solid var(--hs-accent-border); }
.tp-verdict.tone-neutral { background: var(--hs-bg-inset); color: var(--hs-text-secondary); border: 1px solid var(--hs-border-subtle); }
.tp-verdict.tone-muted { background: transparent; color: var(--hs-text-muted); border: 1px solid var(--hs-border-subtle); }

/* ---- 5. 抽屉正文 ---- */
.tp-md { display: grid; gap: 4px; margin-top: 8px; }
.tp-md-heading { margin: 6px 0 0; font-size: 12.5px; font-weight: 600; color: var(--hs-text-primary); }
.tp-md-bullet { margin: 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); }
.tp-dims { display: grid; gap: 8px; }
.tp-dim-card {
  display: grid;
  gap: 4px;
  padding: 10px 12px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-inset);
}
.tp-dim-head { display: flex; align-items: center; gap: 6px; }
.tp-dim-head h4 { margin: 0; font-size: 12.5px; font-weight: 600; color: var(--hs-text-primary); }
.tp-gaps { margin-top: 10px; display: grid; gap: 4px; }
.tp-resistance, .tp-supports { margin-top: 10px; display: grid; gap: 4px; }
.tp-res-price { font-size: 15px; font-weight: 700; color: var(--hs-text-primary); }
.tp-res-kind { color: var(--hs-text-muted); font-size: 12px; }
.tp-mini-table { width: 100%; border-collapse: collapse; font-size: 12.5px; }
.tp-mini-table th {
  padding: 5px 8px;
  text-align: left;
  font-size: 10.5px;
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--hs-text-muted);
  background: var(--hs-bg-inset);
  border-bottom: 1px solid var(--hs-border-subtle);
}
.tp-mini-table td { padding: 5px 8px; border-bottom: 1px solid var(--hs-border-subtle); color: var(--hs-text-primary); }
.tp-trace { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-top: 12px; }

/* ---- 响应式：手机 390px 上下堆叠、表格只留关键列 ---- */
@media (max-width: 1100px) {
  .tp-charts { grid-template-columns: 1fr; }
}
@media (max-width: 767px) {
  .tp-toolbar { flex-direction: column; align-items: stretch; }
  .tp-group + .tp-group { padding-left: 0; border-left: 0; }
  .tp-actions { justify-content: space-between; }
  .tp-btn { min-height: 36px; }
  .tp-btn-primary { min-height: 44px; }
  .tp-topic { height: 34px; }
  .tp-table th, .tp-table td { padding: 8px 8px; }
  .col-wide { display: none; }
  .tp-table th:nth-child(5), .tp-table td:nth-child(5) { display: none; }
  .tp-digest-head { align-items: flex-start; }
  .tp-digest-name { font-size: 14px; }
  .tp-legend-change { margin-left: 0; }
}
@media (prefers-reduced-motion: reduce) {
  .tp-dot { animation: none; opacity: 1; }
}
</style>