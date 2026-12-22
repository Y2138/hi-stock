<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { apiClient } from '../api/client';
import type { InstanceInfo } from '../api/types';
import { manualResearch, isActive, manualPhase, phaseLabel, quoteSession, quoteTime, statusLabel, type ManualKind, type ManualPrice, type ManualReport } from '../api/manual-research';
import { intradayAge, shanghaiClock } from '../utils/analysis-format';
import UiCheckbox from './forms/UiCheckbox.vue';
import UiInput from './forms/UiInput.vue';
import UiSelect from './forms/UiSelect.vue';
import ManualReportText from './ManualReportText.vue';

const props = defineProps<{
  kind: ManualKind; subject: string; label: string; disabled?: boolean;
  agents?: {id:string; name:string}[]; initialAgents?: string[];
}>();
const now = ref(new Date());
const phase = computed(() => manualPhase(now.value));
const clock = computed(() => shanghaiClock(now.value));
const singleWatch = computed(() => props.kind === 'watch' && props.subject !== 'all');
const writable = ref(false), permissionError = ref('');
const expanded = ref(false), force = ref(false), posting = ref(false), loading = ref(false);
const question = ref(''), agentIds = ref<string[]>([]);
const reports = ref<ManualReport[]>([]), selected = ref(''), error = ref(''), accepted = ref('');
const quotes = ref<ManualPrice[]>([]), checking = ref(false), quoteNotice = ref('');
const report = computed(() => reports.value.find(row => row.run_id === selected.value));
const active = computed(() => reports.value.find(row => isActive(row.status)));
const disabled = computed(() => posting.value || !phase.value || !writable.value || props.disabled || !!active.value || loading.value || !!accepted.value ||
  (singleWatch.value && (!agentIds.value.length || agentIds.value.length > 6)));
const historyOptions = computed(() => reports.value.map(row => ({value:row.run_id, label:`#${row.run_id} · ${row.day} ${phaseLabel(row.phase)} · ${statusLabel(row.status)}`})));
const canRecheck = computed(() => report.value && ['success','complete','partial'].includes(report.value.status) &&
  phase.value === 'intraday' && report.value.day === clock.value.date && report.value.phase === 'intraday' &&
  ['watch','pool'].includes(props.kind) && report.value.results?.some(r => r.code));
