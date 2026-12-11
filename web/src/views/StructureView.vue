<script setup lang="ts">
// 市场结构：只读展示已落库的涨跌停、炸板、连板梯队与龙虎榜数据。
// 同步入口在定时任务页（data_market_structure），本页只读不触发采集。
import { computed, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { apiClient } from "../api/client";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import { openMarketDrawer } from "../utils/market-drawer";

type DatasetKey =
  | "limit_up"
  | "limit_down"
  | "limit_break"
  | "limit_ladder"
  | "dragon_tiger_all"
  | "dragon_tiger_org"
  | "dragon_tiger_hot_money";

interface LimitEventItem {
  code: string | null;
  name: string | null;
  event_price: number | null;
  streak_count: number | null;
  open_count: number | null;
  first_event_time: string | null;
  last_event_time: string | null;
  is_st: boolean;
  is_new: boolean;
  seal_money: number | null;
  max_seal_money: number | null;
  turnover: number | null;
  industry_name: string | null;
  industry_code: string | null;
  reason: string | null;
  fetched_at: string | null;
}

interface LadderRawItem {
  code?: string | null;
  thscode?: string | null;
  stock_code?: string | null;
  name?: string | null;
  stock_name?: string | null;
  board_num?: number | string | null;
  tier?: string | null;
  industry_name?: string | null;
  industry?: string | null;
  reason?: string | null;
  limit_reason?: string | null;
  high_days?: string | null;
  is_st?: boolean;
  is_new?: boolean;
  [key: string]: unknown;
}

interface DragonTigerItem {
  id: string;
  code: string | null;
  name: string | null;
  range_days: number | null;
  industry_name: string | null;
  industry_code: string | null;
  reason: string | null;
  buy_amount: number | null;
  sell_amount: number | null;
  net_amount: number | null;
  fetched_at: string | null;
}

interface StructureCoverage {
  completed_pages: number;
  total_pages: number | null;
  row_count: number;
  source_time: string | null;
  finished_at: string | null;
}

interface StructureResponse {
  date: string;
  dataset: DatasetKey;
  status: string;
  coverage: StructureCoverage;
  gaps: unknown;
  page: number;
  size: number;
  items: unknown[];
  counts: Record<string, number>;
}

const PAGE_SIZE = 50;
const VALID_DATASETS: readonly DatasetKey[] = [
  "limit_up",
  "limit_down",
  "limit_break",
  "limit_ladder",
  "dragon_tiger_all",
  "dragon_tiger_org",
  "dragon_tiger_hot_money",
];

const LIMIT_TABS: Array<{ key: DatasetKey; label: string }> = [
  { key: "limit_up", label: "涨停" },
  { key: "limit_down", label: "跌停" },
  { key: "limit_break", label: "炸板" },
  { key: "limit_ladder", label: "连板梯队" },
];

const LHB_TABS: Array<{ key: DatasetKey; label: string }> = [
  { key: "dragon_tiger_all", label: "龙虎榜全部" },
  { key: "dragon_tiger_org", label: "机构席位" },
  { key: "dragon_tiger_hot_money", label: "游资席位" },
];

const route = useRoute();
const router = useRouter();

function parseDateQuery(value: unknown): string {
  const s = typeof value === "string" ? value.trim() : "";
  return /^\d{4}-\d{2}-\d{2}$/.test(s) ? s : "";
}

function parseDatasetQuery(value: unknown): DatasetKey {
  const s = typeof value === "string" ? value.trim() : "";
  return (VALID_DATASETS as readonly string[]).includes(s) ? (s as DatasetKey) : "limit_up";
}

function parsePageQuery(value: unknown): number {
  const n = Number(value);
  return Number.isInteger(n) && n >= 1 ? n : 1;
}

function shanghaiToday(): string {
  return new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
}

function shiftDate(dateStr: string, deltaDays: number): string {
  const base = dateStr || shanghaiToday();
  const d = new Date(`${base}T12:00:00+08:00`);
  if (Number.isNaN(d.getTime())) return base;
  d.setUTCDate(d.getUTCDate() + deltaDays);
  return new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(d);
}

const todayStr = ref(shanghaiToday());
const selectedDate = ref(parseDateQuery(route.query.date));
const activeDataset = ref<DatasetKey>(parseDatasetQuery(route.query.dataset));
const currentPage = ref(parsePageQuery(route.query.page));
const keyword = ref("");

const loading = ref(true);
const error = ref<string | null>(null);
const payload = ref<StructureResponse | null>(null);

let requestSeq = 0;
let syncingFromResponse = false;

function syncUrlQuery(): void {
  const nextQuery: Record<string, string> = {
    dataset: activeDataset.value,
    page: String(currentPage.value),
  };
  if (selectedDate.value) {
    nextQuery.date = selectedDate.value;
  }
  const curDate = parseDateQuery(route.query.date);
  const curDataset = parseDatasetQuery(route.query.dataset);
  const curPage = parsePageQuery(route.query.page);
  if (curDate === selectedDate.value && curDataset === activeDataset.value && curPage === currentPage.value) {
    return;
  }
  void router.replace({ query: nextQuery });
}

async function fetchStructure(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  error.value = null;

  const params = new URLSearchParams();
  if (selectedDate.value) params.set("date", selectedDate.value);
  params.set("dataset", activeDataset.value);
  params.set("page", String(currentPage.value));
  params.set("size", String(activeDataset.value === "limit_ladder" ? 200 : PAGE_SIZE));

  const res = await apiClient.get<StructureResponse>(`/api/market/structure?${params.toString()}`);
  if (seq !== requestSeq) return;

  if (res.ok) {
    payload.value = res.data;
    if (res.data.date && res.data.date !== selectedDate.value) {
      syncingFromResponse = true;
      selectedDate.value = res.data.date;
      syncingFromResponse = false;
      syncUrlQuery();
    }
  } else {
    error.value = res.message;
  }
  loading.value = false;
}

function selectDataset(ds: DatasetKey): void {
  if (activeDataset.value === ds) return;
  activeDataset.value = ds;
  currentPage.value = 1;
  keyword.value = "";
  syncUrlQuery();
  void fetchStructure();
}

function changePage(next: number): void {
  if (next < 1 || next > totalPages.value || next === currentPage.value) return;
  currentPage.value = next;
  syncUrlQuery();
  void fetchStructure();
}

function stepDay(delta: number): void {
  const base = selectedDate.value || payload.value?.date || todayStr.value;
  const target = shiftDate(base, delta);
  if (delta > 0 && target > todayStr.value) return;
  selectedDate.value = target;
}

const canStepNext = computed(() => {
  const base = selectedDate.value || payload.value?.date || todayStr.value;
  return base < todayStr.value;
});

watch(selectedDate, (val, oldVal) => {
  if (syncingFromResponse || val === oldVal) return;
  currentPage.value = 1;
  syncUrlQuery();
  void fetchStructure();
});

onMounted(() => {
  syncUrlQuery();
  void fetchStructure();
});

// ---- 状态与元信息 ----
const counts = computed<Record<string, number>>(() => payload.value?.counts ?? {});
const totalRows = computed(() => payload.value?.coverage?.row_count ?? 0);
const totalPages = computed(() => Math.max(1, Math.ceil(totalRows.value / PAGE_SIZE)));

const statusInfo = computed(() => {
  const st = payload.value?.status ?? "";
  if (st === "ok" || st === "success" || st === "complete" || st === "completed") {
    return { label: "完整", tone: "ok" };
  }
  if (st === "partial") {
    return { label: "部分", tone: "warn" };
  }
  if (!payload.value && loading.value) {
    return { label: "加载中", tone: "muted" };
  }
  return { label: "缺失", tone: "danger" };
});

const asOfTime = computed(() => {
  const raw = payload.value?.coverage?.source_time || payload.value?.coverage?.finished_at;
  return formatBeijingDateTime(raw);
});

const gapMessages = computed<string[]>(() => {
  const g = payload.value?.gaps;
  if (!g) return [];
  if (Array.isArray(g)) {
    return g
      .map((item) => {
        if (typeof item === "string") return item.trim();
        if (item && typeof item === "object") {
          const rec = item as Record<string, unknown>;
          return String(rec.message ?? rec.reason ?? rec.detail ?? JSON.stringify(rec));
        }
        return "";
      })
      .filter(Boolean);
  }
  if (typeof g === "string" && g.trim()) return [g.trim()];
  return [];
});

const showNoticeBanner = computed(() => {
  if (!payload.value || loading.value) return false;
  return statusInfo.value.tone !== "ok" || gapMessages.value.length > 0;
});

// ---- 格式化工具 ----
function formatBeijingDateTime(value: string | null | undefined): string {
  if (!value) return "—";
  const d = new Date(value);
  if (Number.isNaN(d.getTime())) return value;
  const parts = new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
  }).formatToParts(d);
  const get = (t: string) => parts.find((p) => p.type === t)?.value ?? "";
  return `${get("year")}-${get("month")}-${get("day")} ${get("hour")}:${get("minute")}`;
}

