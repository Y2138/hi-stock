<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { apiClient } from '../api/client';
import { quoteTime } from '../api/manual-research';
import { formatEvidenceList, parseGapItem, type AnalysisTimeline } from '../utils/analysis-format';
import { recordedText } from '../utils/instrument-names';
import { reportOfDetail, type MarketReport, type MarketRunDetail } from '../utils/market-report';
import UiSelect from './forms/UiSelect.vue';

const props = defineProps<{
  day: string; previous: string; code: string; name: string;
  recap: MarketReport | null; selectedRun: string; refreshKey: number;
}>();

type Report = MarketReport & { created_at?: string; late?: boolean; rationale?: string };
type Stage = 'postclose' | 'preopen' | 'intraday';
const labels = { postclose: '上次盘后', preopen: '当日盘前', intraday: '盘中跟踪' };
const scenarioNames: Record<string,string> = { base: '基准', bull: '偏强', bear: '偏弱' };
const root = '/api/workbench/';
const timeline = ref<AnalysisTimeline | null>(null), prior = ref<Report | null>(null);
const loading = ref(false), errors = ref<string[]>([]), retry = ref(0);
const intradayId = ref('');
const intraday = computed(() => timeline.value?.items.filter(t => t.session_phase === 'intraday' && t.published) ?? []);
const preopen = computed(() => {
  const points = timeline.value?.items.filter(t => t.session_phase === 'preopen' && t.published) ?? [];
  return points.find(t => t.formal) ?? points.at(-1);
});
function stamp(at?: string) { return at && Number.isFinite(Date.parse(at)) ? quoteTime(at).slice(5,16) : '时点待核'; }
function text(value: unknown) {
  return recordedText(value).replace(/(postclose|preopen|intraday):run:(\d+)/g, (_, key: Stage, id) => `${labels[key]} #${id}`);
}
watch(() => [props.day, props.previous, props.refreshKey, retry.value], async (_, __, onCleanup) => {
  let cancelled = false;
  onCleanup(() => { cancelled = true; });
  loading.value = true;
  const { day, previous } = props;
  timeline.value = null; prior.value = null; errors.value = []; intradayId.value = '';
  if (!day) { loading.value = false; return; }
  const [baseline, points] = await Promise.all([
    previous && previous < day ? apiClient.get<{ for_date: string; versions: Report[] }>(`${root}expectations/next-open?date=${previous}`) : null,
    apiClient.get<AnalysisTimeline>(`${root}analysis/market/timeline?date=${day}`),
  ]);
  if (cancelled) return;
  if (baseline?.ok && baseline.data.for_date === day) {
    prior.value = baseline.data.versions.find(r => r.target_date === previous && r.for_date === day && r.kind === 'postclose' && r.formal && !r.late) ?? null;
  } else if (baseline?.ok === false) errors.value.push('盘后预期');
  if (points.ok && points.data.date === day) timeline.value = points.data;
  else errors.value.push('当日时点');
  loading.value = false;
}, {immediate:true});

watch([intraday, () => props.selectedRun], ([points, id]) => {
  intradayId.value = points.find(t => t.run_id === id)?.run_id ?? points.at(-1)?.run_id ?? '';
}, {immediate:true});

