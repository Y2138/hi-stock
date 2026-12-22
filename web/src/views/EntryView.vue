<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { apiClient } from '../api/client';
import type { InstanceInfo } from '../api/types';
import { canRenew, decisions, entryCheck, entryLevels, entryTiming, reviewGroups, type EntryPlans, type EntryRun, type EntryDetail } from '../api/entry-check';
import EntryPlanRows from '../components/EntryPlanRows.vue';
import { manualPhase, quoteSession, quoteTime } from '../api/manual-research';
import UiSelect from '../components/forms/UiSelect.vue';
import UiConfirmAction from '../components/forms/UiConfirmAction.vue';
import { clockText, isInFlight, runStatusText, runStatusTone } from '../utils/task-status';
import { signedPct } from '../utils/home-market';

const route = useRoute();
const router = useRouter();
const code = computed(() => route.query.code === undefined ? undefined : String(route.query.code ?? '').trim().toUpperCase());
const invalid = computed(() => code.value !== undefined && !/^\d{6}\.(SH|SZ|BJ)$/.test(code.value));
const runs = ref<EntryRun[]>([]);
const detail = ref<EntryDetail>();
const loading = ref(false);
type Action = 'check' | 'review' | 'renew';
const starting = ref<'' | Action>('');
const plans = ref<EntryPlans>();
const showPlans = ref(false);
const planError = ref('');
const canWrite = ref(false);
const error = ref('');
const listError = ref('');
const now = ref(new Date());
const tick = window.setInterval(() => { now.value = new Date(); }, 10000);
const phase = computed(() => quoteSession(now.value).endsWith('lunch') ? 'lunch' : manualPhase(now.value));
const active = computed(() => runs.value.find(r => isInFlight(r.status)));
const live = computed(() => isInFlight(detail.value?.status));
const disabled = computed(() => invalid.value || !canWrite.value || loading.value || !!starting.value || !!active.value || live.value || !phase.value || phase.value === 'lunch');
const reviews = computed(() => reviewGroups(detail.value?.artifacts ?? []));
const reportPlans = computed(() => detail.value?.artifacts.filter(r => r.kind === 'entry_plan') ?? []);
const options = computed(() => {
  const items = [...runs.value];
  if (detail.value && !items.some(r => r.id === detail.value!.id)) items.unshift(detail.value);
  return items.map(r => ({ value:r.id, label:`#${r.id} · ${clockText(r.started_at || r.created_at)} · ${runStatusText(r.status)}` }));
});
const groups = computed(() => {
  const latest = detail.value?.id === runs.value[0]?.id && ['success','partial'].includes(detail.value?.status ?? '');
  const rows = (detail.value?.artifacts ?? []).filter(r => r.kind === 'entry_check').filter(r => code.value === undefined || r.code === code.value)
    .map(r => ({ ...r, ...entryLevels(r), timing:live.value ? '本轮未完成' : entryTiming(r, now.value, latest) }));
  return [
    { label:'重点 · 模型确认', rows:rows.filter(r => r.focused && r.decision !== 'blocked') },
    { label:'待复核 · 不作入场判断', rows:rows.filter(r => r.decision === 'blocked') },
    { label:'行情观察', rows:rows.filter(r => !r.focused && r.decision !== 'blocked') },
  ];
});
let seq = 0;
let planSeq = 0;
let timer: number | undefined;
async function readPlans() {
  const request = ++planSeq;
  plans.value = undefined;
  planError.value = '';
  const res = await entryCheck.plans();
  if (request !== planSeq) return;
  if (res.ok) plans.value = res.data;
  else planError.value = res.message || '请重试';
}
async function read(id: string, request: number) {
  const res = await entryCheck.read(id);
  if (request !== seq) return;
  loading.value = false;
  if (!res.ok) error.value = `读取 #${id} 失败：${res.message}`;
  else {
    error.value = '';
    const finished = (live.value || active.value?.id === id) && !isInFlight(res.data.status);
    detail.value = res.data;
    const run = runs.value.find(r => r.id === id);
    if (run) run.status = res.data.status;
    if (finished) void readPlans();
  }
  if (live.value || active.value?.id === id) timer = window.setTimeout(() => read(id, request), 5000);
}
async function refresh() {
  const request = ++seq;
  window.clearTimeout(timer);
  loading.value = true;
  detail.value = undefined;
  error.value = listError.value = '';
  void readPlans();
  const [history, instance] = await Promise.all([entryCheck.list(), apiClient.get<InstanceInfo>('/api/workbench/instance')]);
  if (request !== seq) return;
  canWrite.value = instance.ok && instance.data.can_write && !!instance.data.write_capabilities?.includes('plan');
  runs.value = history.ok ? history.data : [];
  if (!history.ok) listError.value = `历史读取失败：${history.message}`;
  const id = route.query.run_id === undefined ? runs.value[0]?.id : String(route.query.run_id);
  if (id !== undefined) await read(id, request);
  else loading.value = false;
}
function choose(id: string) {
  return router.push({ name:'entry', query:{ code:code.value, run_id:id } });
}
async function start(action:Action = 'check') {
  now.value = new Date();
  if (disabled.value || (action === 'review' && phase.value !== 'postclose') || (action === 'renew' && !canRenew(plans.value, now.value))) return;
  const request = seq;
  starting.value = action;
  const res = await (action === 'check' ? entryCheck.start(code.value) : entryCheck[action]());
  starting.value = '';
  if (request !== seq) return;
  if (!res.ok) error.value = `提交失败：${res.message}`;
  else if (action !== 'check') await router.push({ name:'entry', query:{ run_id:String(res.data.run_id) } });
  else await choose(String(res.data.run_id));
}
watch(() => route.fullPath, () => { showPlans.value = false; void refresh(); }, { immediate:true });
watch(phase, () => { void readPlans(); });
onBeforeUnmount(() => { seq++; planSeq++; window.clearTimeout(timer); window.clearInterval(tick); });
</script>