function formatBeijingTime(value: string | null | undefined): string {
  if (!value) return "—";
  // 兼容 HH:mm:ss / HHmmss / ISO 字符串
  const plain = value.trim();
  const hmsMatch = /^(\d{2}):(\d{2})(?::\d{2})?$/.exec(plain);
  if (hmsMatch) return `${hmsMatch[1]}:${hmsMatch[2]}`;
  const compactMatch = /^(\d{2})(\d{2})(\d{2})?$/.exec(plain);
  if (compactMatch) return `${compactMatch[1]}:${compactMatch[2]}`;
  const d = new Date(plain);
  if (Number.isNaN(d.getTime())) return plain;
  const parts = new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
  }).formatToParts(d);
  const get = (t: string) => parts.find((p) => p.type === t)?.value ?? "";
  return `${get("hour")}:${get("minute")}`;
}

function formatMoney(value: number | null | undefined, signed = false): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  const abs = Math.abs(value);
  const prefix = signed ? (value > 0 ? "+" : value < 0 ? "-" : "") : value < 0 ? "-" : "";
  if (abs >= 1e8) return `${prefix}${(abs / 1e8).toFixed(2)}亿`;
  if (abs >= 1e4) return `${prefix}${(abs / 1e4).toFixed(1)}万`;
  return `${prefix}${abs.toFixed(0)}`;
}

