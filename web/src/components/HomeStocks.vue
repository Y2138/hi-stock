<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { apiClient } from '../api/client';
import { quoteTime } from '../api/manual-research';
import { instrumentName, namedText } from '../utils/instrument-names';
import { openMarketDrawer } from '../utils/market-drawer';
import { boardNames, changeCell, type BoardRef } from './watch/watch-format';
import {
  dayQuotes, originalRatio, priceZoneStatus, rankedReview, sectorStocks, stockRisk,
  type HomeSector, type HomeStock, type PlanZone, type StockQuote, type StockView,
} from '../utils/home-stocks';

const props = defineProps<{ day: string; historical: boolean; sectorRun: string; refreshKey: number; quoteKey?: string }>();
const emit = defineEmits<{ risks: [items: string[]] }>();
const tabs = { sector: '重点机会', watch: '我的自选' };
const tab = ref<keyof typeof tabs>('sector');
const rows = ref<HomeStock[]>([]);
const quotes = ref(new Map<string, StockQuote>());
const loading = ref(false);
const pricing = ref(false);
const error = ref('');
const priceError = ref('');
const note = ref('');
const open = ref('');
const watchLimit = ref(10);
const retry = ref(0);
const reportLink = ref('');

const visible = computed(() => (tab.value === 'sector' ? rows.value : rows.value.slice(0, watchLimit.value)));
const missing = computed(() => rows.value.filter(row => !quotes.value.has(row.code)).length);
const overview = computed(() => (tab.value === 'watch' ? '/watch' : reportLink.value || `/sectors?date=${props.day}`));

interface WatchItem {
  id: string; instrument_code: string; instrument_name: string; active: boolean; boards?: BoardRef[];
  daily_enabled: boolean; note?: string | null; change_pct_60d?: number | null; quote?: { date: string };
}
interface WatchHistory {
  run_id: string; date: string; status: string;
  branches?: { agent_id: string; status: string; output?: { summary: string; invalidation: string; counter_evidence: string[] } }[];
}

watch(() => [props.day, props.historical, props.sectorRun, tab.value], () => {
  open.value = '';
  watchLimit.value = 10;
}, { flush: 'sync' });

