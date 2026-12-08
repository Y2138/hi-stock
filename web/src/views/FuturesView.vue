<script setup lang="ts">
// 独立「期货」页：按品种查库内合约，切换主连与真实合约，查阅区间日线、主连映射、品种仓单与库存。
// 只读本地已入库数据：目录读一次，所选合约详情按合约与区间读取；页签切换不发请求，也不触发采集。
// 地址是选择的唯一来源（/futures?product=&code=&range=&tab=）：显式代码无效或与品种冲突只提示，不自动改选。
// 区间是日期而不是固定根数；结算、前结算与收盘分列，缺值不拿收盘替代；各数据块各报状态，互不遮挡。
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { apiClient } from "../api/client";
import MarketChart, { type ChartBar } from "../components/MarketChart.vue";
import FuturesCatalogPanel from "../components/FuturesCatalog.vue";
import { beijingTime } from "../utils/format";
import {
  FUTURES_RANGES, buildProducts, changesByDate, coverageStatus, DATASET_LABEL, defaultContractCode, futuresDeepLink,
  isRangeKey, quoteOf, quoteUnitSuffix, rangeDates, seriesLabel, seriesOf, staleBarDate,
  type FuturesBar, type FuturesCatalog, type FuturesContractRow, type FuturesProduct, type FuturesRangeKey, type FuturesTab,
} from "../api/futures";

const TABS = [
  { key: "daily", label: "日线 · 结算与持仓" },
  { key: "mapping", label: "主连映射" },
  { key: "receipts", label: "仓单与库存" },
  { key: "coverage", label: "数据覆盖" },
] as const;
type TabKey = (typeof TABS)[number]["key"];
function isTabKey(value: unknown): value is TabKey {
  return TABS.some((item) => item.key === value);
}

/** 一次取满上限：1 年约 250 根交易日，不能让区间被默认根数静默截断。 */
const DETAIL_LIMIT = 1000;
const EMPTY_CHART: ChartBar[] = [];

const route = useRoute();
const router = useRouter();

const catalog = ref<FuturesCatalog | null>(null);
const catalogLoading = ref(true);
const catalogError = ref("");
const detail = ref<FuturesTab | null>(null);
const detailLoading = ref(false);
const detailError = ref("");
const notice = ref("");
const sheetOpen = ref(false);
let catalogSeq = 0;
let detailSeq = 0;

// ---------------- 地址 → 选择 ----------------

const requestedCode = computed(() => (typeof route.query.code === "string" ? route.query.code.trim() : ""));
const requestedProduct = computed(() => (typeof route.query.product === "string" ? route.query.product.trim() : ""));
const range = computed<FuturesRangeKey>(() => (isRangeKey(route.query.range) ? route.query.range : "3M"));
const tab = computed<TabKey>(() => (isTabKey(route.query.tab) ? route.query.tab : "daily"));

// 地址里的区间或页签不是已登记的值（手改或旧链接）：按默认值显示，并把地址归一，不让地址与所见长期不一致。
watch(() => route.query, (query) => {
  const fix: Record<string, string | undefined> = {};
  if (query.range !== undefined && !isRangeKey(query.range)) fix.range = range.value;
  if (query.tab !== undefined && !isTabKey(query.tab)) fix.tab = tab.value === "daily" ? undefined : tab.value;
  if (Object.keys(fix).length === 0) return;
  const next: Record<string, string> = {};
  for (const [key, value] of Object.entries({ ...query, ...fix })) if (typeof value === "string") next[key] = value;
  void router.replace({ path: "/futures", query: next });
}, { immediate: true });

const products = computed(() => buildProducts(catalog.value));
const batchDate = computed(() => catalog.value?.coverage?.[0]?.target_date ?? null);

function todayBeijing(): string {
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(new Date());
}

function productOf(code: string): FuturesProduct | null {
  return products.value.find((item) => item.code.toUpperCase() === code.toUpperCase()) ?? null;
}

/** 库内目录里的这一行；地址指定的代码不在目录里就为 null（页面照实说明，不改选）。 */
const selectedRow = computed<FuturesContractRow | null>(() => {
  const code = requestedCode.value;
  return code ? (catalog.value?.contracts.find((row) => row.code === code) ?? null) : null;
});

const selectedCode = computed<string>(() => {
  const code = requestedCode.value;
  if (code) return code;
  // 只给了品种：落到该品种现行主连；没有主连就取日线最近的未到期真实合约。
  const product = requestedProduct.value;
  const target = product ? (productOf(product)?.code ?? product) : (products.value.find((item) => item.currentMain)?.code ?? "");
  return target ? (defaultContractCode(products.value, target, todayBeijing()) ?? "") : "";
});