function formatPrice(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return value.toFixed(2);
}

function openStock(code: string | null | undefined, name?: string | null): void {
  const clean = (code ?? "").trim();
  if (!clean) return;
  openMarketDrawer({ code: clean, name: (name ?? "").trim() || clean, kind: "stock" });
}

// ---- 数据集视图与搜索过滤 ----
const isLimitTable = computed(
  () =>
    activeDataset.value === "limit_up" ||
    activeDataset.value === "limit_down" ||
    activeDataset.value === "limit_break",
);
const isLadderView = computed(() => activeDataset.value === "limit_ladder");
const isLhbTable = computed(() => activeDataset.value.startsWith("dragon_tiger_"));

const limitItems = computed<LimitEventItem[]>(() => {
  if (!isLimitTable.value || !Array.isArray(payload.value?.items)) return [];
  const list = payload.value!.items as LimitEventItem[];
  const q = keyword.value.trim().toLowerCase();
  if (!q) return list;
  return list.filter((item) =>
    [item.code, item.name, item.industry_name, item.reason]
      .filter(Boolean)
      .join(" ")
      .toLowerCase()
      .includes(q),
  );
});

const lhbItems = computed<DragonTigerItem[]>(() => {
  if (!isLhbTable.value || !Array.isArray(payload.value?.items)) return [];
  const list = payload.value!.items as DragonTigerItem[];
  const q = keyword.value.trim().toLowerCase();
  if (!q) return list;
  return list.filter((item) =>
    [item.code, item.name, item.industry_name, item.reason]
      .filter(Boolean)
      .join(" ")
      .toLowerCase()
      .includes(q),
  );
});

interface LadderNormalizedItem {
  code: string;
  name: string;
  boardNum: number;
  tierLabel: string;
  price: number | null;
  firstTime: string;
  industry: string;
  reason: string;
  isSt: boolean;
  isNew: boolean;
}

interface LadderGroup {
  key: string;
  label: string;
  order: number;
  items: LadderNormalizedItem[];
}

function resolveLadderBucket(item: LadderRawItem): { key: string; label: string; order: number; boardNum: number } {
  const num = Number(item.board_num ?? 0);
  const tier = String(item.tier ?? "").trim();
  if (num >= 7 || tier.includes("7板及以上") || tier === "seven_over") {
    return { key: "7+", label: "7板及以上", order: 7, boardNum: num >= 7 ? num : 7 };
  }
  if (num === 6 || tier === "6板" || tier === "six_board") return { key: "6", label: "6板", order: 6, boardNum: 6 };
  if (num === 5 || tier === "5板" || tier === "five_board") return { key: "5", label: "5板", order: 5, boardNum: 5 };
  if (num === 4 || tier === "4板" || tier === "four_board") return { key: "4", label: "4板", order: 4, boardNum: 4 };
  if (num === 3 || tier === "3板" || tier === "three_board") return { key: "3", label: "3板", order: 3, boardNum: 3 };
  if (num === 2 || tier === "2板" || tier === "two_board") return { key: "2", label: "2板", order: 2, boardNum: 2 };
  if (num === 1 || tier === "1板" || tier === "one_board") return { key: "1", label: "1板", order: 1, boardNum: 1 };
  const parsed = /^(\d+)板/.exec(tier);
  if (parsed) {
    const n = Number(parsed[1]);
    if (n >= 7) return { key: "7+", label: "7板及以上", order: 7, boardNum: n };
    if (n >= 1) return { key: String(n), label: `${n}板`, order: n, boardNum: n };
  }
  return { key: tier || "other", label: tier || "其他", order: 0, boardNum: num || 0 };
}

const ladderGroups = computed<LadderGroup[]>(() => {
  if (!isLadderView.value || !Array.isArray(payload.value?.items)) return [];
  const rawList = payload.value!.items as LadderRawItem[];
  const q = keyword.value.trim().toLowerCase();
  const map = new Map<string, LadderGroup>();

  for (const raw of rawList) {
    const code = String(raw.code ?? raw.thscode ?? raw.stock_code ?? "").trim();
    const name = String(raw.name ?? raw.stock_name ?? "").trim();
    const industry = String(raw.industry_name ?? raw.industry ?? "").trim();
    const reason = String(raw.reason ?? raw.limit_reason ?? raw.high_days ?? "").trim();
    const priceRaw = Number(raw.event_price);
    const price = Number.isFinite(priceRaw) && priceRaw > 0 ? priceRaw : null;
    const firstTime = formatBeijingTime(typeof raw.first_event_time === "string" ? raw.first_event_time : null);
    if (q && ![code, name, industry, reason].join(" ").toLowerCase().includes(q)) {
      continue;
    }
    const bucket = resolveLadderBucket(raw);
    let group = map.get(bucket.key);
    if (!group) {
      group = { key: bucket.key, label: bucket.label, order: bucket.order, items: [] };
      map.set(bucket.key, group);
    }
    group.items.push({
      code,
      name: name || code || "—",
      boardNum: bucket.boardNum,
      tierLabel: bucket.boardNum > 7 ? `${bucket.boardNum}板` : bucket.label,
      price,
      firstTime: firstTime === "—" ? "" : firstTime,
      industry,
      reason,
      isSt: Boolean(raw.is_st),
      isNew: Boolean(raw.is_new),
    });
  }

  return [...map.values()].sort((a, b) => b.order - a.order);
});