watch(() => [props.day, props.historical, props.sectorRun, props.refreshKey, tab.value, retry.value], async (_, __, onCleanup) => {
  let cancelled = false;
  onCleanup(() => { cancelled = true; });
  const { day, historical, sectorRun } = props;
  rows.value = []; quotes.value = new Map(); error.value = ''; priceError.value = ''; note.value = ''; reportLink.value = '';
  loading.value = false; pricing.value = false; emit('risks', []);
  if (!day) return;
  if (tab.value !== 'sector' && historical) {
    note.value = '未保存所选日的自选名单，历史回看不展示当前名单。';
    return;
  }
  loading.value = true;
  if (tab.value === 'sector') {
    if (!sectorRun) {
      note.value = '暂无适用的板块研究，可切换到我的自选。';
      loading.value = false;
      return;
    }
    const r = await apiClient.get<HomeSector>(`/api/workbench/analysis/sector/runs/${encodeURIComponent(sectorRun)}`);
    if (cancelled) return;
    if (!r.ok) error.value = r.message;
    else if (r.data.run.run_id !== sectorRun || !r.data.run.target_date || r.data.run.target_date > day) {
      error.value = '板块批次与所选日期不匹配。';
    } else {
      rows.value = sectorStocks(r.data, day, sectorRun);
      const { run, review } = r.data;
      reportLink.value = `/sectors?date=${run.target_date}&run=${sectorRun}`;
      const source = `板块 #${sectorRun} · ${run.formal ? '正式' : '非正式'}${run.status === 'partial' ? ' · 部分完成' : ''}`;
      const applies = rows.value[0]?.views[0]?.applies || r.data.for_date;
      note.value = source + (applies ? ` · 适用 ${applies}` : '');
      if (review?.status === 'pending') note.value += ' · 主 Agent 复核中，精选待发布。';
      else if (review?.status === 'failed') error.value = `主 Agent 复核失败，暂无精选结果。${review.error || ''}`;
      else if (review) {
        note.value += rows.value.length ? ' · 主 Agent 精选' : ' · 本次复核暂无适用的精选标的';
        if (rows.value.length < rankedReview(review).length) note.value += ' · 部分标的缺少对应日期或已完成的派别来源';
        if (review.shortfall) note.value += ` · ${namedText(review.shortfall)}`;
      } else if ((r.data.branches ?? []).some(b => b.completed && Boolean(b.shortlist))) {
        note.value += rows.value.length ? ' · 各派自对比精选' : ' · 各派初选对比后暂无精选标的';
      } else if (!rows.value.length) note.value += ' · 暂无适用的候选';
    }
  } else {
    const r = await apiClient.get<WatchItem[]>('/api/workbench/watch');
    if (cancelled) return;
    if (!r.ok) error.value = r.message;
    else {
      const active = r.data.filter(i => i.active);
      rows.value = active.slice(0, 100).map(i => ({
        code: i.instrument_code,
        name: i.instrument_name || i.instrument_code,
        watchId: i.id,
        board: boardNames(i.boards).broad,
        views: [],
        daily: i.daily_enabled,
        note: i.note,
        change60: i.quote?.date === day ? i.change_pct_60d : null,
      }));
      note.value = active.length ? '展开查看最近研究及各方观点。' : '暂无自选标的。';
      if (active.length > 100) note.value += ' 仅展示前 100 只。';
    }
  }
  loading.value = false;
}, { immediate: true });

watch([rows, () => props.quoteKey], async (_, __, onCleanup) => {
  let cancelled = false;
  onCleanup(() => { cancelled = true; });
  const day = props.day;
  if (!rows.value.length) return;
  pricing.value = true;
  const codes = rows.value.slice(0, 100).map(row => row.code).join(',');
  const r = await apiClient.get<{ items: StockQuote[] }>(`/api/workbench/home/quotes?date=${encodeURIComponent(day)}&codes=${encodeURIComponent(codes)}`);
  if (cancelled) return;
  pricing.value = false;
  priceError.value = r.ok ? '' : r.message;
  quotes.value = r.ok ? dayQuotes(r.data.items ?? [], day) : new Map();
  emit('risks', rows.value.map(row => stockRisk(row, day, quotes.value.get(row.code))).filter(Boolean));
}, { immediate: true });

const history = ref<StockView[]>([]);
const historyState = ref('');
const selectedId = computed(() => rows.value.find(row => row.code === open.value)?.watchId);
watch(() => [selectedId.value, tab.value, props.day, props.historical], async (_, __, onCleanup) => {
  let cancelled = false;
  onCleanup(() => { cancelled = true; });
  history.value = []; historyState.value = '';
  if (!open.value || tab.value !== 'watch' || props.historical) return;
  const id = selectedId.value;
  if (!id) return;
  historyState.value = '读取研究中…';
  const r = await apiClient.get<WatchHistory[]>(`/api/workbench/watch/items/${encodeURIComponent(id)}/history?limit=1`);
  if (cancelled) return;
  if (!r.ok) { historyState.value = r.message; return; }
  const run = r.data[0];
  if (run?.date && run.date <= props.day && ['success', 'partial'].includes(run.status)) {
    for (const b of run.branches ?? []) if (b.status === 'success' && b.output) {
      history.value.push({
        date: run.date,
        source: `Agent #${b.agent_id} · 研究 #${run.run_id}`,
        reason: b.output.summary,
        risk: b.output.invalidation,
        counter: b.output.counter_evidence,
        link: `/watch?item=${id}&date=${run.date}&run=${run.run_id}`,
      });
    }
  }
  historyState.value = history.value.length ? '' : '最近一次研究暂无可读结论。';
});