function useStage(stage: 'preopen' | 'intraday', id: () => string) {
  const report = ref<Report | null>(null), pending = ref(false), error = ref('');
  watch([id, () => props.day, () => props.refreshKey, retry], async ([run, day], _, onCleanup) => {
    let cancelled = false;
    onCleanup(() => { cancelled = true; });
    report.value = null; pending.value = !!run; error.value = '';
    if (!run) return;
    const result = await apiClient.get<MarketRunDetail>(`${root}analysis/market/runs/${run}`);
    if (cancelled) return;
    pending.value = false;
    if (!result.ok) { error.value = '读取失败'; return; }
    const r = reportOfDetail(result.data);
    if (r?.run_id !== run || r.kind !== stage || r.target_date !== day || r.for_date !== day) {
      error.value = '未取得该适用日的结论'; return;
    }
    report.value = r;
  }, {immediate:true});
  return { report, pending, error };
}
const morning = useStage('preopen', () => preopen.value?.run_id ?? '');
const live = useStage('intraday', () => intradayId.value);
const currentRecap = computed<Report | null>(() => props.recap?.target_date === props.day && props.recap.kind === 'recap' ? props.recap : null);
const deviations = computed(() => (currentRecap.value?.deviations ?? []).map(text));
const focused = computed(() => deviations.value.find(d => d.startsWith(props.name) || d.startsWith(props.code)));
const other = computed(() => deviations.value.filter(d => d !== focused.value));
const fact = computed(() => currentRecap.value?.facts?.find(row => row.code === props.code));
const method = computed(() => currentRecap.value?.evidence?.filter(r => /^(postclose|preopen):run:\d+$/.test(r)) ?? []);
function point(stage: Stage, r: Report | null, time: string | undefined, empty: string) {
  const index = r?.indices?.find(i => i.index_code === props.code);
  const typedIndex = index as {decision?: string; judgement?: {outlook?: string}} | undefined;
  const scenarios = (index?.scenarios ?? []).filter(s => Number.isFinite(s.probability));
  const main = [...scenarios].sort((a,b) => b.probability - a.probability)[0];
  const pre = morning.report.value;
  // Compare the same scenario against the applicable formal version only.
  const compare = stage === 'intraday' && pre?.formal && !pre.late ? pre : stage !== 'postclose' ? prior.value : null;
  const before = compare?.indices?.find(i => i.index_code === props.code)?.scenarios?.find(s => s.key === main?.key);
  const diff = main && before && Number.isFinite(before.probability) ? Number((main.probability - before.probability).toFixed(2)) : null;
  const decision = typedIndex?.decision ?? r?.decision;
  const formal = r?.formal && !r.late && stage !== 'intraday';
  return {stage, r, time, empty, main, formal, diff, compare,
    title: main ? scenarioNames[main.key] ?? main.label ?? '主要情景' : '',
    decision: stage === 'preopen' ? decision === 'maintain' ? '维持' : decision === 'adjust' ? '调整' : '' : '',
    path: (main as {title?: string} | undefined)?.title || main?.path_hint || typedIndex?.judgement?.outlook || index?.trend_summary,
    cited: formal && method.value.includes(`${stage}:run:${r?.run_id}`),
  };
}
const stages = computed(() => [
  point('postclose', prior.value, prior.value?.created_at, !props.previous ? '上一开市日待核' : errors.value.includes('盘后预期') ? '盘后预期读取失败' : '暂无适用的正式预期'),
  point('preopen', morning.report.value, preopen.value?.analysis_at, morning.pending.value ? '读取中…' : morning.error.value || (timeline.value ? '暂无已发布的盘前调整' : '当日时点读取失败')),
  point('intraday', live.report.value, intraday.value.find(t => t.run_id === intradayId.value)?.analysis_at, live.pending.value ? '读取中…' : live.error.value || (timeline.value ? '暂无已发布的盘中判断' : '当日时点读取失败')),
]);
const failure = computed(() => errors.value.length || morning.error.value || live.error.value);
function signed(n: number) {return `${n > 0 ? '+' : ''}${n.toFixed(2)}%`;}
</script>