const identityNotice = computed(() => {
  const code = requestedCode.value;
  const product = requestedProduct.value;
  const real = selectedRow.value?.commodity_code ?? null;
  // 目录没读到就无从核对归属：不说「不在目录中」，只说明核对不了。
  if (code && !real && catalogError.value) {
    return `期货目录没有读取成功，无法核对合约 ${code} 的品种归属；按原代码如实读取。`;
  }
  if (code && !real && catalog.value) return `合约 ${code} 不在库内合约目录中：按原代码如实读取，不改选其它合约。`;
  if (code && product && real && real !== product.toUpperCase()) {
    return `地址里的品种 ${product} 与合约 ${code}（品种 ${real}）不一致；按合约原样显示，未自动改选。`;
  }
  if (!code && product && !productOf(product)) {
    return `未知品种 ${product}：库内目录没有这个品种，按原码显示，未改选其它品种。`;
  }
  return "";
});

/** 没有可打开的合约时的说明：区分「目录是空的」和「这个品种没有默认入口」。 */
const emptyText = computed(() => {
  if (catalogLoading.value) return "正在读取期货目录…";
  // 目录没读到不等于目录是空的：说读取失败，不下「没有合约」的结论。
  if (catalogError.value) return "期货目录没有读取成功，暂不能选择合约；可在目录区重新读取。";
  const product = requestedProduct.value ? productOf(requestedProduct.value) : null;
  if (product) return `品种 ${product.code} 没有现行主连，也没有可默认打开的真实合约；可从目录选择历史主连或具体合约。`;
  if (products.value.length > 0) return "库内目录里没有现行主连，可从目录选择历史主连或具体合约。";
  return "库内目录里没有可选的合约。";
});

// ---------------- 读取 ----------------

async function loadCatalog(): Promise<void> {
  const seq = ++catalogSeq;
  catalogLoading.value = true;
  catalogError.value = "";
  const res = await apiClient.get<FuturesCatalog>("/api/futures");
  if (seq !== catalogSeq) return;
  catalogLoading.value = false;
  if (!res.ok) {
    catalogError.value = res.message || "期货目录读取失败";
    return;
  }
  catalog.value = res.data;
}

async function loadDetail(): Promise<void> {
  const code = selectedCode.value;
  const seq = ++detailSeq;
  if (!code) {
    detail.value = null;
    detailError.value = "";
    detailLoading.value = false;
    return;
  }
  if (detail.value && detail.value.contract.code !== code) detail.value = null;
  const { start, end } = rangeDates(range.value, todayBeijing());
  detailLoading.value = true;
  detailError.value = "";
  const res = await apiClient.get<FuturesTab>(
    `/api/futures/${encodeURIComponent(code)}?view=tab&start=${start}&end=${end}&limit=${DETAIL_LIMIT}`,
  );
  // 选择或区间已经变了：旧请求晚回就丢弃，不改写当前视图。
  if (seq !== detailSeq) return;
  detailLoading.value = false;
  if (!res.ok) {
    detailError.value = `${res.message}（${res.code ?? "未知错误"}）`;
    detail.value = null;
    return;
  }
  detail.value = res.data;
}

// 合约或区间变化才重新读取；页签切换只改地址，不发请求。
const detailKey = computed(() => `${selectedCode.value}|${range.value}`);
watch(detailKey, () => { void loadDetail(); }, { immediate: true });

function onDocumentKey(event: KeyboardEvent): void {
  if (event.key === "Escape" && sheetOpen.value) sheetOpen.value = false;
}

onMounted(() => {
  void loadCatalog();
  document.addEventListener("keydown", onDocumentKey);
});
onBeforeUnmount(() => {
  catalogSeq += 1;
  detailSeq += 1;
  document.removeEventListener("keydown", onDocumentKey);
});

// ---------------- 操作：只改地址 ----------------

function navigate(next: { code?: string; range?: FuturesRangeKey; tab?: TabKey }): void {
  const row = next.code !== undefined
    ? (catalog.value?.contracts.find((item) => item.code === next.code) ?? null)
    : selectedRow.value;
  const product = row?.commodity_code ?? requestedProduct.value;
  const code = next.code ?? selectedCode.value;
  const query: Record<string, string> = {};
  if (product) query.product = product;
  if (code) query.code = code;
  query.range = next.range ?? range.value;
  const nextTab = next.tab ?? tab.value;
  if (nextTab !== "daily") query.tab = nextTab;
  sheetOpen.value = false;
  void router.replace({ path: "/futures", query });
}

async function copyLink(): Promise<void> {
  const url = futuresDeepLink(window.location.origin, {
    product: contract.value?.commodity_code ?? (requestedProduct.value || null),
    code: selectedCode.value, range: range.value, tab: tab.value,
  });
  try {
    await navigator.clipboard.writeText(url);
    notice.value = "已复制当前合约的深链。";
  } catch {
    notice.value = "浏览器未授权剪贴板，可直接复制地址栏里的链接。";
  }
}

// ---------------- 展示 ----------------