function planOf(row: HomeStock): PlanZone | null {
  return row.selection?.plan ?? row.views[0]?.plan ?? null;
}
function stopOf(row: HomeStock): number | null {
  const stop = planOf(row)?.stop ?? row.views[0]?.entry?.stop_price;
  return typeof stop === 'number' && stop > 0 ? stop : null;
}
function scoreOf(row: HomeStock): number | null {
  const score = planOf(row)?.entry_score ?? row.views[0]?.score;
  return typeof score === 'number' && score > 0 ? score : null;
}
function zoneText(plan?: PlanZone | null): string {
  if (!plan) return '';
  if (plan.low && plan.high) return `${plan.window || '盘中'} ${plan.low.toFixed(2)}–${plan.high.toFixed(2)}`;
  return plan.window || '';
}
function cleanCondition(row: HomeStock): string {
  const raw = namedText(row.selection?.condition || row.views[0]?.condition || row.views[0]?.entry?.condition || '未记录介入条件');
  if (zoneText(planOf(row)) && raw.startsWith('次日')) {
    const idx = raw.indexOf('；');
    if (idx > 0 && idx < raw.length - 1) return raw.slice(idx + 1).trim();
  }
  return raw;
}
function cleanRisk(row: HomeStock): string {
  return namedText(row.selection?.risk || row.views[0]?.risk || row.views[0]?.entry?.invalidation || '未记录风险');
}
function badgeList(row: HomeStock): { text: string; top: boolean }[] {
  const tags = row.views
    .filter(v => v.branchShort)
    .map(v => ({
      text: v.rank ? `${v.branchShort} #${v.rank}` : v.branchShort!,
      top: v.rank === 1,
    }));
  if (tags.length) return tags;
  if (row.selection?.rank) return [{ text: `#${row.selection.rank}`, top: row.selection.rank === 1 }];
  return [];
}
function openStock(code: string, name: string) {
  openMarketDrawer({ code, name: instrumentName(code, name), kind: 'stock' });
}

const cells = computed(() => visible.value.map(row => {
  const quote = quotes.value.get(row.code);
  const view = row.views[0];
  const plan = planOf(row);
  const stop = stopOf(row);
  const zone = tab.value === 'sector' ? priceZoneStatus(quote, plan, stop) : null;
  return {
    row,
    quote,
    view,
    plan,
    stop,
    score: scoreOf(row),
    zone,
    badges: badgeList(row),
    change: changeCell(quote?.change_pct),
    warning: stockRisk(row, props.day, quote),
  };
}));

const zoneSummary = computed(() => {
  if (tab.value !== 'sector') return [];
  const counts = { in_zone: 0, above_zone: 0, below_zone: 0, stop_hit: 0 };
  for (const c of cells.value) {
    if (c.zone) counts[c.zone.code] += 1;
  }
  return [
    counts.in_zone ? { code: 'in_zone', label: `已入区间 ${counts.in_zone}`, tone: 'ok' } : null,
    counts.above_zone ? { code: 'above_zone', label: `越区不追 ${counts.above_zone}`, tone: 'warn' } : null,
    counts.below_zone ? { code: 'below_zone', label: `低于区间 ${counts.below_zone}`, tone: 'muted' } : null,
    counts.stop_hit ? { code: 'stop_hit', label: `破止损位 ${counts.stop_hit}`, tone: 'danger' } : null,
  ].filter(Boolean) as { code: string; label: string; tone: string }[];
});
</script>