<template>
  <div class="journey">
    <div class="j-head">
      <strong>{{name}} · {{day}} 预期变化</strong>
      <UiSelect v-if="intraday.length > 1" v-model="intradayId" aria-label="盘中对照时点"
        :options="intraday.map(t => ({value:t.run_id,label:`盘中 ${stamp(t.analysis_at)} · #${t.run_id}`}))" />
      <button v-if="failure" type="button" class="btn small" @click="retry++">重新读取对照</button>
    </div>
    <p v-if="loading" role="status" class="muted">正在读取同一适用日的预期…</p>
    <div v-else class="j-steps">
      <article v-for="s in stages" :key="s.stage" :class="{chosen:s.r?.run_id === selectedRun}">
        <div class="j-head"><strong>{{labels[s.stage]}}</strong>
          <RouterLink v-if="s.r" :to="{path:'/expectation',query:{date:s.r.target_date,run:s.r.run_id}}">#{{s.r.run_id}} ↗</RouterLink>
        </div>
        <template v-if="s.r">
          <p class="muted num">{{stamp(s.time)}} · {{s.formal ? '正式' : s.r.late ? '迟到补录 · 非正式' : '非正式'}}<span v-if="s.cited"> · 复盘已引用</span></p>
          <p v-if="s.r.late && s.r.created_at" class="muted num">发布于 {{stamp(s.r.created_at)}}，仅供回看</p>
          <p v-if="s.main" class="j-main"><strong>{{s.decision}} {{s.title}} {{s.main.probability}}%</strong>
            <span v-if="s.diff != null" class="muted">较 #{{s.compare?.run_id}} 同情景{{s.diff === 0 ? '持平' : ` ${s.diff>0?'+':''}${s.diff} 个百分点`}}</span>
          </p>
          <p>{{s.path ? text(s.path) : '原报告未提供该指数路径'}}</p>
        </template>
        <p v-else class="muted">{{s.empty}}</p>
      </article>
    </div>
    <template v-if="currentRecap">
      <div class="j-head j-review"><strong>实际走势 · {{name}}</strong>
        <RouterLink :to="{path:'/expectation',query:{date:day,run:currentRecap.run_id},hash:'#recap'}">复盘 #{{currentRecap.run_id}}</RouterLink>
        <span v-if="fact" class="num">收盘 {{fact.close?.toFixed(2) ?? '—'}} <b v-if="fact.return_pct != null" :class="{up:fact.return_pct>0,down:fact.return_pct<0}">{{signed(fact.return_pct)}}</b></span>
      </div>
      <p v-if="currentRecap.non_formal_reason" class="muted">{{currentRecap.non_formal_reason}}</p>
      <p v-if="method.length" class="muted">原复盘引用 {{method.map(text).join('、')}}</p>
      <p v-if="focused">{{focused}}</p>
      <p v-else class="muted">原版未单列该指数的偏离说明。</p>
      <details v-if="currentRecap.rationale || other.length"><summary>综合复盘与其他偏离（{{other.length}}）</summary>
        <p v-if="currentRecap.rationale">{{text(currentRecap.rationale)}}</p>
        <p v-for="(d,i) in other" :key="i">{{d}}</p>
      </details>
      <details><summary>经验候选 {{currentRecap.memory_candidates?.length ?? 0}} 条 · 经验复核 {{currentRecap.memory_review?.length ?? 0}} 条</summary>
        <p v-if="currentRecap.memory_applied?.length" class="muted">另有 {{currentRecap.memory_applied.length}} 条历史经验提供参考，不代表实际采用。</p>
        <p v-for="item in currentRecap.memory_review" :key="item.ref"><strong>{{item.decision}}</strong> · 经验 #{{item.ref.split(':')[1] ?? item.ref}} · {{text(item.reason)}}</p>
        <p v-for="(m,i) in currentRecap.memory_candidates" :key="i"><strong>{{currentRecap.proposal_states ? (currentRecap.proposal_states[m.title] ?? '未关联提案') : '审批状态暂不可读'}}</strong> · {{m.title}}</p>
        <p v-if="!currentRecap.memory_review?.length && !currentRecap.memory_candidates?.length" class="muted">本次无新增候选或复核记录。</p>
      </details>
      <details><summary>指数走势与复盘依据</summary>
        <div v-if="currentRecap.facts?.length" class="table-scroll" role="region" aria-label="复盘指数明细" tabindex="0">
          <table class="table num"><thead><tr><th>指数</th><th>开盘</th><th>最高 / 最低</th><th>收盘</th><th>涨跌幅</th></tr></thead>
            <tbody><tr v-for="f in currentRecap.facts" :key="f.code" :class="{chosen:f.code===code}"><td>{{f.name}}</td><td>{{f.open ?? '—'}}</td><td>{{f.high ?? '—'}} / {{f.low ?? '—'}}</td><td>{{f.close ?? '—'}}</td><td :class="{up:(f.return_pct??0)>0,down:(f.return_pct??0)<0}">{{f.return_pct==null?'—':signed(f.return_pct)}}</td></tr></tbody>
          </table>
        </div>
        <p v-else class="muted">原版未记录指数行情明细。</p>
        <p v-for="g in currentRecap.gaps" :key="g">缺项 · {{parseGapItem(g).summary}}</p>
        <p v-if="currentRecap.evidence?.length">{{formatEvidenceList(currentRecap.evidence).map(text).join(' · ')}}</p>
      </details>
    </template>
  </div>
</template>

<style scoped>
.journey { min-width:0; font-size:14px; overflow-wrap:anywhere; line-height:1.65 }
.j-head,.j-main { display:flex; flex-wrap:wrap; gap:4px 10px; align-items:center }
.j-head a { margin-left:auto; color:var(--hs-accent-text); font-size:13px }
.j-steps { display:grid; gap:10px; grid-template-columns:repeat(3,minmax(0,1fr)); margin:10px 0 }
article { background:var(--hs-bg-inset); border:1px solid var(--hs-border-subtle); border-radius:var(--hs-radius-inset); padding:10px 12px }
p { margin:6px 0; color:var(--hs-text-secondary) }
.muted { font-size:13px; color:var(--hs-text-muted) }
.j-main strong { color:var(--hs-accent-text); font-size:15px; font-variant-numeric:tabular-nums }
.chosen { background:var(--hs-accent-soft); border-color:var(--hs-accent-border) }
.j-review { padding-top:6px }
.up { color:var(--hs-market-up) }.down { color:var(--hs-market-down) }
details { border-top:1px solid var(--hs-border-subtle); margin-top:8px }
summary { padding:8px 0 2px; cursor:pointer; color:var(--hs-accent-text); font-weight:600 }
.table-scroll { max-width:100%; overflow-x:auto }
th,td { white-space:nowrap }
@media(max-width:980px){.j-steps{grid-template-columns:minmax(0,1fr)}}
@media(max-width:767px){summary,.j-head a{min-height:44px;align-content:center}.j-head :deep(.ui-trigger){max-width:100%;min-height:44px}}
</style>