const hint = computed(() => {
  if (!phase.value) return '当前仅可回看，交易日 09:30 后可发起。';
  if (!writable.value) return permissionError.value || '当前实例不可发起研究。';
  if (props.disabled) return '当前没有可研究的对象。';
  if (phase.value === 'intraday' && clock.value.minutes >= 690 && clock.value.minutes < 780) return '午休需可核实的 11:30 行情。';
  return props.kind === 'digest' ? '仅汇总同一时段的可用主题，不发送邮件。' :
    props.kind === 'pool' ? '只提供复核建议，不更改关注状态。' : '仅生成研究报告，不覆盖正式版本。';
});
let tick: ReturnType<typeof setInterval>, poll: ReturnType<typeof setTimeout>, generation = 0;
async function permission() {
  const res = await apiClient.get<InstanceInfo>('/api/workbench/instance');
  writable.value = res.ok && res.data.can_write;
  permissionError.value = res.ok ? '' : res.message;
}
function resetQuotes() {
  quotes.value = []; quoteNotice.value = ''; checking.value = false;
}
function choose(id: string) {
  selected.value = id;
  resetQuotes();
  void reload(id);
}
async function reload(id = '') {
  clearTimeout(poll);
  const gen = ++generation;
  loading.value = true;
  error.value = '';
  if (id) {
    const r = await manualResearch.read(id);
    if (gen !== generation) return;
    if (!r.ok) error.value = r.message;
    else if (r.data.run_id !== id || r.data.kind !== props.kind || r.data.subject !== props.subject) error.value = '报告与当前研究对象不符。';
    else {
      const idx = reports.value.findIndex(x => x.run_id === id);
      if (idx >= 0) reports.value[idx] = r.data;
      else reports.value.unshift(r.data);
      accepted.value = '';
    }
  } else {
    const r = await manualResearch.list(props);
    if (gen !== generation) return;
    if (!r.ok) error.value = r.message;
    else {
      reports.value = r.data ?? [];
      selected.value = reports.value[0]?.run_id ?? '';
    }
  }
  loading.value = false;
  if (!error.value && isActive(report.value?.status ?? '')) poll = setTimeout(() => void reload(selected.value), 5000);
}
async function start(retry = false) {
  now.value = new Date();
  if (retry ? !writable.value || posting.value || loading.value || active.value || accepted.value || !selected.value : disabled.value) return;
  clearTimeout(poll);
  const gen = ++generation;
  posting.value = true; error.value = ''; resetQuotes();
  const r = retry ? await manualResearch.retry(selected.value) : await manualResearch.start(props, phase.value === 'intraday' && force.value, question.value, agentIds.value);
  if (gen !== generation) return;
  posting.value = false;
  if (!r.ok) { error.value = r.message; return; }
  const id = String(r.data.run_id ?? '');
  if (!id || (retry && id !== selected.value)) { error.value = '受理编号异常，请刷新记录核对。'; return; }
  selected.value = id;
  accepted.value = retry ? `已受理原号重试 #${id}` : `已受理 ${phaseLabel(r.data.phase ?? phase.value)}研究 #${id}`;
  await reload(selected.value);
}
async function recheck() {
  now.value = new Date();
  if (!canRecheck.value || checking.value) return;
  const session = quoteSession(now.value);
  resetQuotes();
  checking.value = true;
  const gen = generation, id = selected.value;
  const r = await manualResearch.prices(id);
  now.value = new Date();
  if (selected.value !== id || gen !== generation || session !== quoteSession(now.value)) return;
  checking.value = false;
  if (!r.ok) { quoteNotice.value = r.message; return; }
  quotes.value = (r.data.items ?? []).filter(p => p.price && p.price > 0 && p.as_of);
  const missing = new Set(report.value?.results?.map(row => row.code).filter(code => code && !quotes.value.some(p => p.code === code)));
  if (missing.size) quoteNotice.value = `${missing.size} 个标的缺有效报价，可重新核价。`;
}
function toggleAgent(id: string) {
  agentIds.value = agentIds.value.includes(id) ? agentIds.value.filter(x => x !== id) : [...agentIds.value,id];
}
watch(() => [props.kind,props.subject], () => {
  clearTimeout(poll); ++generation;
  force.value = false; loading.value = false; posting.value = false; selected.value = ''; accepted.value = ''; error.value = '';
  reports.value = []; question.value = ''; resetQuotes();
  agentIds.value = (props.initialAgents ?? []).filter(id => props.agents?.some(a => a.id === id));
  if (!agentIds.value.length && props.agents?.[0]) agentIds.value = [props.agents[0].id];
  void reload();
}, {immediate:true});
watch(() => quoteSession(now.value), () => { force.value = false; resetQuotes(); }, { flush: 'sync' });
onMounted(() => {
  void permission();
  tick = setInterval(() => { now.value = new Date(); }, 10000);
});
onBeforeUnmount(() => { ++generation; clearTimeout(poll); clearInterval(tick); });
</script>