<template>
  <section class="card home-stocks" aria-label="个股机会与风险" data-testid="home-stocks">
    <header class="hs-head">
      <h2>重点个股</h2>
      <div role="group" aria-label="标的范围" class="switches">
        <button v-for="(title, key) in tabs" :key="key" type="button" :aria-pressed="tab === key" @click="tab = key">{{ title }}</button>
      </div>
      <div v-if="zoneSummary.length" class="zone-summary num" aria-label="盘中价位状态汇总">
        <span v-for="item in zoneSummary" :key="item.code" class="zone-chip" :class="item.tone">{{ item.label }}</span>
      </div>
      <RouterLink v-if="!historical || tab === 'sector'" :to="overview" class="head-link">{{ tab === 'sector' ? '板块分析' : tabs[tab] }} →</RouterLink>
    </header>

    <p v-if="loading" role="status">读取{{ tabs[tab] }}中…</p>
    <p v-if="error || priceError" role="alert" class="err-line">{{ error || `行情读取失败，${priceError}` }} <button type="button" class="btn small" @click="retry++">重读</button></p>
    <p v-if="note" class="caption">
      {{ note }}
      <template v-if="rows.length">
        · {{ rows.length }} 只 · {{ day }} 行情<span v-if="pricing">读取中…</span><span v-else-if="missing && !priceError">缺 {{ missing }} 只</span>
      </template>
    </p>

    <!-- 重点机会：全量紧凑双列交易卡（确定性盘中价位状态徽章，不截断、不堆文字墙） -->
    <div v-if="tab === 'sector' && cells.length" class="pick-grid" data-testid="home-pick-grid">
      <article
        v-for="{ row, quote, view, plan, stop, score, zone, badges, change, warning } in cells"
        :key="row.code"
        class="pick-card"
        :class="{ 'is-in-zone': zone?.code === 'in_zone', 'is-stop': zone?.code === 'stop_hit' }"
        data-testid="home-pick-card"
      >
        <div class="pick-top">
          <div class="pick-id">
            <span
              v-for="b in badges"
              :key="b.text"
              class="branch-chip num"
              :class="{ top: b.top }"
            >{{ b.text }}</span>
            <button type="button" class="stock-name" @click="openStock(row.code, row.name)">{{ row.name }}</button>
            <code class="stock-code num">{{ row.code }}</code>
          </div>
          <div class="pick-right">
            <span v-if="quote" class="quote num">
              <strong>{{ quote.price.toFixed(2) }}</strong>
              <span :class="change.cls">{{ change.text }}</span>
            </span>
            <span v-else class="muted quote">{{ pricing ? '读取中…' : '缺行情' }}</span>
            <span v-if="zone" class="zone-badge" :class="zone.tone" :title="zone.detail" data-testid="price-zone-badge">{{ zone.label }}</span>
          </div>
        </div>

        <div class="plan-strip num">
          <span v-if="score" class="metric accent">推荐 {{ score }}</span>
          <span v-if="zoneText(plan)" class="metric">{{ zoneText(plan) }}</span>
          <span v-if="stop" class="metric">止损 {{ stop.toFixed(2) }}</span>
          <span v-if="originalRatio(view?.entry)" class="metric">盈亏比 {{ originalRatio(view?.entry) }}</span>
          <span v-if="row.board" class="metric muted">{{ row.board }}</span>
          <span v-if="quote" class="metric-time muted">{{ quoteTime(quote.as_of).slice(11, 16) }}</span>
        </div>

        <div class="pick-rules">
          <p class="rule"><b class="rule-k">介入</b><span class="clamp-2">{{ cleanCondition(row) }}</span></p>
          <p class="rule">
            <b class="rule-k risk-k">风控</b>
            <span class="clamp-1 muted"><span v-if="warning" class="alert-inline">{{ warning }} · </span>{{ cleanRisk(row) }}</span>
          </p>
        </div>

        <details class="pick-detail">
          <summary>
            <span>展开依据与反证{{ row.views.length > 1 ? `（${row.views.length} 派共振）` : '' }}</span>
            <RouterLink v-if="view?.link" :to="view.link" class="detail-jump" @click.stop>板块详情 →</RouterLink>
          </summary>
          <div class="detail-body">
            <div v-for="(v, i) in row.views" :key="i" class="opinion">
              <div class="opinion-head">
                <strong>{{ v.source }}</strong>
                <span class="muted num">{{ v.date }}<template v-if="v.applies"> · 适用 {{ v.applies }}</template></span>
                <RouterLink v-if="v.link" :to="v.link">查看该派 →</RouterLink>
              </div>
              <p v-if="v.reason"><strong>派内对比 / 理由：</strong>{{ namedText(v.reason) }}</p>
              <p v-if="v.condition || v.entry?.condition"><strong>完整介入：</strong>{{ namedText(v.condition || v.entry?.condition || '') }}</p>
              <p v-if="v.risk"><strong>失效与风险：</strong>{{ namedText(v.risk) }}</p>
              <p v-if="v.entry?.target_price && v.entry.target_evidence"><strong>强压力：</strong>{{ v.entry.target_price.toFixed(2) }} 元 · {{ namedText(v.entry.target_evidence) }}</p>
              <p v-if="v.counter?.length"><strong>反证：</strong>{{ namedText(v.counter.join('；')) }}</p>
              <small class="muted num">原推荐度 {{ v.score ? `${v.score}/100` : '未提供' }} · 原盈亏比 {{ originalRatio(v.entry) ? `${originalRatio(v.entry)}（未扣费）` : '缺核算依据' }}</small>
            </div>
          </div>
        </details>
      </article>
    </div>

    <!-- 我的自选：紧凑表格列表 -->
    <template v-else-if="tab === 'watch' && cells.length">
      <div class="watch-line watch-labels" aria-hidden="true">
        <span>标的 / 板块</span><span>价格 / 涨跌幅</span><span>每日复核</span><span>自选备注</span><span>近 60 日</span><span></span>
      </div>
      <article v-for="{ row, quote, change } in cells" :key="row.code" class="watch-row">
        <div class="watch-line">
          <div class="watch-id">
            <button type="button" class="stock-name" @click="openStock(row.code, row.name)">{{ row.name }}</button>
            <small class="num">{{ row.code }}<template v-if="row.board"> · {{ row.board }}</template></small>
          </div>
          <div class="watch-price num">
            <template v-if="quote"><strong>{{ quote.price.toFixed(2) }}</strong> <span :class="change.cls">{{ change.text }}</span></template>
            <span v-else class="muted">{{ pricing ? '读取中…' : '缺当日行情' }}</span>
          </div>
          <div><span class="pill" :class="row.daily ? 'ok' : ''">{{ row.daily ? '每日复核' : '仅手动' }}</span></div>
          <div class="watch-note">{{ row.note || '暂无备注' }}</div>
          <div class="num"><span :class="changeCell(row.change60).cls">{{ changeCell(row.change60).text }}</span></div>
          <button type="button" class="toggle" :aria-expanded="open === row.code" @click="open = open === row.code ? '' : row.code">{{ open === row.code ? '收起' : '研究' }}</button>
        </div>
        <div v-if="open === row.code" class="watch-detail">
          <p v-if="historyState" role="status" class="muted">{{ historyState }}</p>
          <div v-for="(v, i) in history" :key="i" class="opinion">
            <div class="opinion-head">
              <strong>{{ v.source }} · {{ v.date }}</strong>
              <RouterLink v-if="v.link" :to="v.link">查看详情 →</RouterLink>
            </div>
            <p>{{ v.reason || '原报告未提供理由' }}</p>
            <p v-if="v.risk"><strong>失效：</strong>{{ v.risk }}</p>
            <p v-if="v.counter?.length"><strong>反证：</strong>{{ v.counter.join(' · ') }}</p>
          </div>
        </div>
      </article>
      <button v-if="watchLimit < rows.length" class="btn small more" type="button" @click="watchLimit += 10">查看更多（{{ watchLimit }}/{{ rows.length }}）</button>
    </template>
  </section>