const hasDisplayRows = computed(() => {
  if (isLimitTable.value) return limitItems.value.length > 0;
  if (isLadderView.value) return ladderGroups.value.length > 0;
  return lhbItems.value.length > 0;
});

const rawItemCount = computed(() => (Array.isArray(payload.value?.items) ? payload.value!.items.length : 0));

function countOf(key: DatasetKey): number | string {
  const v = counts.value[key];
  return typeof v === "number" ? v : "—";
}
</script>

<template>
  <div class="structure-page">
    <!-- 1. 页头区 -->
    <header class="st-head">
      <div class="st-head-left">
        <div class="st-title-row">
          <h1 class="page-title">市场结构</h1>
          <span class="st-pill" :class="`tone-${statusInfo.tone}`">{{ statusInfo.label }}</span>
        </div>
        <p class="st-meta num">
          <span>交易日 {{ payload?.date || selectedDate || "—" }}</span>
          <span class="st-sep" aria-hidden="true">·</span>
          <span>数据截至 {{ asOfTime }}</span>
        </p>
      </div>

      <div class="st-head-right">
        <div class="st-date-nav">
          <button type="button" class="st-btn" aria-label="上一日" @click="stepDay(-1)">上一日</button>
          <UiDatePicker v-model="selectedDate" :max="todayStr" aria-label="选择交易日期" />
          <button type="button" class="st-btn" aria-label="下一日" :disabled="!canStepNext" @click="stepDay(1)">下一日</button>
        </div>
        <router-link class="st-task-link" to="/tasks?code=data_market_structure">同步任务 →</router-link>
      </div>
    </header>

    <!-- 2. 当日结构 KPI 概览条（6 格等宽卡片） -->
    <section class="st-kpi-grid" aria-label="当日市场结构概览">
      <button
        type="button"
        class="st-kpi-card"
        :class="{ active: activeDataset === 'limit_up' }"
        @click="selectDataset('limit_up')"
      >
        <span class="st-kpi-label">涨停</span>
        <strong class="st-kpi-val num tone-up">{{ countOf("limit_up") }}</strong>
      </button>

      <button
        type="button"
        class="st-kpi-card"
        :class="{ active: activeDataset === 'limit_down' }"
        @click="selectDataset('limit_down')"
      >
        <span class="st-kpi-label">跌停</span>
        <strong class="st-kpi-val num tone-down">{{ countOf("limit_down") }}</strong>
      </button>

      <button
        type="button"
        class="st-kpi-card"
        :class="{ active: activeDataset === 'limit_break' }"
        @click="selectDataset('limit_break')"
      >
        <span class="st-kpi-label">炸板</span>
        <strong class="st-kpi-val num tone-warn">{{ countOf("limit_break") }}</strong>
      </button>

      <button
        type="button"
        class="st-kpi-card"
        :class="{ active: activeDataset === 'limit_ladder' }"
        @click="selectDataset('limit_ladder')"
      >
        <span class="st-kpi-label">连板梯队</span>
        <strong class="st-kpi-val num">{{ countOf("limit_ladder") }}</strong>
      </button>

      <button
        type="button"
        class="st-kpi-card"
        :class="{ active: activeDataset === 'dragon_tiger_all' }"
        @click="selectDataset('dragon_tiger_all')"
      >
        <span class="st-kpi-label">龙虎榜总计</span>
        <strong class="st-kpi-val num">{{ countOf("dragon_tiger_all") }}</strong>
      </button>

      <button
        type="button"
        class="st-kpi-card"
        :class="{ active: activeDataset === 'dragon_tiger_org' || activeDataset === 'dragon_tiger_hot_money' }"
        @click="selectDataset('dragon_tiger_org')"
      >
        <span class="st-kpi-label">机构 / 游资</span>
        <strong class="st-kpi-val num">
          {{ countOf("dragon_tiger_org") }}
          <span class="st-kpi-slash">/</span>
          {{ countOf("dragon_tiger_hot_money") }}
        </strong>
      </button>
    </section>

    <!-- 缺项 / 部分成功提示 -->
    <div v-if="showNoticeBanner" class="st-notice" :class="payload?.status === 'partial' ? 'tone-warn' : 'tone-danger'" role="status">
      <span class="st-notice-tag">{{ payload?.status === "partial" ? "部分同步" : "数据缺项" }}</span>
      <span class="st-notice-text">
        <template v-if="gapMessages.length">{{ gapMessages.join("；") }}</template>
        <template v-else>当前交易日该数据集尚未完整落库，可前往同步任务查看执行记录。</template>
      </span>
    </div>

    <!-- 3. 数据集切换栏 + 紧凑搜索框 -->
    <section class="st-toolbar" aria-label="数据集切换与筛选">
      <div class="st-tabs-scroll" role="tablist">
        <div class="st-tab-group">
          <span class="st-group-tag">涨跌停</span>
          <button
            v-for="tab in LIMIT_TABS"
            :key="tab.key"
            type="button"
            role="tab"
            class="st-tab"
            :aria-selected="activeDataset === tab.key"
            :class="{ active: activeDataset === tab.key }"
            @click="selectDataset(tab.key)"
          >
            <span>{{ tab.label }}</span>
            <span class="st-badge num">{{ countOf(tab.key) }}</span>
          </button>
        </div>

        <span class="st-tab-divider" aria-hidden="true"></span>

        <div class="st-tab-group">
          <span class="st-group-tag">龙虎榜</span>
          <button
            v-for="tab in LHB_TABS"
            :key="tab.key"
            type="button"
            role="tab"
            class="st-tab"
            :aria-selected="activeDataset === tab.key"
            :class="{ active: activeDataset === tab.key }"
            @click="selectDataset(tab.key)"
          >
            <span>{{ tab.label }}</span>
            <span class="st-badge num">{{ countOf(tab.key) }}</span>
          </button>
        </div>
      </div>

      <div class="st-search-box">
        <input
          v-model="keyword"
          type="search"
          class="st-search-input"
          placeholder="过滤代码 / 名称 / 行业 / 原因"
          aria-label="按代码、名称、行业或原因过滤当前页"
        />
      </div>
    </section>

    <!-- 4. 主数据展示区（四态：加载 / 错误 / 空态 / 数据） -->
    <section class="st-panel">
      <!-- 加载态 -->
      <div v-if="loading" class="st-state">
        <p class="st-state-title">正在加载市场结构数据…</p>
        <p class="st-state-desc">按交易日读取已落库数据集</p>
      </div>

      <!-- 错误态 -->
      <div v-else-if="error" class="st-state st-state-error" role="alert">
        <p class="st-state-title">读取失败</p>
        <p class="st-state-desc">{{ error }}</p>
        <button type="button" class="st-btn st-btn-primary" @click="fetchStructure">重试</button>
      </div>

      <!-- 空态 -->
      <div v-else-if="!hasDisplayRows" class="st-state">
        <p class="st-state-title">
          {{ rawItemCount > 0 ? "当前过滤条件无匹配标的" : "当日该数据集暂无记录" }}
        </p>
        <p class="st-state-desc">
          <template v-if="rawItemCount > 0">可清空搜索关键词查看全部 {{ rawItemCount }} 条记录。</template>
          <template v-else>非交易日或同步任务尚未落库，可切换其他交易日或查看同步任务。</template>
        </p>
        <button v-if="rawItemCount > 0" type="button" class="st-btn" @click="keyword = ''">清空过滤</button>
      </div>

      <!-- 4A. 涨停 / 跌停 / 炸板 表格 -->
      <div v-else-if="isLimitTable" class="st-table-wrap">
        <table class="st-table">
          <thead>
            <tr>
              <th>股票</th>
              <th class="align-right">价格</th>
              <th class="align-right">连板</th>
              <th class="align-right">开板</th>
              <th class="align-right">首封 / 末封</th>
              <th class="align-right">封单 / 最大封单</th>
              <th class="align-right">成交额</th>
              <th>所属行业</th>
              <th>原因</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(row, idx) in limitItems" :key="`${row.code ?? idx}-${idx}`">
              <td>
                <button
                  type="button"
                  class="st-stock-btn"
                  @click="openStock(row.code, row.name)"
                >
                  <span class="st-stock-name">{{ row.name || "—" }}</span>
                  <span class="st-stock-code num">{{ row.code || "—" }}</span>
                  <span v-if="row.is_st" class="st-micro-tag tone-warn">ST</span>
                  <span v-if="row.is_new" class="st-micro-tag tone-accent">新</span>
                </button>
              </td>
              <td class="align-right num">{{ formatPrice(row.event_price) }}</td>
              <td class="align-right num">
                <span v-if="row.streak_count && row.streak_count > 1" class="st-streak">{{ row.streak_count }}板</span>
                <span v-else>{{ row.streak_count ?? "—" }}</span>
              </td>
              <td class="align-right num">{{ row.open_count ?? "—" }}</td>
              <td class="align-right num st-muted">
                {{ formatBeijingTime(row.first_event_time) }} / {{ formatBeijingTime(row.last_event_time) }}
              </td>
              <td class="align-right num">
                {{ formatMoney(row.seal_money) }}
                <span class="st-muted">/ {{ formatMoney(row.max_seal_money) }}</span>
              </td>
              <td class="align-right num">{{ formatMoney(row.turnover) }}</td>
              <td class="st-cell-industry">{{ row.industry_name || "—" }}</td>
              <td class="st-cell-reason" :title="row.reason || ''">{{ row.reason || "—" }}</td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- 4B. 连板梯队 分组卡片 -->
      <div v-else-if="isLadderView" class="st-ladder-list">
        <article v-for="group in ladderGroups" :key="group.key" class="st-ladder-group">
          <header class="st-ladder-head">
            <h2 class="st-ladder-title">{{ group.label }}</h2>
            <span class="st-badge num">{{ group.items.length }} 只</span>
          </header>
          <div class="st-ladder-cards">
            <button
              v-for="(item, idx) in group.items"
              :key="`${item.code}-${idx}`"
              type="button"
              class="st-ladder-card"
              @click="openStock(item.code, item.name)"
            >
              <div class="st-ladder-card-top">
                <span class="st-stock-name">{{ item.name }}</span>
                <span class="st-stock-code num">{{ item.code || "—" }}</span>
                <span v-if="item.isSt" class="st-micro-tag tone-warn">ST</span>
                <span v-if="item.isNew" class="st-micro-tag tone-accent">新</span>
              </div>
              <div class="st-ladder-card-metrics num">
                <span v-if="item.price !== null" class="st-ladder-price">{{ item.price.toFixed(2) }}</span>
                <span v-if="item.firstTime" class="st-ladder-time">{{ item.firstTime }} 首封</span>
                <span class="st-ladder-tier">{{ item.tierLabel }}</span>
              </div>
              <p v-if="item.reason || item.industry" class="st-ladder-card-reason">
                {{ item.reason || item.industry }}
              </p>
              <span v-if="item.reason" class="st-ladder-tooltip" role="tooltip">{{ item.reason }}</span>
            </button>
          </div>
        </article>
      </div>

      <!-- 4C. 龙虎榜 表格 -->
      <div v-else class="st-table-wrap">
        <table class="st-table">
          <thead>
            <tr>
              <th>股票</th>
              <th class="align-right">统计区间</th>
              <th class="align-right">买入额</th>
              <th class="align-right">卖出额</th>
              <th class="align-right">净买额</th>
              <th>所属行业</th>
              <th>上榜原因</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(row, idx) in lhbItems" :key="row.id || `${row.code ?? idx}-${idx}`">
              <td>
                <button
                  type="button"
                  class="st-stock-btn"
                  @click="openStock(row.code, row.name)"
                >
                  <span class="st-stock-name">{{ row.name || "—" }}</span>
                  <span class="st-stock-code num">{{ row.code || "—" }}</span>
                </button>
              </td>
              <td class="align-right num">
                <span class="st-range-tag">{{ row.range_days ? `${row.range_days}日` : "1日" }}</span>
              </td>
              <td class="align-right num">{{ formatMoney(row.buy_amount) }}</td>
              <td class="align-right num">{{ formatMoney(row.sell_amount) }}</td>
              <td
                class="align-right num st-net-val"
                :class="{
                  'tone-up': (row.net_amount ?? 0) > 0,
                  'tone-down': (row.net_amount ?? 0) < 0,
                }"
              >
                {{ formatMoney(row.net_amount, true) }}
              </td>
              <td class="st-cell-industry">{{ row.industry_name || "—" }}</td>
              <td class="st-cell-reason" :title="row.reason || ''">{{ row.reason || "—" }}</td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- 5. 分页条 -->
      <footer v-if="!loading && !error && totalRows > 0" class="st-pager">
        <span class="st-pager-info num">共 {{ totalRows }} 条 · 第 {{ currentPage }} / {{ totalPages }} 页</span>
        <div class="st-pager-actions">
          <button type="button" class="st-btn" :disabled="currentPage <= 1" @click="changePage(currentPage - 1)">
            上一页
          </button>
          <button type="button" class="st-btn" :disabled="currentPage >= totalPages" @click="changePage(currentPage + 1)">
            下一页
          </button>
        </div>
      </footer>
    </section>
  </div>