const contract = computed(() => detail.value?.contract ?? null);
const contractCode = computed(() => contract.value?.code ?? requestedCode.value);
const contractName = computed(() => contract.value?.name ?? selectedRow.value?.name ?? contractCode.value);
const contractSeries = computed(() => {
  const source = selectedRow.value
    ?? (contract.value ? { contract_kind: contract.value.contract_kind, source: contract.value.source } : null);
  return source ? seriesOf(source) : null;
});

const bars = computed<FuturesBar[]>(() => detail.value?.bars.items ?? []);
const quote = computed(() => quoteOf(bars.value));
const changes = computed(() => changesByDate(bars.value));
const tableRows = computed(() => [...bars.value].reverse());
const chartBars = computed<ChartBar[]>(() => bars.value
  .filter((bar) => bar.open !== null && bar.high !== null && bar.low !== null && bar.close !== null)
  .map((bar) => ({
    date: bar.bar_date, open: bar.open!, high: bar.high!, low: bar.low!, close: bar.close!, volume: bar.volume,
    ma5: null, ma10: null, ma20: null, ma60: null, dif: null, dea: null, macd_hist: null,
  })));
const stale = computed(() => staleBarDate(detail.value));
/** 图表报价单位按所选合约的元数据，不写死「元」；元数据没记录就空着，不猜。 */
const chartPriceUnit = computed(() => quoteUnitSuffix(detail.value?.contract.price_unit));
const settlementReason = computed(() => detail.value?.coverage?.rows.find((row) => row.dataset === "settlement")?.gaps.join("；") || "");
/** 同步水位里与当前页签相关的两行；这一批没有该品种记录时为 null。 */
const warrantCoverage = computed(() => detail.value?.coverage?.rows.find((row) => row.dataset === "warehouse_warrant") ?? null);
const continuousCoverage = computed(() => detail.value?.coverage?.rows.find((row) => row.dataset === "continuous") ?? null);

function numText(value: number | null | undefined, digits = 2): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return value.toLocaleString("zh-CN", { maximumFractionDigits: digits });
}
function intText(value: number | null | undefined): string {
  return numText(value, 0);
}
function yiText(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return `${(value / 1e8).toFixed(2)} 亿`;
}
function signed(value: number | null): string {
  if (value === null) return "—";
  return `${value > 0 ? "+" : ""}${value.toFixed(2)}`;
}
function signedPct(value: number | null): string {
  return value === null ? "—" : `${value > 0 ? "+" : ""}${value.toFixed(2)}%`;
}
function arrowOf(value: number | null): string {
  if (value === null || value === 0) return "";
  return value > 0 ? "▲" : "▼";
}
function toneOf(value: number | null): string {
  if (value === null || !Number.isFinite(value) || value === 0) return "";
  return value > 0 ? "up" : "down";
}
function timeText(iso: string | null): string {
  return iso ? beijingTime(iso) : "未记录";
}
function coverageLabel(status: string): string {
  return coverageStatus(status).label;
}
</script>