</template>

<style scoped>
.home-stocks {
  min-width: 0;
  overflow-wrap: anywhere;
  font-size: 13px;
  font-variant-numeric: tabular-nums;
  line-height: 1.5;
  color: var(--hs-text-secondary);
}
.hs-head, .switches, .zone-summary, .pick-top, .pick-id, .pick-right, .plan-strip, .opinion-head {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 10px;
}
h2 { margin: 0; font-size: 16px; color: var(--hs-text-primary); }
strong { color: var(--hs-text-primary); }
.head-link, .toggle, .detail-jump, .opinion-head a { color: var(--hs-accent-text); font-size: 12px; text-decoration: none; }
.head-link { margin-left: auto; }
.head-link:hover, .toggle:hover, .detail-jump:hover, .opinion-head a:hover { text-decoration: underline; }
.switches { background: var(--hs-bg-inset); border-radius: var(--hs-radius-inset); padding: 2px; gap: 2px; }
.switches button {
  font: inherit; font-size: 12px; background: none; border: 0; cursor: pointer;
  padding: 5px 10px; color: inherit; border-radius: 5px;
}
.switches button[aria-pressed="true"] {
  background: var(--hs-accent-soft); color: var(--hs-accent-text); font-weight: 600;
}
.zone-summary { gap: 5px; }
.zone-chip, .zone-badge {
  font-size: 11px; font-weight: 600; padding: 2px 7px; border-radius: 5px; white-space: nowrap;
}
.zone-chip.ok, .zone-badge.ok { background: var(--hs-ok-soft); color: var(--hs-status-ok); }
.zone-chip.warn, .zone-badge.warn { background: var(--hs-warn-soft); color: var(--hs-status-warn); }
.zone-chip.danger, .zone-badge.danger { background: var(--hs-danger-soft); color: var(--hs-status-danger); }
.zone-chip.muted, .zone-badge.muted { background: var(--hs-bg-surface); color: var(--hs-text-muted); border: 1px solid var(--hs-border-subtle); }