</template>

<style scoped>
.structure-page {
  display: grid;
  gap: 12px;
}

/* ---- 页头 ---- */
.st-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

.st-head-left {
  display: grid;
  gap: 4px;
}

.st-title-row {
  display: flex;
  align-items: center;
  gap: 10px;
}

.st-title-row .page-title {
  margin: 0;
  font-size: 18px;
  font-weight: 600;
  color: var(--hs-text-primary);
}

.st-meta {
  margin: 0;
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--hs-text-muted);
}

.st-sep {
  opacity: 0.6;
}

.st-head-right {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}

.st-date-nav {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.st-task-link {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--hs-accent-text);
  padding: 5px 10px;
  border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-accent-border);
  background: var(--hs-accent-soft);
}

.st-task-link:hover {
  border-color: var(--hs-accent);
}

/* ---- 状态胶囊 ---- */
.st-pill {
  display: inline-flex;
  align-items: center;
  height: 22px;
  padding: 0 8px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
}

.st-pill.tone-ok {
  background: var(--hs-ok-soft);
  color: var(--hs-status-ok);
}

.st-pill.tone-warn {
  background: var(--hs-warn-soft);
  color: var(--hs-status-warn);
}

.st-pill.tone-danger {
  background: var(--hs-danger-soft);
  color: var(--hs-status-danger);
}

