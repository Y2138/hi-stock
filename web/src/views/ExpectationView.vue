<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { today } from '@internationalized/date';
import { apiClient } from '../api/client';
import AnalysisTimePoints from "../components/AnalysisTimePoints.vue";
import { openMarketDrawer } from '../utils/market-drawer';
import { openTaskRunDrawer } from '../utils/task-run-drawer';
import { namedText, recordedText, resolveNames } from '../utils/instrument-names';
import { PHASE_LABELS, STATUS_LABELS, formatEvidenceList, parseGapItem, type AnalysisTimeline } from '../utils/analysis-format';
import UiDatePicker from '../components/forms/UiDatePicker.vue';
import UiSelect from '../components/forms/UiSelect.vue';
import {
  factOfDetail, marketAsOf, materialGapsOf, reportOfDetail, viewingFailed,
  type MarketReport, type MarketRunDetail,
} from '../utils/market-report';

interface Quote { code: string; name: string; close: number | null; change_pct: number | null; change: number | null }
interface Board { target_date: string | null; prev_open_date: string | null; indices: Quote[] }
type Report = MarketReport;
import { PRIMARY_INDICES as primary, linkedDay } from '../utils/briefing';
import { useRoute, useRouter } from 'vue-router';
const route=useRoute();
const router=useRouter();
const kinds: Record<string, string> = { postclose: '盘后预期', preopen: '当日盘前调整', recap: '复盘', intraday: '盘中时点报告' };
const states: Record<string,string> = { formal: '正式版本', drill: '演练', late: '迟到', replay: '历史回放', nonformal: '非正式' };
const scenarioNames: Record<string,string> = { base: '基准', bull: '偏强', bear: '偏弱' };
const date = ref(''), loading = ref(true), error = ref('');
const recapsAvailable = ref(false), quotesAvailable = ref(false);
const board = ref<Board | null>(null);
const timeline = ref<AnalysisTimeline | null>(null);
const recaps = ref<Report[]>([]);
const selectedRun = ref(''), selectedRecap = ref(''), selectedCode = ref(primary[0]!.code);
const detailReport = computed(() => reportOfDetail(detail.value));
const current = computed(() => detailReport.value?.run_id === selectedRun.value ? detailReport.value : null);
/** 2.0 conclusion.as_of 或 v1 快照 as_of；页面只展示记录值，不拿今天行情代替。 */
const runAsOf = computed(() => marketAsOf(detail.value));
const partialNotice = computed(() => detail.value?.run.status === 'partial'
  ? '本次运行部分成功：未完成部分按缺项展示，不当作完整报告。' : '');
const recap = computed(() => recaps.value.find(r => r.run_id === selectedRecap.value));
/** v1 详情带 snapshot/facts/result；2.0 详情只带 conclusion，统一由 utils 转成同一份报告。 */
type RunDetail = MarketRunDetail;
const detail = ref<RunDetail | null>(null);
/** 失败/部分成功的运行要把原因写出来，不能只显示一个状态词。 */
const failureReason = computed(() => {
  const row = detail.value?.run;
  if (!row || row.status === "success") return "";
  // DTO 已给可读 gaps/error_code 时，不再补一句“未记录失败原因”自相矛盾。
  const gaps = Array.isArray(row.gaps) ? row.gaps.filter((gap) => String(gap).trim()) : [];
  if (gaps.length > 0) return "";
  const code = String(detail.value?.error_code ?? "").trim();
  if (code) return code;
  const log = String((row as { log?: string }).log ?? "").trim();
  return log ? log.split("\n").filter(Boolean).at(-1)!.slice(0, 300) : "未记录失败原因";
});
/** 关键缺项默认可见：报告与盘面 gaps 合并去重，不在版本折叠里藏起来。 */
const materialGaps = computed(() => materialGapsOf(current.value));
const detailLoading = ref(false), detailError = ref('');
let detailSeq = 0;
/** 按原运行号读详情；过时响应丢弃，旧 v1 404 不当作错误。 */
async function loadDetail(runId: string, options: { force?: boolean } = {}) {
  if (!runId) return;
  if (!options.force && detail.value?.run.run_id === runId) return;
  detail.value = null; detailError.value = '';
  const seq = ++detailSeq;
  detailLoading.value = true;
  const result = await apiClient.get<RunDetail>(`/api/workbench/analysis/market/runs/${runId}`);
  if (seq !== detailSeq) return;
  detailLoading.value = false;
  if (runId !== selectedRun.value) return;
  if (!result.ok) {
    detailError.value = result.message;
    return;
  }
  if (result.data.run.target_date !== date.value) {
    detailError.value = `运行 #${runId} 的分析日期为 ${result.data.run.target_date}`;
    return;
  }
  detail.value = result.data;
  void resolveNames(reportOfDetail(result.data));
}
const quotes = computed(() => new Map(board.value?.indices.map(q => [q.code,q])));
const primaryMap = new Map(primary.map(p => [p.code, p]));
const otherQuotes = computed(() => board.value?.indices.filter(q => !primary.some(p => p.code === q.code)) ?? []);
const focused = computed(() => current.value?.indices?.find(i => i.index_code === selectedCode.value));
const scenarios = computed(() => (current.value?.indices?.length ? focused.value?.scenarios : current.value?.scenarios) ?? []);
/** 是否正在查看一条未成功的新协议运行（失败 / 取消 / 在途等）。 */
const isViewingFailedRun = computed(() => Boolean(detail.value
  && viewingFailed(detail.value.run.status, Boolean(detailReport.value))));