.caption { margin: 8px 0 10px; font-size: 12px; color: var(--hs-text-muted); }
.err-line { color: var(--hs-status-danger); margin: 8px 0; }
.muted { color: var(--hs-text-muted); }

/* 重点机会：紧凑双列交易卡 */
.pick-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}
.pick-card {
  display: flex;
  flex-direction: column;
  gap: 7px;
  padding: 11px 13px;
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  min-width: 0;
  transition: border-color var(--hs-dur-fast) var(--hs-ease-out);
}
.pick-card:hover { border-color: var(--hs-border-strong); }
.pick-card.is-in-zone { border-color: var(--hs-status-ok); }
.pick-card.is-stop { border-color: var(--hs-status-danger); }

.pick-top { justify-content: space-between; gap: 6px 8px; }
.pick-id { gap: 6px; min-width: 0; }
.pick-right { margin-left: auto; gap: 6px; flex-wrap: nowrap; }
.branch-chip {
  font-size: 11px; font-weight: 650; padding: 1px 6px; border-radius: 5px;
  background: var(--hs-bg-surface); border: 1px solid var(--hs-border-subtle);
  color: var(--hs-text-secondary); white-space: nowrap;
}
.branch-chip.top {
  background: var(--hs-accent-soft); border-color: var(--hs-accent-border); color: var(--hs-accent-text);
}
.stock-name {
  border: 0; background: none; padding: 0; font: inherit; font-size: 14.5px; font-weight: 650;
  color: var(--hs-text-primary); cursor: pointer; text-align: left;
}
.stock-name:hover { color: var(--hs-accent-text); }
.stock-code { font-size: 11px; color: var(--hs-text-muted); }
.quote { display: inline-flex; align-items: baseline; gap: 5px; white-space: nowrap; font-size: 13.5px; }
.quote strong { font-size: 14.5px; font-weight: 700; }