<template>
  <div class="ft" data-testid="futures-page">
    <header class="ft-page-head">
      <div>
        <p class="muted small ft-eyebrow">市场与远期 / 期货</p>
        <h1 class="page-title">期货 · 品种与合约查阅</h1>
        <p class="muted ft-lede">
          按品种查找，切换主连与真实合约，查阅日线、主连映射、仓单与库存。只读本地已入库数据；数据缺席时说明原因与最新可得日期。
        </p>
      </div>
      <div class="head-actions">
        <button class="btn small" type="button" data-testid="futures-copy-link" @click="copyLink">复制深链</button>
      </div>
    </header>

    <p v-if="notice" class="ft-notice" role="status" data-testid="futures-notice">{{ notice }}</p>

    <div class="ft-layout">
      <div class="ft-catalog-slot" :class="{ open: sheetOpen }">
        <div v-if="catalogLoading" class="empty-box ft-catalog-state" role="status">正在读取品种与合约目录…</div>
        <div v-else-if="catalogError" class="empty-box ft-catalog-state" role="alert">
          {{ catalogError }}
          <button class="btn ghost small" type="button" data-testid="futures-catalog-retry" @click="loadCatalog">重新读取</button>
        </div>
        <FuturesCatalogPanel v-else :products="products" :selected-code="selectedCode" :batch-date="batchDate"
                             @select="(code: string) => navigate({ code })" />
      </div>

      <div v-if="sheetOpen" class="ft-sheet-backdrop" aria-hidden="true" @click="sheetOpen = false"></div>

      <main id="futures-stage" class="ft-stage">
        <button class="btn small ft-sheet-toggle" type="button" :aria-expanded="sheetOpen"
                aria-controls="futures-stage" @click="sheetOpen = !sheetOpen">
          {{ sheetOpen ? "关闭目录" : "切换品种 / 合约" }}
        </button>

        <p v-if="identityNotice" class="ft-warn" role="status" data-testid="futures-identity-notice">{{ identityNotice }}</p>

        <div v-if="!selectedCode" class="empty-box ft-stage-state" role="status" data-testid="futures-empty">
          {{ emptyText }}
        </div>

        <div v-else-if="detailLoading && !detail" class="empty-box ft-stage-state" role="status" data-testid="futures-loading">
          正在读取 {{ selectedCode }} 的库内数据…
        </div>
        <div v-else-if="detailError" class="empty-box ft-stage-state" role="alert" data-testid="futures-detail-error">
          {{ detailError }}
          <button class="btn ghost small" type="button" data-testid="futures-detail-retry" @click="loadDetail">重新读取</button>
        </div>

        <template v-else-if="detail">
          <section class="card ft-contract-card" data-testid="futures-contract-head" :aria-busy="detailLoading">
            <div class="ft-identity">
              <h2>{{ contractName }}</h2>
              <code class="chip">{{ contractCode }}</code>
              <span v-if="contractSeries" class="pill" :class="contractSeries === 'legacy_continuous' ? 'warn' : ''">
                {{ seriesLabel(detail.contract) }}
              </span>
            </div>
            <dl class="ft-facts">
              <div><dt>品种</dt><dd class="num">{{ detail.contract.commodity_code }}</dd></div>
              <div><dt>交易所</dt><dd>{{ detail.contract.exchange ?? "未记录" }}</dd></div>
              <div><dt>报价单位</dt><dd>{{ detail.contract.price_unit ?? "原始报价（单位未记录）" }}</dd></div>
              <div><dt>合约乘数</dt><dd class="num">{{ detail.contract.multiplier === null ? "—" : intText(detail.contract.multiplier) }}</dd></div>
              <div><dt>最小变动</dt><dd class="num">{{ numText(detail.contract.tick_size) }}</dd></div>
              <div><dt>交易单位</dt><dd>{{ detail.contract.trade_unit ?? "未记录" }}</dd></div>
              <div><dt>最后交易日</dt><dd class="num">{{ detail.contract.last_trade_date ?? "未记录" }}</dd></div>
              <div><dt>元数据来源</dt><dd>{{ detail.contract.source ?? "未记录" }}</dd></div>
            </dl>

            <template v-if="quote.latest">
              <div class="ft-quote" data-testid="futures-quote">
                <span class="ft-price num" :class="toneOf(quote.changePct)">{{ numText(quote.latest.close) }}</span>
                <span v-if="quote.changePct !== null" class="ft-change num" :class="toneOf(quote.changePct)">
                  {{ arrowOf(quote.changePct) }} {{ signed(quote.changeAbs) }}（{{ signedPct(quote.changePct) }}）
                </span>
                <span v-else class="muted num small">缺前一根收盘，不算涨跌</span>
              </div>
              <p class="muted small num ft-quote-meta">
                开 {{ numText(quote.latest.open) }} · 高 {{ numText(quote.latest.high) }} · 低 {{ numText(quote.latest.low) }}
                · 结算 {{ numText(quote.latest.settlement) }} · 前结算 {{ numText(quote.latest.prev_settlement) }}
              </p>
              <p class="muted small num ft-quote-meta">
                成交量 {{ intText(quote.latest.volume) }} 手 · 持仓量 {{ intText(quote.latest.open_interest) }} 手 · 成交额 {{ yiText(quote.latest.turnover) }}
              </p>
              <p class="muted small num ft-quote-meta" data-testid="futures-quote-source">
                日线日 {{ quote.latest.bar_date }} · {{ quote.latest.adjustment === "none" ? "原始价（不复权）" : `复权口径 ${quote.latest.adjustment ?? "未记录"}` }}
                · 来源 {{ quote.latest.channel ?? "未记录" }} · 抓取 {{ timeText(quote.latest.fetched_at) }}
              </p>
            </template>

            <p v-if="stale" class="ft-warn" role="status" data-testid="futures-stale">
              行情较旧：库内这份合约的最新日线是 {{ stale.latest }}，这一批同步的目标日是 {{ stale.expected }}。
            </p>
            <p v-if="detail.bars.state === 'empty' && !detailLoading" class="muted small" data-testid="futures-no-bars">
              所选区间没有已入库的日线；本页只读已入库数据，不触发采集。
            </p>
          </section>

          <div class="ft-toolbar">
            <div class="tabs" role="group" aria-label="区间">
              <button v-for="item in FUTURES_RANGES" :key="item.key" type="button" class="tab"
                      :class="{ active: range === item.key }" :aria-pressed="range === item.key"
                      :data-testid="`futures-range-${item.key}`" @click="navigate({ range: item.key })">
                {{ item.label }}
              </button>
            </div>
            <div class="tabs" role="tablist" aria-label="数据页签">
              <button v-for="item in TABS" :key="item.key" type="button" class="tab" role="tab"
                      :class="{ active: tab === item.key }" :aria-selected="tab === item.key"
                      :data-testid="`futures-tab-${item.key}`" @click="navigate({ tab: item.key })">
                {{ item.label }}
              </button>
            </div>
          </div>

          <!-- 日线：图表与明细共用同一份详情 -->
          <section v-if="tab === 'daily'" class="card ft-panel" role="tabpanel" data-testid="futures-daily">
            <div v-if="detail.bars.state === 'error'" class="empty-box ft-block-state" role="alert">
              {{ detail.bars.message }}
              <button class="btn ghost small" type="button" @click="loadDetail">重新读取</button>
            </div>
            <template v-else-if="detail.bars.state === 'ok'">
              <MarketChart :bars="chartBars.length ? chartBars : EMPTY_CHART" :show-macd="false" :price-unit="chartPriceUnit"
                           volume-unit="手" :height="380" />
              <p class="muted small num ft-note" data-testid="futures-bars-note">
                区间 {{ detail.range.start ?? "最早" }} 至 {{ detail.range.end ?? "最新" }} 共返回 {{ detail.bars.returned }} 根日线
                <template v-if="detail.bars.truncated">
                  （区间内共 {{ detail.bars.total_in_range ?? "多" }} 根，只显示最新 {{ detail.bars.returned }} 根；缩短区间可看更早的日线）
                </template>
                · 本地不提供期货均线与 MACD，缺失不补算。
              </p>
              <p v-if="detail.bars.settlement === 'missing'" class="muted small ft-note" data-testid="futures-settlement-missing">
                <template v-if="settlementReason">结算价与前结算价缺席：{{ settlementReason }}。</template>
                <template v-else>结算价与前结算价缺席，当前日K来源不提供；未用收盘替代。</template>
              </p>
              <div class="table-scroll" role="region" aria-label="日线明细" tabindex="0">
                <table class="table ft-table" data-testid="futures-bars-table">
                  <thead>
                    <tr>
                      <th>交易日</th><th>开盘</th><th>最高</th><th>最低</th><th>收盘</th><th>涨跌幅</th>
                      <th>结算价</th><th>前结算</th><th>成交量（手）</th><th>持仓量（手）</th><th>成交额</th><th>来源</th>
                    </tr>
                  </thead>
                  <tbody>
                    <tr v-for="bar in tableRows" :key="bar.bar_date">
                      <td class="num">{{ bar.bar_date }}</td>
                      <td class="num">{{ numText(bar.open) }}</td>
                      <td class="num">{{ numText(bar.high) }}</td>
                      <td class="num">{{ numText(bar.low) }}</td>
                      <td class="num">{{ numText(bar.close) }}</td>
                      <td class="num" :class="toneOf(changes.get(bar.bar_date) ?? null)">{{ signedPct(changes.get(bar.bar_date) ?? null) }}</td>
                      <td class="num">{{ numText(bar.settlement) }}</td>
                      <td class="num">{{ numText(bar.prev_settlement) }}</td>
                      <td class="num">{{ intText(bar.volume) }}</td>
                      <td class="num">{{ intText(bar.open_interest) }}</td>
                      <td class="num">{{ yiText(bar.turnover) }}</td>
                      <td class="muted">{{ bar.channel ?? "未记录" }}</td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </template>
            <p v-else class="muted ft-block-text">所选区间没有已入库的日线。</p>
          </section>

          <!-- 主连映射：只回报已落库的记录与观察到的变化 -->
          <section v-else-if="tab === 'mapping'" class="card ft-panel" role="tabpanel" data-testid="futures-mapping">
            <div class="card-head">
              <h2>{{ detail.mapping.direction === "continuous" ? "主连对应的真实合约" : "引用这份真实合约的连续合约" }}</h2>
              <span v-if="detail.mapping.state === 'ok'" class="pill">
                {{ detail.mapping.first_date }} 至 {{ detail.mapping.last_date }} · {{ detail.mapping.returned }} 条记录
              </span>
            </div>
            <div v-if="detail.mapping.state === 'error'" class="empty-box ft-block-state" role="alert">
              {{ detail.mapping.message }}
              <button class="btn ghost small" type="button" @click="loadDetail">重新读取</button>
            </div>
            <template v-else-if="detail.mapping.state === 'ok'">
              <p class="muted small ft-note">
                {{ detail.mapping.direction === "continuous"
                  ? `只列已落库的映射记录：没有记录的日期不推断对应合约。共观察到 ${detail.mapping.distinct_underlyings} 个不同的真实合约。`
                  : "只列已落库的、把这份真实合约作为底层合约的连续合约记录；没有记录不代表它不是主力，也可能是映射尚未入库。" }}
              </p>
              <h3 class="ft-sub">观察到的映射变化</h3>
              <ul v-if="detail.mapping.changes.length" class="list ft-changes" data-testid="futures-mapping-changes">
                <li v-for="change in detail.mapping.changes" :key="change.trade_date">
                  <span class="num">记录日 {{ change.trade_date }}</span>：从 {{ change.from_code }} 变为 {{ change.to_code }}
                </li>
              </ul>
              <p v-else class="muted small ft-note">
                所选区间的记录里底层合约没有变化；这不等于未发生换月，只说明库内记录如此。
              </p>
              <p class="muted small ft-note">变化只描述相邻两条记录的底层合约不同，不是推断出的换月日或任期。</p>
              <div class="table-scroll" role="region" aria-label="主连映射明细" tabindex="0">
                <table class="table ft-table" data-testid="futures-mapping-table">
                  <thead>
                    <tr><th>记录日</th><th>连续合约</th><th>对应真实合约</th><th>方法</th><th>说明</th><th>来源</th><th>抓取时间</th></tr>
                  </thead>
                  <tbody>
                    <tr v-for="row in detail.mapping.items" :key="row.trade_date + row.method_code">
                      <td class="num">{{ row.trade_date }}</td>
                      <td class="num">{{ row.continuous_code }}</td>
                      <td class="num">
                        <button v-if="row.underlying_code !== detail.contract.code" type="button" class="link-code"
                                @click="navigate({ code: row.underlying_code })">{{ row.underlying_code }}</button>
                        <span v-else>{{ row.underlying_code }}</span>
                      </td>
                      <td class="muted num">{{ row.method_code }}</td>
                      <td class="ft-wrap">{{ row.roll_reason ?? "未记录" }}</td>
                      <td class="muted">{{ row.source ?? "未记录" }}</td>
                      <td class="muted num">{{ timeText(row.fetched_at) }}</td>
                    </tr>
                  </tbody>
                </table>
              </div>
              <p v-if="detail.mapping.truncated" class="muted small ft-note">记录较多，只显示最新 {{ detail.mapping.returned }} 条；缩短区间可看更早的记录。</p>
            </template>
            <template v-else>
              <p class="muted ft-block-text" data-testid="futures-mapping-empty">
                {{ detail.mapping.direction === "continuous"
                  ? "所选区间没有这份连续合约的已落库映射记录。"
                  : "所选区间没有连续合约引用这份真实合约的记录。" }}
              </p>
              <p v-for="gap in continuousCoverage?.gaps ?? []" :key="gap" class="muted small ft-note">{{ gap }}</p>
            </template>
          </section>

          <!-- 仓单与库存：两个独立区块，各自标时点 -->
          <section v-else-if="tab === 'receipts'" class="ft-receipts" role="tabpanel" data-testid="futures-receipts">
            <div class="card ft-panel">
              <div class="card-head">
                <h2>品种仓单 · {{ detail.product_receipts.product_code }}</h2>
                <span v-if="detail.product_receipts.latest_report_date" class="pill">最新报告日 {{ detail.product_receipts.latest_report_date }}</span>
              </div>
              <div v-if="detail.product_receipts.state === 'error'" class="empty-box ft-block-state" role="alert">
                {{ detail.product_receipts.message }}
                <button class="btn ghost small" type="button" @click="loadDetail">重新读取</button>
              </div>
              <template v-else-if="detail.product_receipts.state === 'ok'">
                <p class="muted small ft-note">
                  按品种取数，保留每行的原来源合约与来源（{{ detail.product_receipts.distinct_sources.join("、") }}）；原始数量单位未披露，不作换算；同日多来源不求和，也不当作总库存。
                </p>
                <div class="table-scroll" role="region" aria-label="品种仓单明细" tabindex="0">
                  <table class="table ft-table" data-testid="futures-receipts-table">
                    <thead>
                      <tr><th>报告日</th><th>原来源合约</th><th>仓单数量</th><th>日变动</th><th>折合手数</th><th>来源</th><th>抓取时间</th></tr>
                    </thead>
                    <tbody>
                      <tr v-for="row in detail.product_receipts.items" :key="row.report_date + row.external_code + (row.source ?? '')">
                        <td class="num">{{ row.report_date }}</td>
                        <td class="num">{{ row.external_code }}</td>
                        <td class="num">{{ numText(row.amount) }}</td>
                        <td class="num">{{ numText(row.amount_change) }}</td>
                        <td class="num">{{ numText(row.equivalent_lots) }}</td>
                        <td class="muted">{{ row.source ?? "未记录" }}</td>
                        <td class="muted num">{{ timeText(row.fetched_at) }}</td>
                      </tr>
                    </tbody>
                  </table>
                </div>
                <p v-if="detail.product_receipts.truncated" class="muted small ft-note">记录较多，只显示最新 {{ detail.product_receipts.returned }} 条。</p>
              </template>
              <p v-else class="muted ft-block-text" data-testid="futures-receipts-empty">
                所选区间没有该品种已入库的仓单记录。
                <template v-if="warrantCoverage">
                  同步水位：{{ coverageLabel(warrantCoverage.status) }} · 最新可得日 {{ warrantCoverage.latest_date ?? "无" }}。
                </template>
                <template v-else>本批无水位：最近一次同步批次没有该品种的仓单记录。</template>
              </p>
            </div>

            <div class="card ft-panel">
              <div class="card-head">
                <h2>品种总库存 · {{ detail.contract.commodity_code }}</h2>
                <span v-if="detail.product_inventory.series" class="pill">读取时点 {{ detail.product_inventory.series.as_of }}</span>
              </div>
              <div v-if="detail.product_inventory.state === 'error'" class="empty-box ft-block-state" role="alert">
                {{ detail.product_inventory.message }}
                <button class="btn ghost small" type="button" @click="loadDetail">重新读取</button>
              </div>
              <template v-else-if="detail.product_inventory.series">
                <p class="muted small num ft-note">
                  序列 {{ detail.product_inventory.series.series_code }} · {{ detail.product_inventory.series.frequency }} · 单位 {{ detail.product_inventory.series.unit }}
                  · 来源 {{ detail.product_inventory.series.source }} · 修订口径 {{ detail.product_inventory.series.revision_policy }}
                </p>
                <p class="ft-inventory-latest num" data-testid="futures-inventory-latest">
                  最新 {{ numText(detail.product_inventory.series.latest_value) }} {{ detail.product_inventory.series.unit }}
                  <span class="muted small">· 报告期 {{ detail.product_inventory.series.latest_period ?? "—" }} · 发布 {{ timeText(detail.product_inventory.series.latest_published_at) }}</span>
                </p>
                <p v-for="gap in detail.product_inventory.series.breaks" :key="gap.from + gap.to" class="ft-warn" role="status">
                  记录不连续：{{ gap.from }} 之后直到 {{ gap.to }} 没有已发布的记录，未补点。
                </p>
                <div class="table-scroll" role="region" aria-label="品种总库存明细" tabindex="0">
                  <table class="table ft-table" data-testid="futures-inventory-table">
                    <thead><tr><th>报告期</th><th>总库存</th><th>发布时间</th><th>修订号</th></tr></thead>
                    <tbody>
                      <tr v-for="row in detail.product_inventory.series.observations" :key="row.period_end + row.published_at">
                        <td class="num">{{ row.period_end }}</td>
                        <td class="num">{{ numText(row.value) }}</td>
                        <td class="muted num">{{ timeText(row.published_at) }}<template v-if="row.synthetic_initial_published_at">（回补假设）</template></td>
                        <td class="num">{{ row.revision_no }}</td>
                      </tr>
                    </tbody>
                  </table>
                </div>
                <p class="muted small ft-note">
                  只取读取时点之前已发布的最新一版；报告期与发布时间分别列出，抓取时间不冒充发布时间。
                  <template v-if="detail.product_inventory.series.truncated">记录较多，只显示最新 {{ detail.product_inventory.series.returned }} 期。</template>
                </p>
              </template>
              <p v-else class="muted ft-block-text" data-testid="futures-inventory-empty">{{ detail.product_inventory.message || "该品种没有已接入的总库存序列。" }}</p>
            </div>
          </section>

          <!-- 数据覆盖：逐数据集水位与缺口 -->
          <section v-else class="card ft-panel" role="tabpanel" data-testid="futures-coverage">
            <div class="card-head">
              <h2>数据覆盖与缺项 · {{ detail.contract.commodity_code }}</h2>
              <span v-if="detail.coverage" class="pill">同步批次目标日 {{ detail.coverage.target_date }}</span>
            </div>
            <p v-if="!detail.coverage" class="muted ft-block-text" data-testid="futures-coverage-none">
              本批无水位：最近一次同步批次没有该品种的记录，不据此判断「未接入」。
            </p>
            <div v-else class="table-scroll" role="region" aria-label="同步水位" tabindex="0">
              <table class="table ft-table" data-testid="futures-coverage-table">
                <thead><tr><th>数据集</th><th>状态</th><th>预期 / 写入</th><th>最新可得日</th><th>来源</th><th>缺口说明</th></tr></thead>
                <tbody>
                  <tr v-for="row in detail.coverage.rows" :key="row.dataset">
                    <td>{{ DATASET_LABEL[row.dataset] ?? row.dataset }}</td>
                    <td><span class="pill" :class="coverageStatus(row.status).tone">{{ coverageLabel(row.status) }}</span></td>
                    <td class="num">{{ row.expected_count ?? "—" }} / {{ row.written_count ?? "—" }}</td>
                    <td class="num">{{ row.latest_date ?? "无" }}</td>
                    <td class="muted">{{ row.source ?? "未记录" }}</td>
                    <td class="ft-wrap muted">{{ row.gaps.length ? row.gaps.join("；") : "—" }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </section>
        </template>
      </main>
    </div>
  </div>
</template>

<style scoped>
.ft { display: flex; flex-direction: column; gap: 14px; min-width: 0 }
.ft-page-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; flex-wrap: wrap }
.ft-eyebrow { margin: 0 0 2px }
.ft-lede { max-width: 72ch; margin: 6px 0 0; font-size: 13px }
.ft-notice, .ft-warn {
  margin: 0; padding: 8px 12px; font-size: 13px; border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-accent-border); background: var(--hs-accent-soft); color: var(--hs-text-primary);
}
.ft-warn { border-color: var(--hs-status-warn); color: var(--hs-status-warn) }
.ft-layout { display: grid; grid-template-columns: 292px minmax(0, 1fr); gap: 14px; align-items: start }
.ft-stage { display: flex; flex-direction: column; gap: 12px; min-width: 0 }
.ft-sheet-toggle, .ft-sheet-backdrop { display: none }
.ft-catalog-state, .ft-stage-state, .ft-block-state { font-size: 13px }
.ft-stage-state .btn, .ft-block-state .btn, .ft-catalog-state .btn { margin-left: 8px }
.ft-contract-card { display: flex; flex-direction: column; gap: 8px }
.ft-identity { display: flex; align-items: center; flex-wrap: wrap; gap: 8px }
.ft-identity h2 { margin: 0; font-size: 17px }
.ft-facts {
  display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 8px 14px; margin: 0;
  padding: 10px 12px; background: var(--hs-bg-inset); border-radius: var(--hs-radius-inset);
}
.ft-facts div { display: flex; flex-direction: column; gap: 2px; min-width: 0 }
.ft-facts dt { font-size: 11px; letter-spacing: 0.04em; color: var(--hs-text-muted) }
.ft-facts dd { margin: 0; font-size: 13px; color: var(--hs-text-primary); overflow-wrap: anywhere }
.ft-quote { display: flex; align-items: baseline; flex-wrap: wrap; gap: 12px }
.ft-price { font-size: 30px; font-weight: 700; line-height: 1.1; letter-spacing: -0.02em; color: var(--hs-text-primary) }
.ft-change { font-size: 13px }
.ft-price.up, .ft-change.up, td.up { color: var(--hs-market-up) }
.ft-price.down, .ft-change.down, td.down { color: var(--hs-market-down) }
.ft-quote-meta { margin: 0 }
.ft-toolbar { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap }
.ft-panel { display: flex; flex-direction: column; gap: 10px }
.ft-panel h2 { margin: 0; font-size: 15px }
.ft-sub { margin: 4px 0 0; font-size: 13px; color: var(--hs-text-secondary) }
.ft-note { margin: 0; line-height: 1.6 }
.ft-block-text { margin: 0; font-size: 13px }
.ft-changes { font-size: 13px }
/* 仓单与库存是两个独立区：容器放得下两张宽卡才并排，否则上下堆叠，表格不在半宽卡里横向滚动。 */
.ft-receipts { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 560px), 1fr)); gap: 12px; align-items: start }
.ft-inventory-latest { margin: 0; font-size: 18px; font-weight: 600 }
.ft-table th, .ft-table td { white-space: nowrap }
.ft-wrap { white-space: normal; overflow-wrap: anywhere; min-width: 12rem }
.link-code {
  padding: 0; border: none; background: none; cursor: pointer; font: inherit; font-variant-numeric: tabular-nums;
  color: var(--hs-accent-text); text-decoration: underline; text-underline-offset: 3px;
}
.link-code:focus-visible, .ft-sheet-toggle:focus-visible { outline: 2px solid var(--hs-accent); outline-offset: 2px }
@media (max-width: 1279px) {
  .ft-facts { grid-template-columns: repeat(3, minmax(0, 1fr)) }
}
@media (max-width: 1023px) {
  .ft-layout { grid-template-columns: minmax(0, 1fr) }
  .ft-sheet-toggle { display: inline-flex; align-self: flex-start }
  .ft-sheet-backdrop { display: block; position: fixed; inset: 0; z-index: 65; background: rgba(0, 0, 0, 0.35) }
  .ft-catalog-slot {
    display: none; position: fixed; z-index: 70; top: 0; left: 0; bottom: 0; width: min(340px, 86vw);
    overflow: auto; background: var(--hs-bg-popover);
  }
  .ft-catalog-slot.open { display: block }
  .ft-catalog-slot :deep(.ft-catalog) { border: none; box-shadow: none; border-radius: 0; min-height: 100% }
}
@media (max-width: 767px) {
  .ft-price { font-size: 26px }
  .ft-facts { grid-template-columns: repeat(2, minmax(0, 1fr)) }
  .ft-toolbar { flex-direction: column; align-items: stretch }
  .ft-toolbar .tabs { overflow-x: auto }
  .ft-sheet-toggle { min-height: 44px }
}
</style>