const runFailureGaps = computed(() => (detail.value?.run.gaps ?? []).map((g) => parseGapItem(String(g)).summary));
/** 非正式说明：规避后端对手动重跑误写“缺盘面解读”与正文自相矛盾。 */
const nonFormalNotice = computed(() => {
  const r = current.value;
  if (!r || r.formal) return '';
  const raw = (r.non_formal_reason ?? '').trim();
  const hasCommentary = Boolean(r.commentary && (r.commentary.summary || r.commentary.findings?.length));
  if (!raw || (raw === '缺盘面解读' && hasCommentary)) {
    return '手动触发的非正式版本，仅作当下参考，不覆盖当日正式结论。';
  }
  return raw;
});
function indexMeta(code: string) {
  return primaryMap.get(code) ?? { code, name: code, color: 'var(--accent)' };
}
function runIndexPrice(code: string) {
  // 只认本次运行自己的记录；v1/2.0 都不回落到今天行情，缺了就显示未记录/缺项。
  const fact = factOf(code);
  return {
    close: fact?.close ?? null,
    prevClose: fact?.prev_close ?? null,
    pct: fact?.return_pct ?? null,
  };
}
/** 冻结时点按北京时间展示，不直接把 ISO 串截断。 */
/** 该运行快照里这个指数的实际数值；没有就是 undefined，页面写「未记录」。 */
function factOf(code: string) {
  return factOfDetail(detail.value, code) ?? current.value?.facts?.find((fact) => fact.code === code);
}
function beijingMinutes(iso: string) {
  const at = new Date(iso);
  if (!Number.isFinite(at.getTime())) return iso;
  return new Intl.DateTimeFormat('sv-SE', { timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit',
    day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(at);
}
function signed(value: number) { return `${value > 0 ? '+' : ''}${value.toFixed(2)}`; }
function versionLabel(r: Report) { return `${kinds[r.kind]}${r.for_date ? `（适用 ${r.for_date}）` : ''} · ${states[r.artifact_class] ?? r.artifact_class} · #${r.run_id}`; }
function base(code: string) { return current.value?.indices?.find(i => i.index_code === code)?.scenarios.find(s => s.key === 'base'); }
function commitSelection(runId: string, force = false) {
  selectedRun.value = runId;
  if (runId) return loadDetail(runId, { force });
  ++detailSeq;
  detail.value = null;
  detailLoading.value = false;
  detailError.value = '';
}

function pickRun(runId: string, meta: { user?: boolean } = {}) {
  if (meta.user === false) void commitSelection(runId);
  else void router.push({ path: route.path, query: { date: date.value, run: runId } });
}

function pickCompleted(runId: string) {
  if (selectedRun.value !== runId) return;
  void router.replace({ path: route.path, query: { date: date.value, run: runId } });
  void commitSelection(runId, true);
}

let requestId = 0;
async function load(day?: string, runId = '') {
  const request = ++requestId;
  loading.value = true;
  error.value = '';
  board.value = null;
  timeline.value = null;
  recaps.value = [];
  void commitSelection('');
  if (!day && runId) {
    const linked = await apiClient.get<RunDetail>(`/api/workbench/analysis/market/runs/${runId}`);
    if (linked.ok) day = linked.data.run.target_date;
  }
  const tl = await apiClient.get<AnalysisTimeline>(`/api/workbench/analysis/market/timeline${day ? `?date=${day}` : ''}`);
  if (request !== requestId) return;
  const resolvedDay = tl.ok ? tl.data.date : day ?? today('Asia/Shanghai').toString();
  date.value = resolvedDay;
  if (tl.ok) timeline.value = tl.data;
  const [b, rc] = await Promise.all([
    apiClient.get<Board>(`/api/workbench/index-board?date=${resolvedDay}`),
    apiClient.get<Report[]>(`/api/workbench/expectations?date=${resolvedDay}&kind=recap&limit=100`),
  ]);
  if (request !== requestId) return;
  recapsAvailable.value = rc.ok; quotesAvailable.value = b.ok;
  if (b.ok && b.data.target_date === resolvedDay) board.value = b.data;
  if (rc.ok) recaps.value = rc.data.filter(x => x.kind === 'recap');
  void resolveNames(recaps.value);
  error.value = [b.ok ? '' : b.message, tl.ok ? '' : tl.message, rc.ok ? '' : rc.message].filter(Boolean).join(' · ');
  selectedRecap.value = (recaps.value.find(x => x.formal) ?? recaps.value[0])?.run_id ?? '';
  loading.value = false;
  selectLocation(runId);
}

function changeDate(day: string) {
  if (day) void router.push({ path: route.path, query: { date: day } });
}

function selectLocation(runId: string) {
  if (recaps.value.some((report) => report.run_id === runId)) {
    selectedRecap.value = runId;
    void commitSelection(timeline.value?.default_run_id ?? '');
    if (route.hash === '#recap') requestAnimationFrame(() => document.getElementById('recap')?.scrollIntoView());
  } else {
    void commitSelection(runId || timeline.value?.default_run_id || '');
  }
}
function loadLocation(refresh = false) {
  if (route.name !== 'expectation') return;
  const day = linkedDay(route.query.date) ?? undefined;
  const runId = typeof route.query.run === 'string' && /^\d+$/u.test(route.query.run) ? route.query.run : '';
  if (!refresh && day && day === date.value && timeline.value && !loading.value) selectLocation(runId);
  else void load(day, runId);
}
watch(() => [route.name, route.query.date, route.query.run, route.hash], () => loadLocation(), { immediate: true });
</script>
<template>
  <div class="overview">
    <header class="overview-head"><div><h1 class="page-title">大盘</h1><span class="muted">按交易日查看收盘行情和分析</span></div>
      <label class="date-control">分析日期 <UiDatePicker :model-value="date" @update:model-value="changeDate" /></label>
    </header>
    <AnalysisTimePoints v-if="date && !loading" domain="market" :date="date" :selected="selectedRun" :timeline="timeline" :show-snapshot="false" @select="pickRun" @complete="pickCompleted" />
    <div v-if="loading" class="skeleton-board" role="status" aria-label="正在读取行情和分析" data-testid="expectation-skeleton">
      <div class="sk-card">
        <span class="hs-skeleton sk-line head"></span>
        <div class="sk-grid">
          <span v-for="cell in 4" :key="cell" class="hs-skeleton sk-cell"></span>
        </div>
      </div>
      <div class="sk-card">
        <span class="hs-skeleton sk-line head"></span>
        <span class="hs-skeleton sk-line"></span>
        <span class="hs-skeleton sk-line"></span>
        <span class="hs-skeleton sk-line short"></span>
      </div>
      <span class="sk-note muted num">正在读取 {{ date || "所选日" }} 的行情与分析…</span>
    </div>
    <section v-if="isViewingFailedRun && detail" class="card" data-testid="run-failure">
      <div class="card-head">
        <h2>{{ detail.run.status === 'cancelled' ? '本次运行已取消' : detail.run.status === 'failed' ? '本次运行失败，未产出报告' : '本次运行尚未产出报告' }}</h2>
        <span class="pill" :class="detail.run.status === 'failed' ? 'bad' : 'warn'">
          {{ STATUS_LABELS[detail.run.status] ?? detail.run.status }}
        </span>
      </div>
      <p class="muted">
        <button type="button" class="run-link" data-testid="expectation-failed-run"
                :aria-label="`查看运行 #${detail.run.run_id} 的执行详情`"
                @click="openTaskRunDrawer({ runId: detail.run.run_id, kind: 'agent' })">运行 #{{ detail.run.run_id }}</button> ·
        {{ PHASE_LABELS[detail.run.session_phase ?? ''] ?? '分析' }} ·
        {{ detail.run.analysis_at ? beijingMinutes(detail.run.analysis_at) : '时点未记录' }}
      </p>
      <p v-for="(g, index) in runFailureGaps" :key="`gap-${index}`" class="failure-line">缺项 · {{ g }}</p>
      <p v-if="failureReason" class="muted failure-line">{{ failureReason }}</p>
      <p class="muted">可切换到上方其他已成功时点查看报告，或前往「定时任务」重新执行。</p>
    </section>
    <p v-if="partialNotice && !isViewingFailedRun" class="muted" role="status" data-testid="run-partial">{{ partialNotice }}</p>
    <p v-if="detailError" role="alert">所选运行读取失败 · {{ detailError }} <button class="btn" @click="loadDetail(selectedRun)">重试</button></p>
    <p v-if="error" role="alert" class="form-actions">读取失败 · {{ error }} <button class="btn" @click="loadLocation(true)">重试</button></p>
    <template v-if="!loading">
      <!-- 合并后的四指数概览：有本次运行结果时只展示一套完整卡片（带行情+概率），不再叠两套 -->
      <section v-if="current?.indices?.length && !isViewingFailedRun" class="card" data-testid="run-indices">
        <div class="card-head">
          <h2>核心指数与判断</h2>
          <small class="muted num">
            <button type="button" class="run-link" data-testid="expectation-run"
                    :aria-label="`查看运行 #${current.run_id} 的执行详情`"
                    @click="openTaskRunDrawer({ runId: current.run_id, kind: 'agent' })">运行 #{{ current.run_id }}</button>
            <span v-if="detail?.run.analysis_at"> · 分析于 {{ beijingMinutes(detail.run.analysis_at) }}</span>
            <span v-if="runAsOf"> · 行情截至 {{ beijingMinutes(runAsOf) }}</span>
          </small>
        </div>
        <div class="quote-grid">
          <div v-for="item in current.indices" :key="item.index_code"
               class="quote run-quote"
               :class="{ selected: selectedCode === item.index_code }"
               :style="{ '--index-color': indexMeta(item.index_code).color }"
               role="button" tabindex="0"
               :aria-pressed="selectedCode === item.index_code"
               @click="selectedCode = item.index_code"
               @keydown.enter.prevent="selectedCode = item.index_code"
               @keydown.space.prevent="selectedCode = item.index_code">
            <div class="run-quote-head">
              <div>
                <strong>{{ indexMeta(item.index_code).name }}</strong>
                <small class="code-tag">{{ item.index_code }}</small>
              </div>
              <button type="button" class="quote-chart-btn"
                      :aria-label="`查看${indexMeta(item.index_code).name}行情`"
                      @click.stop="openMarketDrawer({ ...indexMeta(item.index_code), kind: 'index' })">行情</button>
            </div>
            <div class="run-quote-num">
              <b>{{ runIndexPrice(item.index_code).close != null ? Number(runIndexPrice(item.index_code).close).toFixed(2) : '未记录' }}</b>
              <span class="pct-val" :class="{ up: (runIndexPrice(item.index_code).pct ?? 0) > 0, down: (runIndexPrice(item.index_code).pct ?? 0) < 0 }">
                {{ runIndexPrice(item.index_code).pct != null ? `${signed(Number(runIndexPrice(item.index_code).pct))}%` : '缺项' }}
              </span>
            </div>
            <div class="run-quote-meta">
              <span v-if="runIndexPrice(item.index_code).prevClose != null">前收 {{ Number(runIndexPrice(item.index_code).prevClose).toFixed(2) }}</span>
              <span v-else>前收未记录</span>
            </div>
            <div class="run-quote-probs">
              <span v-for="sc in item.scenarios" :key="sc.key" class="prob-chip" :class="{ base: sc.key === 'base' }">
                {{ scenarioNames[sc.key] ?? sc.key }} {{ sc.probability }}%
              </span>
            </div>
          </div>
        </div>
        <details v-if="otherQuotes.length" class="quiet"><summary>其他指数（{{ otherQuotes.length }}）</summary><div class="form-actions"><button v-for="q in otherQuotes" :key="q.code" class="btn small" @click="openMarketDrawer({...q,kind:'index'})">{{ q.name }} {{ q.close?.toFixed(2) ?? '暂无收盘' }}<template v-if="q.change_pct != null"> · {{ signed(q.change_pct) }}%</template></button></div></details>
      </section>

      <section v-else-if="!isViewingFailedRun" class="card"><div class="card-head"><h2>指数情况</h2><small class="muted">{{ date }} 日线<span v-if="board?.prev_open_date"> · 对比 {{ board.prev_open_date }}</span></small></div>
        <div v-if="quotesAvailable" class="quote-grid"><button v-for="index in primary" :key="index.code" class="quote" :style="{'--index-color':index.color}" :aria-label="`${index.name}，查看行情`" @click="openMarketDrawer({...index,kind:'index'})">
          <strong>{{ index.name }}</strong><small>{{ index.code }}</small>
          <b>{{ quotes.get(index.code)?.close?.toFixed(2) ?? '暂无收盘' }}</b>
          <span :class="{ up:(quotes.get(index.code)?.change_pct ?? 0)>0, down:(quotes.get(index.code)?.change_pct ?? 0)<0 }">{{ quotes.get(index.code)?.change_pct == null ? '涨跌幅暂无' : `${signed(quotes.get(index.code)!.change_pct!)}%` }}</span>
        </button></div>
        <details v-if="otherQuotes.length" class="quiet"><summary>其他指数（{{ otherQuotes.length }}）</summary><div class="form-actions"><button v-for="q in otherQuotes" :key="q.code" class="btn small" @click="openMarketDrawer({...q,kind:'index'})">{{ q.name }} {{ q.close?.toFixed(2) ?? '暂无收盘' }}<template v-if="q.change_pct != null"> · {{ signed(q.change_pct) }}%</template></button></div></details>
      </section>

      <section v-else class="card quiet-board">
        <details>
          <summary>查看 {{ date }} 当日收盘行情参考（与上述未成功运行无关）</summary>
          <div v-if="quotesAvailable" class="quote-grid" style="margin-top:10px"><button v-for="index in primary" :key="index.code" class="quote" :style="{'--index-color':index.color}" :aria-label="`${index.name}，查看行情`" @click="openMarketDrawer({...index,kind:'index'})">
            <strong>{{ index.name }}</strong><small>{{ index.code }}</small>
            <b>{{ quotes.get(index.code)?.close?.toFixed(2) ?? '暂无收盘' }}</b>
            <span :class="{ up:(quotes.get(index.code)?.change_pct ?? 0)>0, down:(quotes.get(index.code)?.change_pct ?? 0)<0 }">{{ quotes.get(index.code)?.change_pct == null ? '涨跌幅暂无' : `${signed(quotes.get(index.code)!.change_pct!)}%` }}</span>
          </button></div>
        </details>
      </section>

      <section v-if="current?.commentary && !isViewingFailedRun" id="commentary" class="card"><div class="card-head"><h2>今日盘面解读</h2><span class="muted">{{ current.target_date }}</span></div>
        <p class="commentary-summary">{{ recordedText(current.commentary.summary) }}</p>
        <ol class="findings"><li v-for="(f, i) in current.commentary.findings" :key="i"><strong>{{ recordedText(f.title) }}</strong>
          <p>{{ recordedText(f.detail) }}</p>
          <p v-if="f.counter" class="muted">反证 · {{ recordedText(f.counter) }}</p>
          <details v-if="f.evidence_refs?.length" class="evidence-fold">
            <summary>依据来源（{{ formatEvidenceList(f.evidence_refs).length }}）</summary>
            <div class="evidence-tags">
              <span v-for="(ev, idx) in formatEvidenceList(f.evidence_refs)" :key="idx" class="evidence-tag">{{ ev }}</span>
            </div>
          </details>
        </li></ol>
        <p class="muted">改判条件 · {{ recordedText(current.commentary.invalidation) }}</p>
      </section>

      <section v-if="materialGaps.length && !isViewingFailedRun" class="card" data-testid="material-gaps">
        <div class="card-head"><h2>关键缺项</h2><span class="muted">影响判断完整性</span></div>
        <ul class="list"><li v-for="gap in materialGaps" :key="gap">缺项 · {{ gap }}</li></ul>
      </section>

      <section v-if="!isViewingFailedRun" class="card"><div class="card-head"><h2>{{ current?.kind === 'preopen' ? '当日盘前预期' : current?.kind === 'intraday' ? '当日剩余时段' : '明日预期' }}</h2>
        <span v-if="current?.kind === 'intraday'" class="muted">当日 {{ current.target_date }}<template v-if="runAsOf"> · 行情截至 {{ beijingMinutes(runAsOf) }}</template></span>
        <span v-else-if="current?.for_date" class="muted">面向 {{ current.for_date }}</span><span v-if="current" class="pill" :class="current.formal ? 'ok':'warn'">{{ states[current.artifact_class] }}</span>
        <small v-if="detailLoading" class="muted" role="status">正在读取所选运行时点…</small></div>
        <p v-if="!current && !detailLoading && !detailError && timeline" class="muted">{{ date }} 暂无已发布的大盘结论。</p>
        <template v-if="current">
          <p v-if="nonFormalNotice" class="muted">{{ nonFormalNotice }}</p>
          <div v-if="current.indices?.length" class="forecast-options" role="group" aria-label="查看各指数预期"><button v-for="i in primary" :key="i.code" class="forecast-option" :style="{'--index-color':i.color}" :aria-pressed="selectedCode === i.code" @click="selectedCode = i.code"><strong>{{ i.name }}</strong><span>基准 {{ base(i.code)?.probability == null ? '暂无' : `${base(i.code)?.probability}%` }}</span></button></div>
          <p v-else class="muted">此版本记录整体市场预期。</p>
          <p v-if="focused" class="trend-summary"><strong>当日走势</strong> {{ namedText(focused.trend_summary) }}</p>
          <div v-if="scenarios.length" class="scenario-grid"><article v-for="s in scenarios" :key="s.key"><strong>{{ scenarioNames[s.key] ?? s.label }} {{ s.probability }}%</strong><p>{{ namedText(s.path_hint) }}</p><details><summary>B 点{{ s.b_point?.state ?? '待核' }} · 失效条件</summary><p v-if="s.b_point?.trigger || s.b_point?.missing">{{ namedText(s.b_point.trigger || s.b_point.missing || '') }}</p><p>失效条件 · {{ namedText(s.invalidation) }}</p></details></article></div>
          <p v-else class="muted">当前版本未记录该指数的情景。</p>
          <p v-if="current.kind === 'preopen'">盘前判断 · {{ current.decision === 'adjust' ? '调整' : current.decision === 'maintain' ? '维持' : '待核' }} {{ current.adjust_diff }} · 已核消息 {{ current.messages.length }} 条，未核 {{ current.unverified_messages }} 条</p>
          <details class="quiet"><summary>版本与证据</summary><p>主 Agent v{{ current.agent?.version_no ?? '—' }} · {{ current.agent?.model_snapshot?.model_key ?? '—' }} · 引用 {{ (current.recap_refs ?? []).length }} 天复盘</p><p v-for="g in current.gaps ?? []" :key="g">缺项 · {{ parseGapItem(g).summary }}</p><p>{{ formatEvidenceList(current.evidence ?? []).join(' · ') }}</p></details>
        </template>
      </section>
      <section v-if="!isViewingFailedRun" id="recap" class="card"><div class="card-head"><h2>复盘结果</h2><span v-if="recap" class="pill">{{ states[recap.artifact_class] }}</span><UiSelect v-if="recaps.length > 1" v-model="selectedRecap" aria-label="复盘版本" :options="recaps.map(r => ({value:r.run_id,label:versionLabel(r)}))" /></div>
        <p v-if="!recapsAvailable" class="muted">复盘读取失败。</p><p v-else-if="!recap" class="muted">{{ date }} 暂无复盘记录。</p>
        <template v-else><p v-if="recap.non_formal_reason">{{ recap.non_formal_reason }}</p><ul class="list"><li v-for="d in recap.deviations" :key="d">{{ recordedText(d) }}</li></ul>
          <details class="quiet"><summary>指数走势与复盘依据</summary><div class="table-scroll" role="region" aria-label="复盘指数明细" tabindex="0"><table class="table"><thead><tr><th>指数</th><th>开盘</th><th>最高 / 最低</th><th>收盘</th><th>涨跌幅</th></tr></thead><tbody><tr v-for="f in recap.facts" :key="f.code"><td>{{ f.name }}</td><td>{{ f.open ?? '—' }}</td><td>{{ f.high ?? '—' }} / {{ f.low ?? '—' }}</td><td>{{ f.close ?? '—' }}</td><td>{{ f.return_pct == null ? '—' : `${signed(f.return_pct)}%` }}</td></tr></tbody></table></div><p v-for="m in recap.memory_candidates" :key="m.title">{{ m.title }} · {{ m.status === 'active' ? '已应用' : '待核' }}</p><p v-for="g in recap.gaps" :key="g">缺项 · {{ parseGapItem(g).summary }}</p><p>{{ formatEvidenceList(recap.evidence).join(' · ') }}</p></details>
        </template>
      </section>
    </template>
  </div>
</template>
<style scoped>
@media(max-width:960px) {
  .quote-grid { grid-template-columns:repeat(2,minmax(0,1fr)) }
}
@media(max-width:860px) {
  .quote:not(.run-quote) { display:flex;align-items:baseline;flex-wrap:wrap;gap:2px 9px }
  .quote:not(.run-quote) small { width:100%;order:2 }
  .quote b { font-size:18px }
}
@media(max-width:600px) {
  .quote-grid,.forecast-options { grid-template-columns:repeat(2,minmax(0,1fr)) }
  .quote-grid,.forecast-options { grid-template-columns:repeat(2,minmax(0,1fr)) }
  .scenario-grid { grid-template-columns:1fr;gap:6px }
  .quote,.forecast-option { padding:8px 9px }
  .quote,.forecast-option { padding:8px 9px }
  .run-quote-num b { font-size:17px }
}
.overview-head,.date-control { display:flex;align-items:center;gap:10px;flex-wrap:wrap }
.overview-head,.date-control { display:flex;align-items:center;gap:10px;flex-wrap:wrap }
.overview-head { justify-content:space-between;margin-bottom:12px }
.overview-head h1 { font-size:21px;margin:0 }
.overview-head .muted,.date-control { font-size:13px }
.overview-head .muted,.date-control { font-size:13px }
.card-head { margin-bottom:10px }
.quote-grid,.forecast-options { display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:8px }
.quote-grid,.forecast-options { display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:8px }
.quote,.forecast-option { border:1px solid var(--line);border-inline-start:4px solid var(--index-color);border-radius:8px;background:var(--hs-bg-surface);text-align:start;padding:8px 12px;font:inherit;cursor:pointer;color:inherit }
.quote,.forecast-option { border:1px solid var(--line);border-inline-start:4px solid var(--index-color);border-radius:8px;background:var(--hs-bg-surface);text-align:start;padding:8px 12px;font:inherit;cursor:pointer;color:inherit }
.quote { display:grid;grid-template-columns:auto auto;align-items:baseline;justify-content:space-between;column-gap:4px }
.quote small,.quote span { font-size:12px }
.quote small,.quote span { font-size:12px }
.quote small,.quiet { color:var(--ink-2) }
.quote small,.quiet { color:var(--ink-2) }
.quote b { font-size:21px;font-variant-numeric:tabular-nums;letter-spacing:-0.015em }
.quote-grid { row-gap:10px }
.code-tag,.prob-chip { font-variant-numeric:tabular-nums }
/* A 股红涨绿跌：上涨走 --hs-market-up，下跌走 --hs-market-down，不用状态色代替（DESIGN.md §2） */
.up { color:var(--hs-market-up) }
.down { color:var(--hs-market-down) }
.forecast-option { display:flex;flex-wrap:wrap;gap:4px 10px;justify-content:space-between;font-size:13px }
.forecast-option[aria-pressed=true] { background:var(--hs-bg-surface-hover);outline:1px solid var(--index-color) }
.trend-summary,.scenario-grid p { font-size:13px;margin:6px 0 }
.trend-summary,.scenario-grid p { font-size:13px;margin:6px 0 }
.trend-summary { margin:10px 0 }
.scenario-grid { display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:14px }
.scenario-grid article { border-top:1px solid var(--line);padding-top:10px }
.scenario-grid article strong { display:block;margin-bottom:2px;font-variant-numeric:tabular-nums }
.scenario-grid details { margin-top:6px }
.quiet,summary { font-size:12px }
.quiet,summary { font-size:12px }
.quiet { margin-top:8px;overflow-wrap:anywhere }
summary { cursor:pointer;width:fit-content }
.quiet .form-actions { margin-top:8px }
.overview .muted { margin:5px 0 }
.quote,.forecast-option { transition:background-color var(--hs-dur-fast) var(--hs-ease-out),border-color var(--hs-dur-fast) var(--hs-ease-out) }
.quote:hover,.forecast-option:hover { background:var(--hs-bg-surface-hover);border-color:var(--hs-border-strong) }
.commentary-summary { margin:4px 0 12px;font-size:15px;line-height:1.7 }
.findings { margin:0 0 10px;padding-left:20px;display:grid;gap:10px }
.findings li { font-size:14px;line-height:1.65 }
.findings p { margin:4px 0 0 }
.evidence-fold { margin-top:6px;font-size:12px;color:var(--ink-2) }
.evidence-fold summary { cursor:pointer;color:var(--ink-2) }
.evidence-tags { display:flex;flex-wrap:wrap;gap:6px;margin-top:6px }
.evidence-tag { padding:2px 8px;border-radius:999px;background:var(--hs-bg-inset);color:var(--ink-2);font-size:12px }
.failure-line { font-size:13px;overflow-wrap:anywhere }
.quiet-board summary { font-size:13px;color:var(--ink-2) }
.run-quote { display:flex;flex-direction:column;gap:6px;padding:10px 12px;transition:background-color var(--hs-dur-fast) var(--hs-ease-out),border-color var(--hs-dur-fast) var(--hs-ease-out) }
.run-quote:hover { background:var(--hs-bg-surface-hover) }
.run-quote.selected { background:var(--hs-bg-surface-hover);border-color:var(--index-color);box-shadow:inset 0 0 0 1px var(--index-color) }
.run-quote-head { display:flex;align-items:flex-start;justify-content:space-between;gap:6px }
.run-quote-head strong { display:block;font-size:14px;line-height:1.3 }
.code-tag { display:block;font-size:11px;color:var(--ink-2);margin-top:1px }
.quote-chart-btn { border:1px solid var(--line);background:var(--hs-bg-surface);color:var(--ink-2);border-radius:6px;padding:2px 7px;font-size:11px;cursor:pointer;flex:none;transition:border-color var(--hs-dur-fast) var(--hs-ease-out),color var(--hs-dur-fast) var(--hs-ease-out) }
.quote-chart-btn:hover { border-color:var(--accent);color:var(--accent) }
.run-quote-num { display:flex;align-items:baseline;justify-content:space-between;gap:6px;flex-wrap:wrap }
.run-quote-num b { font-size:20px;font-variant-numeric:tabular-nums;white-space:nowrap }
.pct-val { font-size:13px;font-weight:600;font-variant-numeric:tabular-nums;white-space:nowrap }
.run-quote-meta { font-size:12px;color:var(--ink-2);white-space:nowrap }
.run-quote-probs { display:flex;flex-wrap:wrap;gap:4px;margin-top:2px }
.prob-chip { font-size:11px;padding:1px 6px;border-radius:999px;background:var(--hs-bg-inset);color:var(--ink-2);white-space:nowrap }
.prob-chip.base { background:var(--hs-accent-soft);color:var(--hs-status-warn);font-weight:500 }
/* 加载骨架：卡片等高，替换原来的单行「正在读取…」文字（DESIGN.md §6.2）。 */
.skeleton-board { display:grid;gap:12px }
.sk-card {
  border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-panel);
  background:var(--hs-bg-surface);padding:14px 16px;display:grid;gap:10px;
}
.sk-line { height:12px;width:100% }
.sk-line.head { height:15px;width:38%;margin-bottom:2px }
.sk-line.short { width:56% }
.sk-grid { display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:8px }
.sk-cell { height:76px;border-radius:8px }
.sk-note { display:block;font-size:12px;margin-top:2px }
/* 基础 4 列规则在媒体查询之后，390 下需要末尾覆盖，避免四张指数卡横向裁切。 */
@media(max-width:600px) {
  .quote-grid,.forecast-options { grid-template-columns:repeat(2,minmax(0,1fr)) }
  .sk-grid { grid-template-columns:repeat(2,minmax(0,1fr)) }
}
/* 运行号入口：行内可点，直开全站执行详情抽屉（§4.6） */
.run-link {
  padding:0;border:0;background:none;font:inherit;font-weight:600;color:var(--hs-accent-text);
  cursor:pointer;border-radius:4px;text-decoration:underline;text-underline-offset:3px;
  text-decoration-color:var(--hs-accent-border);
}
.run-link:hover { text-decoration-color:currentColor }
.run-link:focus-visible { outline:2px solid var(--hs-accent);outline-offset:2px }
</style>