.plan-strip { gap: 5px 6px; }
.metric {
  font-size: 11.5px; padding: 1px 6px; border-radius: 4px;
  background: var(--hs-bg-surface); border: 1px solid var(--hs-border-subtle);
  color: var(--hs-text-primary); white-space: nowrap;
}
.metric.accent {
  background: var(--hs-accent-soft); border-color: var(--hs-accent-border);
  color: var(--hs-accent-text); font-weight: 600;
}
.metric.muted { color: var(--hs-text-muted); }
.metric-time { margin-left: auto; font-size: 11px; }

.pick-rules { display: flex; flex-direction: column; gap: 3px; }
.rule { display: flex; align-items: baseline; gap: 6px; margin: 0; font-size: 12.5px; }
.rule-k {
  flex-shrink: 0; font-size: 11px; font-weight: 600; padding: 0 4px; border-radius: 3px;
  background: var(--hs-accent-soft); color: var(--hs-accent-text);
}
.rule-k.risk-k { background: var(--hs-warn-soft); color: var(--hs-status-warn); }
.alert-inline { color: var(--hs-status-danger); font-weight: 600; }
.clamp-2 {
  display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical;
  overflow: hidden; color: var(--hs-text-primary);
}
.clamp-1 {
  display: -webkit-box; -webkit-line-clamp: 1; -webkit-box-orient: vertical;
  overflow: hidden;
}

.pick-detail {
  border-top: 1px solid var(--hs-border-subtle);
  padding-top: 6px;
  margin-top: auto;
  font-size: 12px;
}
.pick-detail summary {
  display: flex; align-items: center; justify-content: space-between; gap: 8px;
  cursor: pointer; list-style: none; color: var(--hs-text-secondary);
}
.pick-detail summary::-webkit-details-marker { display: none; }
.pick-detail summary:hover { color: var(--hs-accent-text); }
.detail-body { margin-top: 8px; display: flex; flex-direction: column; gap: 8px; }
.opinion { display: flex; flex-direction: column; gap: 4px; }
.opinion + .opinion { border-top: 1px solid var(--hs-border-subtle); padding-top: 8px; }
.opinion p { margin: 0; font-size: 12px; line-height: 1.55; }
.opinion-head a { margin-left: auto; }

/* 我的自选列表 */
.watch-line {
  display: grid;
  grid-template-columns: 1.3fr 1.1fr 90px minmax(0, 1.8fr) 90px 48px;
  align-items: center;
  gap: 10px;
  padding: 9px 8px;
}
.watch-labels {
  background: var(--hs-bg-inset); border-radius: 6px; padding-block: 6px;
  font-size: 12px; color: var(--hs-text-muted);
}
.watch-row + .watch-row { border-top: 1px solid var(--hs-border-subtle); }
.watch-id small { display: block; font-size: 11.5px; color: var(--hs-text-muted); }
.watch-price { white-space: nowrap; }
.watch-price strong { font-size: 14px; }
.watch-note { font-size: 12.5px; color: var(--hs-text-secondary); }
.toggle { background: none; border: 0; cursor: pointer; padding: 6px 0; text-align: right; }
.watch-detail {
  background: var(--hs-bg-inset); border-radius: 6px; padding: 10px 14px; margin-bottom: 8px;
}
.more { margin-top: 10px; }

@media (max-width: 960px) {
  .pick-grid { grid-template-columns: minmax(0, 1fr); }
  .watch-line { grid-template-columns: 1fr auto auto; gap: 6px; padding: 10px 0; }
  .watch-labels { display: none; }
  .watch-note { grid-column: 1 / -1; }
  .switches { order: 3; width: 100%; }
  .switches button { flex: 1; min-height: 40px; }
}
@media (max-width: 600px) {
  .pick-right { width: 100%; justify-content: space-between; margin-left: 0; }
}
</style>