.st-pill.tone-muted {
  background: var(--hs-bg-inset);
  color: var(--hs-text-muted);
}

/* ---- 通用按钮 ---- */
.st-btn {
  height: 32px;
  padding: 0 11px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-surface);
  color: var(--hs-text-primary);
  font: inherit;
  font-size: 12.5px;
  cursor: pointer;
}

.st-btn:hover:not(:disabled) {
  background: var(--hs-bg-surface-hover);
  border-color: var(--hs-border-strong);
}

.st-btn:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}

.st-btn-primary {
  background: var(--hs-accent);
  border-color: var(--hs-accent);
  color: var(--hs-on-accent);
}

/* ---- KPI 6 格等宽卡片 ---- */
.st-kpi-grid {
  display: grid;
  grid-template-columns: repeat(6, minmax(0, 1fr));
  gap: 10px;
}

.st-kpi-card {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 6px;
  padding: 12px 14px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  background: var(--hs-bg-surface);
  color: var(--hs-text-primary);
  text-align: left;
  font: inherit;
  cursor: pointer;
  box-shadow: var(--hs-shadow);
  transition: border-color 140ms ease, background-color 140ms ease;
}

.st-kpi-card:hover {
  background: var(--hs-bg-surface-hover);
  border-color: var(--hs-border-strong);
}

