<script setup lang="ts">
import MarketMatrix from '../components/MarketMatrix.vue';
import MarketJourney from '../components/MarketJourney.vue';
import IntradayReview from '../components/IntradayReview.vue';
import { priorRun } from '../api/intraday-review';
import { computed, ref, watch, onBeforeUnmount } from 'vue';
import { today } from '@internationalized/date';
import { apiClient } from '../api/client';
import AnalysisTimePoints from "../components/AnalysisTimePoints.vue";
import { openMarketDrawer } from '../utils/market-drawer';
import { openTaskRunDrawer } from '../utils/task-run-drawer';
import { namedText, recordedText, resolveNames } from '../utils/instrument-names';
import RecomputedFacts from '../components/RecomputedFacts.vue';
import { PHASE_LABELS, STATUS_LABELS, formatEvidenceList, parseGapItem, type AnalysisTimeline } from '../utils/analysis-format';
import UiDatePicker from '../components/forms/UiDatePicker.vue';
import UiSelect from '../components/forms/UiSelect.vue';
import {
  marketAsOf, reportNotes, reportOfDetail, viewingFailed,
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
  ? '本次运行部分完成，未完成指数单独标注。' : '');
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
const notes = computed(() => reportNotes(current.value));
const materialGaps = computed(() => notes.value.gaps);
const detailLoading = ref(false), detailError = ref('');
let detailSeq = 0;
let tracking:number|undefined;
const inProgress=computed(()=>['prechecking','acquiring','running','committing','queued'].includes(detail.value?.run.status??''));
onBeforeUnmount(()=>{window.clearTimeout(tracking);detailSeq++});
/** 按原运行号读详情；过时响应丢弃，旧 v1 404 不当作错误。 */
async function loadDetail(runId: string, options: { force?: boolean } = {}) {
  if (!runId) return;
  if (!options.force && detail.value?.run.run_id === runId) return;
  window.clearTimeout(tracking);
  if(detail.value?.run.run_id!==runId||!inProgress.value)detail.value=null;
  detailError.value = '';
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
  const wasActive=inProgress.value;
  detail.value = result.data;
  if(inProgress.value)tracking=window.setTimeout(()=>{if(seq===detailSeq&&runId===selectedRun.value)void loadDetail(runId,{force:true})},6000);
  else if(wasActive){
    const updated=await apiClient.get<AnalysisTimeline>(`/api/workbench/analysis/market/timeline?date=${date.value}`);
    if(seq!==detailSeq||runId!==selectedRun.value)return;
    if(updated.ok)timeline.value=updated.data;
  }
  void resolveNames(reportOfDetail(result.data));
}
const quotes = computed(() => new Map(board.value?.indices.map(q => [q.code,q])));
const primaryMap = new Map(primary.map(p => [p.code, p]));
const otherQuotes = computed(() => board.value?.indices.filter(q => !primary.some(p => p.code === q.code)) ?? []);
const scenarios = computed(() => current.value?.scenarios ?? []);
const commentarySummary = computed(() => recordedText(current.value?.commentary?.summary, ''));
const commentaryFindings = computed(() => (current.value?.commentary?.findings ?? []).map((finding) => {
  const title = recordedText(finding.title);
  return {
    title,
    detail: recordedText(finding.detail),
    counter: recordedText(finding.counter, ''),
    sources: formatEvidenceList(finding.evidence_refs ?? []),
  };
}));
const refreshKey = ref(0);
const selectedName = computed(()=>primaryMap.get(selectedCode.value)?.name??selectedCode.value);
const selectedConclusion = computed(() => current.value?.indices?.find(i => i.index_code === selectedCode.value));
const headline = computed(()=>{
  const r=current.value;
  if(!r)return '';
  if(r.kind==='preopen') {
    const adjusted=r.indices?.filter(i=>i.decision==='adjust').map(i=>primaryMap.get(i.index_code)?.name??i.index_code)??[];
    const coverage=`已核消息 ${r.messages?.length??0} 条`+(r.preopen_delta?` · 新增或修订资金数据 ${r.preopen_delta.new_fund_refs?.length??0} 项`:'');
    if(adjusted.length)return `${adjusted.join('、')}调整预期 · ${coverage}`;
    if(r.indices?.length===4&&r.indices.every(i=>i.decision==='maintain'))return `四指数维持原情景概率 · ${coverage}`;
    return r.decision==='maintain'?'维持原预期':r.decision==='adjust'?'盘前判断已调整':'盘前判断';
  }
  const summary=recordedText(r.commentary?.summary,'');
  const finding=r.commentary?.findings?.[0]?.title;
  return summary.match(/(?:^|。)判断[：:]([^。]+。?)/u)?.[1] || finding || summary.split(/(?<=。)/u)[0] || '';
});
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
function beijingMinutes(iso: string) {
  const at = new Date(iso);
  if (!Number.isFinite(at.getTime())) return iso;
  return new Intl.DateTimeFormat('sv-SE', { timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit',
    day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(at);
}
function signed(value: number) { return `${value > 0 ? '+' : ''}${value.toFixed(2)}`; }
function versionLabel(r: Report) { return `${kinds[r.kind]}${r.for_date ? `（适用 ${r.for_date}）` : ''} · ${states[r.artifact_class] ?? r.artifact_class} · #${r.run_id}`; }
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
  day ??= today('Asia/Shanghai').toString();
  const tl = await apiClient.get<AnalysisTimeline>(`/api/workbench/analysis/market/timeline?date=${day}`);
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
  refreshKey.value++;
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
    const pending = timeline.value?.items.filter(i=>i.status==='partial' || ['running','prechecking','acquiring','committing'].includes(i.status)).at(-1);
    void commitSelection(runId || timeline.value?.default_run_id || pending?.run_id || '');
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
    <header class="overview-head"><div><h1 class="page-title">大盘研判</h1></div>
      <div class="date-control"><button type="button" class="btn small" @click="loadLocation(true)" :disabled="loading">刷新</button><button v-if="date && date!==today('Asia/Shanghai').toString()" class="btn small" @click="changeDate(today('Asia/Shanghai').toString())">今天</button><label class="date-control">分析日期 <UiDatePicker :model-value="date" @update:model-value="changeDate" /></label></div>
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
    <section v-if="inProgress && detail" class="card" role="status">
      <div class="card-head"><h2>正在分析 · #{{detail.run.run_id}}</h2><span class="pill">{{STATUS_LABELS[detail.run.status]??'处理中'}}</span></div>
      <p class="muted">{{beijingMinutes(detail.run.analysis_at)}} · {{detailError?'自动更新已暂停，请刷新当前记录。':'完成后将自动显示本次报告，无需重新执行。'}}</p>
    </section>
    <section v-else-if="isViewingFailedRun && detail" class="card" data-testid="run-failure">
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
      <section v-if="current && !isViewingFailedRun" id="commentary" class="card briefing">
        <div class="meta-line">
          <h2>{{kinds[current.kind]}}</h2>
          <span class="pill" :class="current.formal?'ok':'warn'">{{detail?.unpublished?'未发布':current.formal?'正式':current.late?'非正式 · 迟到补录':'非正式'}}</span>
          <span v-if="current.for_date">适用 {{current.for_date}}</span>
          <button class="run-link" @click="openTaskRunDrawer({runId:current.run_id,kind:'agent'})">#{{current.run_id}}</button>
          <span class="stamp" v-if="detail?.run.analysis_at">分析 {{beijingMinutes(detail.run.analysis_at)}}</span>
          <span v-if="runAsOf">基准行情 {{beijingMinutes(runAsOf)}}</span>
        </div>
        <div v-if="headline" class="lead">{{headline}}</div>
        <p v-if="commentarySummary && commentarySummary !== headline" class="commentary-summary">{{commentarySummary}}</p>
        <p v-if="recordedText(current.commentary?.invalidation, '')" class="commentary-invalidation">改判条件 · {{recordedText(current.commentary?.invalidation, '')}}</p>
        <RecomputedFacts :key="selectedRun" label="盘面解读" :items="current.commentary?.recomputed" />
        <RecomputedFacts :key="selectedRun + ':' + selectedCode" :label="selectedName" :items="selectedConclusion?.recomputed" :impact="selectedConclusion?.case_impact" />
        <details v-if="commentaryFindings.length" class="commentary-research">
          <summary>研究依据 {{ commentaryFindings.length }} 条 · 反证 {{ commentaryFindings.filter(f => f.counter).length }} 条</summary>
          <ol class="findings"><li v-for="(f, i) in commentaryFindings" :key="i">
            <strong v-if="f.title">{{ f.title }}</strong>
            <p v-if="f.detail">{{ f.detail }}</p>
            <p v-if="f.counter" class="muted">反证 · {{ f.counter }}</p>
            <p v-else class="muted">反证 · 未记录</p>
            <div v-if="f.sources.length" class="evidence-tags">
              <span v-for="(ev, idx) in f.sources" :key="idx" class="evidence-tag">{{ ev }}</span>
            </div>
            <p v-if="!f.sources.length" class="muted">依据来源 · 未记录</p>
          </li></ol>
        </details>
        <div v-if="current.kind==='preopen'&&current.overseas_indices?.length" class="highlights num">
          <span v-for="q in current.overseas_indices" :key="q.code" :title="q.source">{{q.name}}
            <template v-if="q.session==='asia_morning'">开盘 <b v-if="q.open_change_pct!=null" :class="q.open_change_pct>0?'up':q.open_change_pct<0?'down':''">{{signed(q.open_change_pct)}}%</b><template v-else>缺失</template> → </template>
            <template v-else>收盘 </template><b :class="q.change_pct>0?'up':q.change_pct<0?'down':''">{{signed(q.change_pct)}}%</b>（北京时间 {{beijingMinutes(q.as_of).slice(5)}}）
          </span>
        </div>
        <p v-if="detail?.unpublished">已收 {{current.indices?.length??0}} / 4 项，仅展示本次有效回执。{{failureReason}}</p>
        <p v-else-if="nonFormalNotice" class="muted">{{nonFormalNotice}}<template v-if="detail?.run.finished_at"> · 完成于 {{beijingMinutes(detail.run.finished_at)}}</template></p>
        <details v-if="materialGaps.length" class="gap-notes" data-testid="material-gaps"><summary>影响判断的缺项 · {{materialGaps.length}} 项</summary><ul><li v-for="gap in materialGaps" :key="gap">{{gap}}</li></ul></details>
      </section>
      <IntradayReview v-if="current?.kind==='intraday' && !detail?.unpublished && !isViewingFailedRun" :run="selectedRun" :prior="priorRun(timeline?.items||[],selectedRun)" :code="selectedCode" :name="selectedName" />
      <div v-if="detailLoading" role="status" class="card">正在读取所选分析时点…</div>
      <MarketMatrix v-else-if="current?.indices?.length && !isViewingFailedRun" v-model:code="selectedCode" :report="current" :as-of="runAsOf" :unpublished="!!detail?.unpublished" />
      <section v-else-if="!isViewingFailedRun" class="card"><div class="card-head"><h2>指数情况</h2><small class="muted">{{ date }} 日线<span v-if="board?.prev_open_date"> · 对比 {{ board.prev_open_date }}</span></small></div>
        <div v-if="quotesAvailable" class="quote-grid"><button v-for="index in primary" :key="index.code" class="quote" :style="{'--index-color':index.color}" :aria-label="`${index.name}，查看行情`" @click="openMarketDrawer({...index,kind:'index'})">
          <strong>{{ index.name }}</strong><small>{{ index.code }}</small>
          <b>{{ quotes.get(index.code)?.close?.toFixed(2) ?? '暂无收盘' }}</b>
          <span :class="{ up:(quotes.get(index.code)?.change_pct ?? 0)>0, down:(quotes.get(index.code)?.change_pct ?? 0)<0 }">{{ quotes.get(index.code)?.change_pct == null ? '涨跌幅暂无' : `${signed(quotes.get(index.code)!.change_pct!)}%` }}</span>
        </button></div>
        <details v-if="otherQuotes.length" class="quiet"><summary>其他指数（{{ otherQuotes.length }}）</summary><div class="form-actions"><button v-for="q in otherQuotes" :key="q.code" class="btn small" @click="openMarketDrawer({...q,kind:'index'})">{{ q.name }} {{ q.close?.toFixed(2) ?? '暂无收盘' }}<template v-if="q.change_pct != null"> · {{ signed(q.change_pct) }}%</template></button></div></details>
      </section>

      <section v-else-if="!inProgress" class="card quiet-board">
        <details>
          <summary>查看 {{ date }} 当日收盘行情参考（与上述未成功运行无关）</summary>
          <div v-if="quotesAvailable" class="quote-grid" style="margin-top:10px"><button v-for="index in primary" :key="index.code" class="quote" :style="{'--index-color':index.color}" :aria-label="`${index.name}，查看行情`" @click="openMarketDrawer({...index,kind:'index'})">
            <strong>{{ index.name }}</strong><small>{{ index.code }}</small>
            <b>{{ quotes.get(index.code)?.close?.toFixed(2) ?? '暂无收盘' }}</b>
            <span :class="{ up:(quotes.get(index.code)?.change_pct ?? 0)>0, down:(quotes.get(index.code)?.change_pct ?? 0)<0 }">{{ quotes.get(index.code)?.change_pct == null ? '涨跌幅暂无' : `${signed(quotes.get(index.code)!.change_pct!)}%` }}</span>
          </button></div>
        </details>
      </section>

      <section v-if="!isViewingFailedRun && !detailLoading && !current?.indices?.length" class="card">
        <p v-if="!current && !detailError && timeline" class="muted">{{date}} 暂无已发布的大盘结论。</p>
        <template v-if="current"><h2>整体市场预期</h2>
          <div class="scenario-grid"><article v-for="s in scenarios" :key="s.key"><strong>{{scenarioNames[s.key]??s.label}} {{s.probability}}%</strong><p>{{namedText(s.path_hint)}}</p><p>B 点 · {{s.b_point?.trigger||s.b_point?.missing||'未记录'}}</p><p>失效 · {{s.invalidation}}</p></article></div>
        </template>
      </section>
      <section v-if="current && !isViewingFailedRun" class="card references">
        <details v-if="otherQuotes.length"><summary>{{date}} 其他指数行情（{{otherQuotes.length}}）</summary><div class="form-actions"><button v-for="q in otherQuotes" :key="q.code" class="btn small" @click="openMarketDrawer({...q,kind:'index'})">{{q.name}} {{q.close?.toFixed(2)??'暂无收盘'}}</button></div></details>
        <details><summary>版本与证据</summary>
          <p v-if="current.agent?.version_no">主 Agent v{{current.agent.version_no}} · {{current.agent.model_snapshot?.model_key}}</p>
          <p v-if="current.kind==='preopen'">已核消息 {{current.messages?.length??0}} 条 · {{current.adjust_diff||current.adjust_reason}}</p>
          <p v-for="g in notes.scope" :key="g">分析范围 · {{g}}</p><p>{{formatEvidenceList(current.evidence??[]).join(' · ')}}</p>
        </details>
      </section>
      <section v-if="!isViewingFailedRun" id="recap" class="card"><div class="card-head"><h2>{{selectedName}} · 预期变化与复盘</h2><span v-if="recap" class="pill">{{ states[recap.artifact_class] }}</span><UiSelect v-if="recaps.length > 1" v-model="selectedRecap" aria-label="复盘版本" :options="recaps.map(r => ({value:r.run_id,label:versionLabel(r)}))" /></div>
        <p v-if="!recapsAvailable" class="muted">复盘读取失败。</p><p v-else-if="!recap" class="muted">{{ date }} 暂无复盘记录。</p>
        <RecomputedFacts :key="selectedRecap" label="复盘" :items="recap?.recomputed" />
        <MarketJourney :day="date" :previous="board?.prev_open_date??''" :code="selectedCode" :name="selectedName" :recap="recap??null" :selected-run="selectedRun" :refresh-key="refreshKey" />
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
  .scenario-grid { grid-template-columns:1fr;gap:6px }
  .quote,.forecast-option { padding:8px 9px }
  .run-quote-num b { font-size:17px }
}
.overview-head,.date-control { display:flex;align-items:center;gap:10px;flex-wrap:wrap }
.overview-head { justify-content:space-between;margin-bottom:12px }
.overview-head h1 { font-size:21px;margin:0 }
.overview-head .muted,.date-control { font-size:13px }
.card-head { margin-bottom:10px }
.quote-grid,.forecast-options { display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:8px }
.quote,.forecast-option { border:1px solid var(--line);border-inline-start:4px solid var(--index-color);border-radius:8px;background:var(--hs-bg-surface);text-align:start;padding:8px 12px;font:inherit;cursor:pointer;color:inherit }
.quote { display:grid;grid-template-columns:auto auto;align-items:baseline;justify-content:space-between;column-gap:4px }
.quote small,.quote span { font-size:12px }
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
.trend-summary { margin:10px 0 }
.scenario-grid { display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:14px }
.scenario-grid article { border-top:1px solid var(--line);padding-top:10px }
.scenario-grid article strong { display:block;margin-bottom:2px;font-variant-numeric:tabular-nums }
.scenario-grid details { margin-top:6px }
.quiet,summary { font-size:12px }
.quiet { margin-top:8px;overflow-wrap:anywhere }
summary { cursor:pointer;width:fit-content }
.quiet .form-actions { margin-top:8px }
.overview .muted { margin:5px 0 }
.quote,.forecast-option { transition:background-color var(--hs-dur-fast) var(--hs-ease-out),border-color var(--hs-dur-fast) var(--hs-ease-out) }
.quote:hover,.forecast-option:hover { background:var(--hs-bg-surface-hover);border-color:var(--hs-border-strong) }
.commentary-summary { margin:6px 0 0;font-size:15px;line-height:1.7;color:var(--hs-text-primary) }
.commentary-invalidation { color:var(--hs-status-warn);font-size:13px;line-height:1.65 }
.commentary-research { margin-top:8px;font-size:13px;color:var(--hs-text-secondary) }
.commentary-research summary { cursor:pointer;color:var(--hs-text-secondary) }
.commentary-research .findings { margin:10px 0 0;padding-left:20px;display:grid;gap:10px }
.findings li { font-size:13px;line-height:1.65 }
.findings strong { color:var(--hs-text-primary) }
.findings p { margin:4px 0 0 }
.evidence-tags { display:flex;flex-wrap:wrap;gap:6px;margin-top:6px }
.evidence-tag { padding:2px 8px;border-radius:999px;background:var(--hs-bg-inset);color:var(--hs-text-secondary);font-size:12px }
.failure-line { font-size:13px;overflow-wrap:anywhere }
.quiet-board summary { font-size:13px;color:var(--ink-2) }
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

.overview{min-width:0;overflow-wrap:anywhere}.briefing{border-left:3px solid var(--hs-accent);margin:12px 0;padding:13px 16px}.meta-line,.highlights,.references{display:flex;align-items:baseline;gap:6px 12px;flex-wrap:wrap;font-size:13px;color:var(--hs-text-secondary)}.meta-line h2{font-size:15px;color:var(--hs-text-primary);margin:0}.stamp{margin-left:auto}.lead{font-size:17px;font-weight:650;line-height:1.55;margin-top:6px}.highlights{margin-top:8px}.highlights span{background:var(--hs-bg-inset);padding:4px 8px;border-radius:5px}.gap-notes summary{color:var(--hs-status-warn);font-size:13px}.gap-notes,.briefing p{font-size:13px;margin:6px 0 0}.references details[open]{flex-basis:100%}.references summary{font-size:13px}.overview :deep(.analysis-points){margin-bottom:8px}.overview :deep(.points-head){margin-bottom:3px}.overview :deep(.points-list){padding:3px 0}.overview #recap{scroll-margin-top:72px}.overview .card{min-width:0}.overview :deep(.point){min-height:32px}
@media(max-width:767px){.stamp{margin:0}.meta-line{gap:4px 8px;font-size:12px}.lead{font-size:15px}.overview-head{gap:6px}.overview-head .date-control{gap:5px}.scenario-grid{grid-template-columns:1fr}.overview :deep(.point),.overview-head button{min-height:44px}.references{display:block}.references summary{padding:8px 0}}
@media(max-width:767px){.briefing .highlights:not(.num){display:none}.briefing{padding:10px 12px}.overview-head{margin-bottom:6px}.commentary-research summary{padding:8px 0}}
</style>