<template>
  <section class="card manual-research" :aria-label="`${label}手动研究`" :data-manual-kind="kind" :data-manual-subject="subject">
    <div class="mr-line">
      <strong>{{ label }}</strong><span class="pill info">{{ phaseLabel(phase) }} · 非正式</span>
      <span v-if="active" role="status">#{{ active.run_id }} {{ statusLabel(active.status) }}</span>
      <button type="button" class="btn small mr-open" :aria-expanded="expanded" @click="expanded = !expanded">{{ expanded ? '收起' : '手动研究与记录' }}</button>
    </div>
    <template v-if="expanded">
      <div class="mr-line"><small class="muted">{{ clock.date }} · {{ hint }}</small><button v-if="permissionError" type="button" class="btn small" @click="permission">重查权限</button></div>
      <template v-if="singleWatch">
        <UiInput v-model="question" maxlength="2000" :disabled="posting" placeholder="希望重点研究什么？（选填）" aria-label="手动研究问题" />
        <div class="mr-line" role="group" aria-label="选择本次研究 Agent">
          <span v-if="!agents?.length" class="muted">暂无可用 Agent。</span>
          <label v-for="a in agents" :key="a.id"><UiCheckbox :model-value="agentIds.includes(a.id)" :disabled="posting || (agentIds.length >= 6 && !agentIds.includes(a.id))" @update:model-value="toggleAgent(a.id)" />{{ a.name }}</label>
        </div>
      </template>
      <div class="mr-line">
        <button type="button" class="btn primary small" :disabled="disabled" @click="start()">{{ posting ? '提交中…' : active || accepted ? '研究中…' : reports.length ? '重新分析' : '立即分析' }}</button>
        <label v-if="phase === 'intraday'"><UiCheckbox v-model="force" :disabled="!writable || posting" />强制刷新</label>
        <button type="button" class="btn small" :disabled="posting || checking || loading" @click="resetQuotes(); reload(accepted ? selected : '')">刷新记录</button>
      </div>
      <p v-if="accepted || (loading && !report)" role="status">{{ accepted || '读取记录中…' }}</p>
      <p v-if="error" role="alert">{{ error }} <button type="button" class="btn small" @click="reload(selected)">重读</button></p>
      <p v-else-if="!loading && !report && !posting" class="muted">暂无手动研究记录。</p>
      <template v-if="report">
        <div class="mr-line">
          <UiSelect :model-value="selected" :disabled="posting || checking" :options="historyOptions" aria-label="按运行号查看研究" @update:model-value="choose" />
          <span class="pill" :class="{warn:report.status === 'partial',bad:report.status === 'failed',ok:report.status === 'success'}" role="status">{{ statusLabel(report.status) }}</span>
          <button v-if="writable && phase && report.as_of && ['partial','failed'].includes(report.status)" class="btn small" type="button" :disabled="loading || posting || !!active || !!accepted" @click="start(true)">按原时点重试</button>
        </div>
        <small class="muted">{{ kind === 'events' ? '信息' : '行情' }}截至 {{ quoteTime(report.as_of) }}<template v-if="report.phase === 'intraday'"> · {{ intradayAge(report.as_of, now).text }}</template></small>
        <p v-for="gap in report.gaps" :key="gap" class="mr-gap">{{ gap }}</p>
        <div v-if="canRecheck" class="mr-line">
          <button type="button" class="btn small" :disabled="checking || posting || loading" @click="recheck">{{ checking ? '核价中…' : '重新核价' }}</button>
          <small class="muted">不改变原报告</small>
          <span v-if="quoteNotice" role="status" class="mr-gap">{{ quoteNotice }}</span>
        </div>
        <div v-for="price in quotes" :key="price.code" class="mr-line mr-quote">核价 {{ price.code }} · {{ price.price?.toFixed(2) }} · {{ quoteTime(price.as_of) }}</div>
        <p v-if="!report.results?.length && !isActive(report.status)" class="muted">本次没有可展示的结论。</p>
        <details v-for="(row,index) in report.results" :key="`${selected}-${row.id}-${index}`" :open="report.results?.length === 1">
          <summary>{{ row.label || row.id }} {{ row.code }} · {{ statusLabel(row.status) }}<span v-if="row.price != null && row.price > 0"> · {{ row.price.toFixed(2) }}</span></summary>
          <small v-if="row.as_of" class="muted">截至 {{ quoteTime(row.as_of) }}</small>
          <ManualReportText v-if="row.text" :text="row.text" />
          <p v-for="gap in row.gaps" :key="gap" class="mr-gap">{{ gap }}</p>
        </details>
      </template>
    </template>
  </section>
</template>

<style scoped>
.manual-research { display:grid; grid-template-columns:minmax(0,1fr); gap:10px; min-width:0; font-variant-numeric:tabular-nums; overflow-wrap:anywhere; }
.manual-research p { margin:0; white-space:pre-wrap; }
.mr-line, .mr-line label { display:flex; flex-wrap:wrap; align-items:center; gap:8px; min-width:0; }
.mr-line :deep(.control) { max-width:100%; min-width:0; white-space:normal; }
.mr-open { margin-inline-start:auto; }
.mr-gap { color:var(--hs-status-warn); }
.mr-quote { color:var(--hs-accent-text); }
details { padding-top:8px; border-top:1px solid var(--hs-border-subtle); }
summary { cursor:pointer; font-weight:600; }
@media(max-width:600px) { .mr-open { margin-inline-start:0; } .mr-line button { min-height:36px; } }
</style>