.st-kpi-card.active {
  border-color: var(--hs-accent);
  background: var(--hs-accent-soft);
}

.st-kpi-label {
  font-size: 12px;
  color: var(--hs-text-secondary);
}

.st-kpi-val {
  font-size: 20px;
  font-weight: 600;
  line-height: 1.2;
}

.st-kpi-slash {
  color: var(--hs-text-muted);
  font-weight: 400;
  margin: 0 2px;
}

.tone-up {
  color: var(--hs-market-up);
}

.tone-down {
  color: var(--hs-market-down);
}

.tone-warn {
  color: var(--hs-status-warn);
}

/* ---- 缺项提示 ---- */
.st-notice {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 12px;
  border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-border-subtle);
  font-size: 12.5px;
}

.st-notice.tone-warn {
  background: var(--hs-warn-soft);
  color: var(--hs-status-warn);
}

.st-notice.tone-danger {
  background: var(--hs-danger-soft);
  color: var(--hs-status-danger);
}

.st-notice-tag {
  font-weight: 600;
  flex-shrink: 0;
}

.st-notice-text {
  color: var(--hs-text-primary);
}

/* ---- 数据集切换栏 + 搜索 ---- */
.st-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 8px 12px;
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
}

.st-tabs-scroll {
  display: flex;
  align-items: center;
  gap: 10px;
  overflow-x: auto;
  min-width: 0;
  flex: 1;
}

.st-tab-group {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
}

.st-group-tag {
  font-size: 11px;
  font-weight: 600;
  color: var(--hs-text-muted);
  padding-right: 4px;
}

.st-tab-divider {
  width: 1px;
  height: 18px;
  background: var(--hs-border-subtle);
  flex-shrink: 0;
}

.st-tab {
  display: inline-flex;
  align-items: center;
  gap: 5px;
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
}

.st-tab:hover {
  background: var(--hs-bg-surface-hover);
  color: var(--hs-text-primary);
}

.st-tab.active {
  background: var(--hs-accent-soft);
  border-color: var(--hs-accent-border);
  color: var(--hs-accent-text);
  font-weight: 600;
}

.st-badge {
  font-size: 11px;
  padding: 0 5px;
  border-radius: 999px;
  background: var(--hs-bg-inset);
  color: var(--hs-text-muted);
}

.st-tab.active .st-badge {
  background: var(--hs-bg-surface);
  color: var(--hs-accent-text);
}

.st-search-box {
  flex-shrink: 0;
  width: 220px;
}

.st-search-input {
  width: 100%;
  height: 30px;
  padding: 0 10px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-inset);
  color: var(--hs-text-primary);
  font: inherit;
  font-size: 12.5px;
}

.st-search-input::placeholder {
  color: var(--hs-text-muted);
}

/* ---- 主数据面板 ---- */
.st-panel {
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  box-shadow: var(--hs-shadow);
  overflow: hidden;
}

.st-state {
  padding: 44px 20px;
  text-align: center;
  display: grid;
  justify-items: center;
  gap: 8px;
}

.st-state-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
  color: var(--hs-text-primary);
}

.st-state-desc {
  margin: 0;
  font-size: 12.5px;
  color: var(--hs-text-muted);
}

.st-state-error .st-state-title {
  color: var(--hs-status-danger);
}

/* ---- 表格 ---- */
.st-table-wrap {
  width: 100%;
  overflow-x: auto;
}

.st-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}