<template>
  <div class="entry-page">
    <header class="card">
      <div class="card-head">
        <h1 class="page-title">买点检查</h1>
        <strong v-if="code">{{ code }}</strong>
        <RouterLink v-if="code !== undefined" class="btn small" to="/entry">返回全池</RouterLink>
        <div class="head-actions">
          <button class="btn small" :disabled="loading || !!starting" @click="refresh">刷新记录</button>
          <button v-if="active && !live" class="btn small" @click="choose(active.id)">查看在途 #{{ active.id }}</button>
          <UiConfirmAction v-else :key="route.fullPath + phase" :disabled="disabled" :label="starting === 'check' ? '提交中…' : code ? '检查单股' : '检查全池'"
            :title="`确认检查${code ?? '全池'}？`" :description="`${phase === 'postclose' ? '盘后仅供次日观察。' : ''}将获取行情并对重点标的调用模型，不入池、不交易。`" @confirm="start()" />
          <UiConfirmAction :key="'review' + route.fullPath + phase" :disabled="disabled || phase !== 'postclose'" :label="starting === 'review' ? '提交中…' : '存量复核'"
            title="确认复核整个关注池？" description="将调用模型，逐条复核关注池全部有效来源，不限当前股票。只生成建议，不修改计划，绝不自动失效。" @confirm="start('review')" />
        </div>
      </div>
      <p class="hs-body-text">交易日 10:30 / 14:00 · 重点股由模型确认，其余仅看行情。试跑来源只读，待复核不建议买入。存量复核仅限盘后。</p>
      <p v-if="invalid" class="hs-danger" role="alert">股票代码无效，请从关注池或价值研究重新选择。</p>
      <p v-if="phase !== 'intraday'" class="hs-note">{{ phase === 'postclose' ? '盘后仅供次日观察，开盘后请重新核价。' : phase === 'lunch' ? '午休中，复市后可确认。' : '当前仅可回看记录。' }}</p>
      <p v-if="!loading && !canWrite" class="hs-note">当前只读或未取得运行权限。</p>
      <template v-if="plans">
        <div class="line">
          <button class="btn small" aria-controls="current-plans" :aria-expanded="showPlans" @click="showPlans = !showPlans">{{ showPlans ? '收起' : '查看' }}全池观察计划 · 需更新 {{ plans.pending }} · 已过期 {{ plans.expired }}</button>
          <UiConfirmAction v-if="canRenew(plans, now)" :key="'renew' + route.fullPath + plans.day + plans.pending" :disabled="disabled" :label="starting === 'renew' ? '提交中…' : '更新观察计划'"
            title="确认更新观察计划？" :description="`将调用模型，为全池需更新的 ${plans.pending} 条来源生成${plans.next_day || '下一交易日'}观察计划，不限当前股票。非买点，不覆盖历史研究，不自动失效。`" @confirm="start('renew')" />
        </div>
        <div id="current-plans" v-if="showPlans"><EntryPlanRows :rows="plans.plans ?? []" :now="now" /></div>
      </template>
      <p v-else-if="planError" class="hs-danger" role="alert">观察计划读取失败：{{ planError }} <button class="btn small" @click="readPlans()">重试</button></p>
      <p v-else class="hs-note" role="status">正在读取观察计划…</p>
      <div v-if="options.length" class="history">
        <UiSelect aria-label="按运行号回看" :disabled="loading || !!starting" :model-value="detail?.id ?? ''" :options="options" @change="choose" />
        <span v-if="detail" class="pill" :class="runStatusTone(detail.status)" role="status">{{ runStatusText(detail.status) }}</span>
        <span v-if="live">{{ reportPlans.length ? '更新计划中' : reviews.length ? '复核中' : '运行中' }}，自动更新结果…</span>
        <span v-else-if="detail?.status === 'failed'">本次检查失败，请核对缺口后重新发起。</span>
      </div>
    </header>
    <p v-if="error || listError" class="card hs-danger" role="alert">{{ [listError,error].filter(Boolean).join('；') }} <button class="btn small" @click="refresh">重新读取</button></p>
    <div v-if="loading" class="hs-skeleton" role="status" aria-label="正在读取买点检查"></div>
    <p v-else-if="!detail && !listError && !error" class="empty-box">暂无买点检查记录。</p>
    <template v-if="detail">
      <p v-if="detail.data_gaps?.length" class="card hs-danger">本轮缺口：{{ detail.data_gaps.join('；') }}</p>
      <section v-if="reportPlans.length" class="card" aria-label="观察计划报告">
        <strong>观察计划 · #{{ detail.id }} · {{ reportPlans.length }} 条来源</strong>
        <EntryPlanRows :rows="reportPlans" :now="now" replay />
      </section>
      <section v-if="reviews.length" aria-label="存量复核">
        <p class="hs-body-text"><strong>存量复核 · 本次 {{ detail.artifacts.length }} 条来源 · 只读</strong>　「建议失效」不代表已失效。<RouterLink to="/pool">到关注池查看依据</RouterLink></p>
        <details v-for="group in reviews" :key="detail.id + group.decision" class="card" :open="group.decision === 'retire' && !!group.rows.length">
          <summary>{{ group.decision === 'pending' && live ? '复核中' : group.label }} · {{ group.rows.length }} 条来源</summary>
          <article v-for="r in group.rows" :key="r.entry_id">
            <div class="line">
              <strong>{{ r.name || '名称待核' }} <span class="hs-code">{{ r.code }}</span></strong>
              <span>{{ r.label || '来源' }} · #{{ r.entry_id }}</span>
              <span class="hs-note">{{ r.price ?? '—' }} · 行情截至 {{ quoteTime(r.quote_at) }}</span>
            </div>
            <p class="hs-body-text">{{ r.reason || (live && !r.decision ? '复核中…' : '未记录依据') }}</p>
            <p v-if="r.next_check">下次核验：{{ r.next_check }}</p>
            <p v-if="r.gaps?.length" class="hs-danger">缺口：{{ r.gaps.join('；') }}</p>
            <p class="hs-note">复核日 {{ r.day || '—' }} · 计划日 {{ r.plan_day || '—' }} · {{ r.source_ref || '未记录来源' }}</p>
          </article>
          <p v-if="!group.rows.length" class="hs-note">暂无此类来源。</p>
        </details>
      </section>
      <p v-if="!live && !reportPlans.length && !reviews.length && !groups.some(g => g.rows.length)" class="empty-box">本轮暂无{{ code || '' }}检查结果。</p>
      <details v-for="(group,i) in groups" :key="detail.id + group.label" class="card" :open="i===0 || !!code" v-show="group.rows.length">
        <summary>{{ group.label }} · {{ group.rows.length }}</summary>
        <article v-for="r in group.rows" :key="r.code">
          <div class="line">
            <strong>{{ r.name || '名称待核' }} <span class="hs-code">{{ r.code }}</span></strong>
            <span>{{ r.price ?? '—' }} <span :class="{'hs-up':(r.pct ?? 0)>0,'hs-down':(r.pct ?? 0)<0}">{{ signedPct(r.pct) }}</span></span>
            <span class="hs-note">行情截至 {{ quoteTime(r.quote_at) }}</span>
            <span v-if="r.timing" class="pill warn">{{ r.timing }} · 只读</span>
          </div>
          <div class="line">
            <span class="pill" :class="r.decision==='blocked' || r.decision==='avoid' ? 'bad' : r.decision==='wait' ? 'warn' : !r.timing && r.decision==='consider' ? 'ok' : ''">{{ live && r.focused && r.decision==='observe' ? '确认中' : (r.timing ? '原判断：' : '') + (r.decision ? decisions[r.decision] : '待核') }}</span>
            <span>{{ r.timing ? '原推荐度' : '推荐度' }} {{ r.score == null ? '—' : `${r.score}/100` }}</span>
            <span>失效位 {{ r.stop ?? '—' }}</span><span>{{ r.target && !r.rr_note ? '历史目标（未复核）' : '波段强压力目标' }} {{ r.target ?? '—' }}</span><span>盈亏比（未扣费） {{ r.ratio ?? '—' }}</span>
            <span v-if="r.perShareRisk && r.price" class="hs-note">每股风险 {{ r.perShareRisk.toFixed(2) }} 元 · {{ (r.perShareRisk/r.price*100).toFixed(2) }}%</span>
          </div>
          <p v-if="r.rr_note" class="hs-note">{{ r.rr_note }}</p>
          <p v-if="r.reference" class="hs-note">历史压力参考 {{ r.reference }}（非近期目标）{{ r.reference_basis }}</p>
          <p v-if="r.summary" class="hs-body-text">{{ r.summary }}</p>
          <p v-if="r.decision==='blocked' || r.gaps?.length" :class="r.decision==='blocked' ? 'hs-danger' : 'hs-note'">缺口：{{ [r.decision==='blocked' && r.reason, ...(r.gaps || [])].filter(Boolean).join('；') || '未记录' }}</p>
          <details>
            <summary>理由与来源 · {{ r.source_count ?? r.sources?.length ?? '—' }}</summary>
            <dl class="hs-facts">
              <dt>判断依据</dt><dd>{{ r.reason || '未记录' }}</dd>
              <dt>风险</dt><dd>{{ r.risk || '未记录' }}</dd>
              <dt>强压力依据</dt><dd>{{ r.target_basis || r.reference_basis || '未记录' }}</dd>
              <template v-for="s in r.sources" :key="s.source_ref"><dt>{{ s.label || '来源' }}</dt><dd>{{ s.reason || '未记录' }} <span class="hs-note">{{ s.source_ref }}</span></dd></template>
            </dl>
          </details>
        </article>
      </details>
    </template>
  </div>
</template>

<style scoped>
.entry-page { font-variant-numeric:tabular-nums; overflow-wrap:anywhere }
.head-actions { display:flex; flex-wrap:wrap; gap:6px }
.history, .line { display:flex; flex-wrap:wrap; align-items:center; gap:6px 16px; margin-top:10px }
.line .hs-note { margin:0 }
.hs-skeleton { height:120px }
article { border-top:1px solid var(--hs-border-subtle); padding:6px 0 }
summary { cursor:pointer; color:var(--hs-accent-text); padding:10px 0 }
.card > summary { font-weight:700 }
@media(max-width:767px) {
  .history, .line { display:grid; justify-items:start; grid-template-columns:minmax(0,1fr) }
  .history :deep(.ui-trigger) { max-width:100% }
  summary { min-height:44px }
}
</style>