.st-table th {
  padding: 10px 12px;
  text-align: left;
  font-size: 11.5px;
  font-weight: 600;
  color: var(--hs-text-muted);
  background: var(--hs-bg-inset);
  border-bottom: 1px solid var(--hs-border-subtle);
  white-space: nowrap;
}

.st-table td {
  padding: 9px 12px;
  border-bottom: 1px solid var(--hs-border-subtle);
  color: var(--hs-text-primary);
  white-space: nowrap;
}

.st-table tbody tr:last-child td {
  border-bottom: 0;
}

.st-table tbody tr:hover {
  background: var(--hs-bg-surface-hover);
}

.align-right {
  text-align: right !important;
}

.st-muted {
  color: var(--hs-text-muted);
}

.st-stock-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--hs-text-primary);
  font: inherit;
  cursor: pointer;
}

.st-stock-btn:hover .st-stock-name {
  color: var(--hs-accent-text);
  text-decoration: underline;
}

.st-stock-name {
  font-weight: 600;
}

.st-stock-code {
  font-size: 12px;
  color: var(--hs-text-muted);
}

.st-micro-tag {
  display: inline-flex;
  align-items: center;
  padding: 0 4px;
  height: 16px;
  border-radius: 3px;
  font-size: 10px;
  font-weight: 600;
}

.st-micro-tag.tone-warn {
  background: var(--hs-warn-soft);
  color: var(--hs-status-warn);
}

.st-micro-tag.tone-accent {
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
}

.st-micro-tag.tone-up {
  background: var(--hs-market-up-fill);
  color: var(--hs-market-up);
}

.st-streak {
  display: inline-block;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--hs-market-up-fill);
  color: var(--hs-market-up);
  font-weight: 600;
  font-size: 12px;
}

.st-range-tag {
  display: inline-block;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--hs-bg-inset);
  color: var(--hs-text-secondary);
  font-size: 11.5px;
}

.st-net-val {
  font-weight: 600;
}

.st-cell-industry {
  color: var(--hs-text-secondary);
}

.st-cell-reason {
  max-width: 280px;
  overflow: hidden;
  text-overflow: ellipsis;
  color: var(--hs-text-secondary);
}

/* ---- 连板梯队分组卡片 ---- */
.st-ladder-list {
  display: grid;
  gap: 14px;
  padding: 14px;
}

.st-ladder-group {
  display: grid;
  gap: 10px;
  padding: 12px 14px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-inset);
}

.st-ladder-head {
  display: flex;
  align-items: center;
  gap: 8px;
}

.st-ladder-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
  color: var(--hs-text-primary);
}

.st-ladder-cards {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(210px, 1fr));
  gap: 8px;
}

.st-ladder-card {
  position: relative;
  display: grid;
  gap: 5px;
  padding: 10px 12px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-surface);
  color: var(--hs-text-primary);
  text-align: left;
  font: inherit;
  cursor: pointer;
}

.st-ladder-card:hover {
  border-color: var(--hs-accent);
  background: var(--hs-bg-surface-hover);
  z-index: 6;
}

.st-ladder-card-top {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}

.st-ladder-card-metrics {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  font-size: 12px;
  color: var(--hs-text-secondary);
}

.st-ladder-price {
  font-size: 14px;
  font-weight: 600;
  color: var(--hs-up);
}

.st-ladder-time {
  color: var(--hs-text-muted);
}

.st-ladder-tier {
  font-weight: 600;
  color: var(--hs-text-primary);
}

.st-ladder-card-reason {
  margin: 0;
  font-size: 12px;
  color: var(--hs-text-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.st-ladder-tooltip {
  position: absolute;
  left: 50%;
  bottom: calc(100% + 6px);
  transform: translateX(-50%);
  width: max-content;
  max-width: 280px;
  padding: 7px 10px;
  border-radius: var(--hs-radius-inset);
  background: var(--hs-text-primary);
  color: var(--hs-bg-surface);
  font-size: 12px;
  line-height: 1.45;
  white-space: normal;
  box-shadow: var(--hs-shadow-overlay, 0 6px 20px rgba(0, 0, 0, 0.22));
  opacity: 0;
  pointer-events: none;
  transition: opacity 0.14s ease;
  z-index: 20;
}

.st-ladder-card:hover .st-ladder-tooltip,
.st-ladder-card:focus-visible .st-ladder-tooltip {
  opacity: 1;
}

/* ---- 分页条 ---- */
.st-pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 10px 14px;
  border-top: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-inset);
}

.st-pager-info {
  font-size: 12px;
  color: var(--hs-text-muted);
}

.st-pager-actions {
  display: inline-flex;
  gap: 8px;
}

/* ---- 响应式（手机 390px） ---- */
@media (max-width: 900px) {
  .st-kpi-grid {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }

  .st-toolbar {
    flex-direction: column;
    align-items: stretch;
  }

  .st-search-box {
    width: 100%;
  }
}

@media (max-width: 640px) {
  .st-kpi-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .st-head-right {
    width: 100%;
    justify-content: space-between;
  }

  .st-ladder-cards {
    grid-template-columns: 1fr;
  }
}
</style>
