<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { apiClient } from '../api/client';
import type { InstanceInfo } from '../api/types';
import { canAdopt, judgments, trackingRows, valueResearch, valueRows, valueRunMode, type ValueDetail, type ValuePlan, type ValueRun, type ValueSource } from '../api/value-research';
import UiConfirmAction from '../components/forms/UiConfirmAction.vue';
import { clockText, isInFlight, runStatusText, runStatusTone, VALUE_RESEARCH } from '../utils/task-status';
import UiSelect from '../components/forms/UiSelect.vue';
import SideDrawer from '../components/SideDrawer.vue';

const route = useRoute();
const router = useRouter();
const runs = ref<ValueRun[]>([]);
const detail = ref<ValueDetail>();
const loading = ref(false);
const starting = ref<'' | 'planned' | 'all'>('');
const plan = ref<ValuePlan>();
const planError = ref('');
const planStates = { due:'已到期', upcoming:'未到时间', closed:'休市', idle:'无到期流派', unknown:'交易日历待核', done:'已完成' };
const canWrite = ref(false);
const listError = ref('');
const error = ref('');
const preset = ref('');
const selected = ref('');
const branches = computed(() => detail.value?.artifacts ?? []);
const tracking = computed(() => route.query.run_id === undefined && route.query.view !== 'run');
const sources = ref<ValueSource[]>([]);
const formal = ref(false);
const adopting = ref('');
const feedback = ref({ ref: '', message: '', failed: false });
const trial = computed(() => detail.value?.trigger_kind === 'manual');
const rowsFor = (key: string) => tracking.value ? trackingRows(sources.value, formal.value, key) : valueRows(branches.value, key);
const rows = computed(() => rowsFor(preset.value));
const labels: Record<string,string> = { '价值一-便宜与预期派':'便宜与预期', '价值二-企业质量派':'企业质量', 'A股-价值派':'A 股价值' };
const presetNames = (keys: string[]) => keys?.map(k => labels[k] ?? k).join('、');
const tones = { opportunity:'ok', pending:'warn', blocked:'bad', no_opportunity:'' };
const tabs = computed(() => ['', ...new Set(tracking.value ? [...Object.keys(labels), ...sources.value.filter(s => s.active).map(s => s.preset)] : branches.value.map(b => b.preset))].map(key => ({
  key, label: key ? labels[key] ?? key : '全部', count: rowsFor(key).length,
})));
const stock = computed(() => rows.value.find(row => row.code === selected.value));
const live = computed(() => isInFlight(detail.value?.status));
const active = computed(() => runs.value.find(run => isInFlight(run.status)));
const options = computed(() => {
  const items = [...runs.value];
  if (detail.value && !items.some(r => r.id === detail.value!.id)) items.unshift(detail.value);
  return items.map(r => ({ value: r.id, label: `#${r.id} · ${valueRunMode(r)} · ${clockText(r.started_at || r.created_at)} · ${runStatusText(r.status)}` }));
});
const branchStatus = { running: '研究中', completed: '已完成', failed: '分支失败' };
let request = 0;
let timer: number | undefined;

async function readPlan(seq: number) {
  const result = await valueResearch.plan();
  if (seq !== request) return;
  plan.value = result.ok ? result.data : undefined;
  planError.value = result.ok ? '' : `计划读取失败：${result.message}`;
  return plan.value;
}

async function read(id: string, seq: number) {
  const result = await valueResearch.read(id);
  if (seq !== request) return;
  loading.value = false;
  if (!result.ok) {
    error.value = `读取 #${id} 失败：${result.message}`;
    return;
  }
  const wasLive = live.value;
  detail.value = result.data;
  const run = runs.value.find(r => r.id === id);
  if (run) Object.assign(run, {status:result.data.status, formal:result.data.formal, trigger_kind:result.data.trigger_kind});
  if (live.value) timer = window.setTimeout(() => read(id, seq), 5000);
  else if (wasLive) await readPlan(seq);
}

async function refresh() {
  const seq = ++request;
  window.clearTimeout(timer);
  loading.value = true;
  selected.value = preset.value = error.value = listError.value = '';
  feedback.value.ref = '';
  sources.value = [];
  detail.value = undefined;
  plan.value = undefined;
  planError.value = '';
  const [history, instance, current, currentPlan] = await Promise.all([
    valueResearch.list(), apiClient.get<InstanceInfo>('/api/workbench/instance'),
    tracking.value ? valueResearch.sources() : undefined, readPlan(seq),
  ]);
  if (seq !== request) return;
  canWrite.value = instance.ok && instance.data.can_write && !!instance.data.write_capabilities?.includes('plan');
  runs.value = history.ok ? history.data : [];
  if (!history.ok) listError.value = `历史读取失败：${history.message}`;
  if (current) {
    loading.value = false;
    if (!current.ok) error.value = `持续关注读取失败：${current.message}`;
    else {
      sources.value = current.data.sources ?? [];
      formal.value = !!currentPlan?.independent || sources.value.some(s => s.active && s.formal);
    }
    return;
  }
  const id = route.query.run_id === undefined ? runs.value[0]?.id : String(route.query.run_id);
  if (id !== undefined) await read(id, seq);
  else loading.value = false;
}
function choose(id: string) {
  if (id === route.query.run_id) return refresh();
  return router.push({ name: 'value', query: { run_id: id } });
}
async function start(planned: boolean) {
  if (starting.value || loading.value || !canWrite.value || active.value || live.value) return;
  if (planned && !plan.value?.can_run) return;
  starting.value = planned ? 'planned' : 'all';
  const seq = request;
  const result = await valueResearch.start(planned);
  starting.value = '';
  if (seq !== request) return;
  if (!result.ok) error.value = `试跑提交失败：${result.message}`;
  else await choose(String(result.data.run_id));
}
async function adopt(s: ValueSource) {
  if (adopting.value || !canWrite.value || !canAdopt(s)) return;
  const seq = request;
  adopting.value = s.source_ref;
  const result = await valueResearch.adopt(s);
  const current = result.ok ? await valueResearch.sources() : undefined;
  adopting.value = '';
  if (seq !== request) return;
  feedback.value = { ref: s.source_ref, failed: !result.ok, message: result.ok ? '已采纳' : result.message };
  if (current?.ok) sources.value = current.data.sources ?? [];
  else if (current) {
    canWrite.value = false;
    error.value = `已采纳，刷新失败：${current.message}`;
  }
}
watch([tracking, () => route.query.run_id], refresh, { immediate: true });
onBeforeUnmount(() => { request++; window.clearTimeout(timer); });
</script>

<template>
  <div class="value-page">
    <header class="card">
      <div class="card-head">
        <h1 class="page-title">价值研究</h1>
        <div class="tabs">
          <RouterLink class="tab" :class="{active:tracking}" to="/value">持续关注</RouterLink>
          <RouterLink class="tab" :class="{active:!tracking}" to="/value?view=run">单次研究</RouterLink>
        </div>
        <div class="head-actions">
          <button class="btn small" :disabled="loading || !!starting || !!adopting" @click="refresh">刷新记录</button>
          <button v-if="active && !live" class="btn small" @click="choose(active.id)">查看在途 #{{ active.id }}</button>
          <template v-else>
            <button v-if="plan?.can_run" class="btn small primary" :disabled="loading || !!starting || !canWrite || live" @click="start(true)">{{ starting === 'planned' ? '提交中…' : '按今日计划试跑' }}</button>
            <button class="btn small" :class="{primary:!plan?.can_run}" :disabled="loading || !!starting || !canWrite || live" @click="start(false)">
              {{ starting === 'all' ? '提交中…' : live ? '运行中' : '全部绑定流派试跑' }}
            </button>
          </template>
        </div>
      </div>
      <p v-if="plan" class="hs-body-text plan" role="status">
        <span>今日{{ plan.independent ? '正式' : '试跑' }}计划 {{ plan.time }} · {{ planStates[plan.state] }} {{ presetNames(plan.presets) }}</span>
        <span>下一次计划 {{ plan.next_day ? `${plan.next_day} ${plan.time}` : '待确认' }} {{ presetNames(plan.next_presets) }}</span>
        <span v-if="plan.independent" class="pill" :class="plan.enabled ? 'ok' : 'warn'">独立定时任务{{ plan.enabled ? '已启用' : '已停用' }}</span>
        <span v-else>仅手动试跑 · 自动调度未启用</span>
      </p>
      <div v-if="plan?.independent" class="plan hs-body-text">
        <span v-for="member in plan.members" :key="member.preset">{{ labels[member.preset] ?? member.preset }} · {{ member.weekdays || '星期待核' }} · {{ member.enabled ? '已绑定' : '未绑定' }}</span>
        <span v-if="!plan.members?.length">暂无流派资料</span>
        <RouterLink class="btn small" :to="{ path:'/tasks', query:{code:VALUE_RESEARCH,config:'1'} }">管理流派与排程</RouterLink>
      </div>
      <p v-if="plan?.note && (!plan.next_day || plan.state === 'unknown' || plan.state === 'idle')" class="hs-note">{{ plan.note }}</p>
      <p class="hs-note"><template v-if="plan?.independent">定时任务启用后按到期流派执行，正式来源符合条件时可手动采纳。手动试跑不替代正式记录。</template>试跑只读，不入关注池。14:00 可按需查看，发现机会不代表当前可以买入。</p>
      <p v-if="tracking" class="hs-note">仅核本地已收录资料，未提示不代表无事件。仅展示跟踪来源，旧版和已停止跟踪的记录可在单次研究按原号回看。</p>
      <p v-if="!loading && !canWrite" class="hs-note">当前只读或未取得运行权限，可刷新记录重试。</p>
      <div v-if="!tracking && options.length" class="head-actions history">
        <UiSelect aria-label="按运行号回看" :disabled="!!starting" :model-value="detail?.id ?? ''" :options="options" @change="choose" />
        <span v-if="detail" class="hs-body-text">研究开始 {{ clockText(detail.started_at) }} · 结束 {{ clockText(detail.finished_at) }}</span>
      </div>
    </header>
    <p v-if="error || listError || planError" class="card hs-danger" role="alert">{{ [planError, listError, error].filter(Boolean).join('；') }} <button class="btn small" @click="refresh">重新读取</button></p>
    <div v-if="loading" class="hs-skeleton" role="status" aria-label="正在读取价值研究记录"></div>
    <p v-else-if="!tracking && !detail && !error && !listError" class="empty-box">暂无价值研究记录。手动试跑后，可按运行号回看各派判断。</p>
    <template v-else>
      <section v-if="detail" class="card">
        <div class="card-head" role="status">
          <h2>研究 #{{ detail.id }}<template v-if="branches.length"> · {{ branches.length }} 个分支</template></h2>
          <span class="pill" :class="{warn:trial}">{{ valueRunMode(detail) }}{{ trial ? ' · 只读' : '' }}</span>
          <span class="pill" :class="runStatusTone(detail.status)">{{ detail.status === 'partial' ? '部分完成' : runStatusText(detail.status) }}</span>
          <span v-if="live && !error" class="hs-body-text">正在研究，结果自动刷新。</span>
          <span v-else-if="detail.status === 'partial'">{{ branches.length && branches.every(b => b.status === 'completed') ? '各分支已提交，部分公司缺少关键证据。' : '仅展示已完成分支的结果。' }}</span>
          <button v-if="['failed', 'partial'].includes(detail.status)" class="btn small" @click="refresh">重新读取</button>
        </div>
        <p v-for="gap in detail.data_gaps" :key="gap" class="hs-body-text">{{ gap }}</p>
        <p v-if="!branches.length && !live" class="hs-note">未记录分支结论，不能据此判断暂无机会。</p>
        <details v-if="branches.length" class="overview" :open="live || detail.status === 'failed'">
        <summary>研究进度与覆盖</summary>
        <div class="branches">
          <article v-for="b in branches" :key="b.preset">
            <div class="card-head"><h2>{{ labels[b.preset] ?? b.preset }}</h2><span class="pill" :class="{bad:b.status==='failed',ok:b.status==='completed',warn:b.status==='running' && live}">{{ b.status === 'running' && !live ? '未完成' : branchStatus[b.status] }}</span></div>
            <p class="hs-body-text">资料截至 {{ clockText(b.cutoff_at) }}</p>
            <p class="hs-body-text">行情截至 {{ b.quote_at ? clockText(b.quote_at) : '未记录' }} · {{ b.quote_count ?? '—' }} 家有报价</p>
            <p class="hs-body-text">目录 {{ b.coverage?.catalog_count ?? '—' }} · 展示 {{ b.coverage?.displayed_count ?? '—' }} · 已查 {{ b.checked_count ?? '—' }} · 核验 {{ b.verified_count ?? '—' }}</p>
            <div v-if="b.status === 'completed' && b.counts" class="counts">
              <span v-for="(label, key) in judgments" :key="key" class="pill" :class="tones[key]">{{ label }} {{ b.counts[key] ?? '—' }}</span>
            </div>
            <p v-if="b.issue" class="hs-danger">{{ b.issue }}</p>
          </article>
        </div>
        </details>
      </section>
      <section v-if="tracking || branches.length" class="card">
        <div class="card-head">
          <div v-if="tracking" class="tabs" role="group" aria-label="研究来源">
            <button v-for="mode in [true,false]" :key="String(mode)" class="tab" :class="{active:formal===mode}" :aria-pressed="formal===mode" @click="formal=mode; selected=preset=''">{{ mode ? '正式' : '试跑 · 只读' }}</button>
          </div>
          <h2 v-else>值得关注</h2>
          <div class="tabs" role="group" aria-label="流派筛选">
            <button v-for="tab in tabs" :key="tab.key" type="button" class="tab" :class="{active:preset===tab.key}" :aria-pressed="preset===tab.key" @click="preset=tab.key; selected=''">{{ tab.label }} <strong>{{ tab.count }}</strong></button>
          </div>
        </div>
        <p v-if="tracking && !rows.length && !error" class="hs-note">当前筛选下暂无持续跟踪的{{ formal ? '正式' : '试跑' }}来源。</p>
        <p v-else-if="!tracking && !rows.length" class="hs-note">{{ live ? '等待研究结果。' : '本轮暂无可展示的关注线索，可展开研究进度查看核验范围与缺项。' }}</p>
        <table v-if="rows.length" class="hs-table">
          <thead><tr><th scope="col">标的</th><th scope="col">流派、判断与关注逻辑</th></tr></thead>
          <tbody><tr v-for="row in rows" :key="row.code" :aria-selected="selected===row.code" @click="selected=row.code">
            <td><button type="button" class="row-hit" :aria-expanded="selected===row.code"><span class="hs-name">{{ row.name || '名称待核' }}</span> <span class="hs-code">{{ row.code }}</span></button></td>
            <td><div v-for="s in row.sources" :key="'source_ref' in s ? s.source_ref : s.preset" class="source">
              <span class="cell-secondary">{{ labels[s.preset] ?? s.preset }}<br><template v-if="'source_ref' in s">研究 {{ s.day }} · #{{ s.run_id }}</template><template v-else>{{ s.quote_at ? `行情 ${clockText(s.quote_at).slice(-8)}` : '行情未记录' }}</template></span>
              <span v-if="'source_ref' in s && s.review_required" class="pill warn">需复核</span>
              <span v-else class="pill" :class="tones[s.status]">{{ judgments[s.status] }}</span>
              <span class="reason">{{ s.watch_reason || s.hypothesis || s.reason }}</span>
            </div></td>
          </tr></tbody>
        </table>
      </section>
      <SideDrawer v-if="stock" :title="stock.name || '名称待核'" :subtitle="stock.code" @close="selected=''">
        <template #meta>价值研究 · {{ tracking ? (formal ? '正式' : '试跑 · 只读') : detail && `${valueRunMode(detail)} #${detail.id} · 只读` }}
          <RouterLink class="btn small" :to="{path:'/entry',query:{code:stock.code}}">买点检查</RouterLink>
        </template>
        <div class="hs-tiers">
          <section v-for="s in stock.sources" :key="'source_ref' in s ? s.source_ref : s.preset" class="hs-tier">
            <h3 class="hs-tier-title">{{ labels[s.preset] ?? s.preset }} <span v-if="'source_ref' in s && s.review_required" class="pill warn">需复核</span><span v-else class="pill" :class="tones[s.status]">{{ judgments[s.status] }}</span></h3>
            <p v-if="'source_ref' in s && s.review_required" class="hs-body-text">{{ s.review_reasons?.join('；') || '请复核新资料' }}。原判断（{{ s.day }}）：{{ judgments[s.status] }}，复核前不可采纳。</p>
            <p v-if="'source_ref' in s && s.review_gap" class="hs-body-text"><span class="pill warn">复核事件未核实</span> {{ s.review_gap }}</p>
            <p v-if="s.watch_reason" class="hs-lead">{{ s.watch_reason }}</p>
            <p v-if="s.profit_comparison" class="hs-lead">{{ s.profit_comparison }}</p>
            <p class="hs-body-text">{{ s.reason || '理由未记录' }}</p>
            <dl class="hs-facts">
              <dt>分支完成</dt><dd>{{ clockText(s.finished_at) }}</dd>
              <dt>个股行情截至</dt><dd>{{ s.quote_at ? clockText(s.quote_at) : '未记录' }}</dd>
              <dt>假设</dt><dd>{{ s.hypothesis || '未记录' }}</dd>
              <dt>反证</dt><dd>{{ s.counterexample || '未记录' }}</dd>
              <dt>缺口</dt><dd>{{ s.gap || '未记录' }}</dd>
              <template v-if="!('source_ref' in s)"><dt>证据引用</dt><dd>{{ s.evidence_refs?.join('、') || '未记录' }}</dd></template>
              <dt>下一验证节点</dt><dd>{{ s.next_check || '未记录' }}</dd>
              <template v-if="s.review_on"><dt>预定验证日</dt><dd>{{ s.review_on }}</dd></template>
            </dl>
            <template v-if="'source_ref' in s">
              <div class="head-actions history">
                <button class="btn small" @click="choose(s.run_id)">{{ s.day }} · 回看 #{{ s.run_id }}</button>
                <span v-if="s.pooled" class="pill ok">已采纳</span>
                <UiConfirmAction v-else-if="canAdopt(s)" label="加入关注池" :disabled="!canWrite || !!adopting"
                  :title="`将${s.name}（${s.code}）加入关注池？`" :description="`${s.preset} · #${s.run_id}，今日剩余 ${s.remaining} 个新增名额。`" @confirm="adopt(s)" />
                <span v-else-if="s.formal && !s.review_required" class="hs-note">{{ s.unavailable_reason || '暂不可采纳' }}</span>
              </div>
              <p v-if="feedback.ref===s.source_ref && !s.pooled" :class="{'hs-danger':feedback.failed}" role="status">{{ feedback.message }}</p>
              <details v-if="s.history.length>1" class="overview">
                <summary>此前判断 · {{ s.history.length-1 }} 次</summary>
                <article v-for="h in s.history.slice(1)" :key="h.run_id">
                  <button class="btn small" @click="choose(h.run_id)">{{ h.day }} · #{{ h.run_id }}</button> {{ judgments[h.status] }}
                  <span v-if="h.role==='compare' || h.role==='exclude'"> · {{ h.role==='compare' ? '仅对照' : '排除' }}</span>
                  <p>{{ h.watch_reason || h.reason }}</p>
                  <p v-if="h.watch_reason && h.reason!==h.watch_reason">{{ h.reason }}</p>
                  <p>假设：{{ h.hypothesis || '未记录' }}</p><p>反证：{{ h.counterexample || '未记录' }}</p>
                  <p>下一验证节点：{{ h.next_check || '未记录' }}</p>
                </article>
              </details>
            </template>
          </section>
        </div>
      </SideDrawer>
    </template>
  </div>
</template>

<style scoped>
.value-page, .hs-tiers { font-variant-numeric:tabular-nums; overflow-wrap:anywhere }
.history, .hs-facts { margin-top:12px }
.hs-skeleton { height:120px }
.plan { display:flex; flex-wrap:wrap; gap:4px 16px }
.branches { display:grid; grid-template-columns:repeat(auto-fit,minmax(260px,1fr)); gap:12px }
article { background:var(--hs-bg-inset); padding:12px; border-radius:8px }
.counts { display:flex; flex-wrap:wrap; gap:5px; margin:8px 0 }
summary { cursor:pointer; color:var(--hs-accent-text) }
.overview summary { margin:8px 0 }
.tabs { flex-wrap:wrap }
.tab { min-height:36px }
.tab.active { color:var(--hs-accent-text); font-weight:700 }
.tab strong { margin-left:4px }
.source { display:grid; grid-template-columns:11em 6em minmax(0,1fr); align-items:baseline; justify-items:start; padding:6px 0 }
.row-hit { min-height:44px }
.reason { display:-webkit-box; -webkit-line-clamp:2; -webkit-box-orient:vertical; overflow:hidden; white-space:normal }
.hs-code { display:block }
@media(min-width:768px) {
  .hs-table th:first-child { width:9rem }
  .hs-code { white-space:nowrap }
}
@media(max-width:1000px) {
  .branches { grid-template-columns:1fr }
  .source { grid-template-columns:auto 1fr; gap:4px 8px }
  .source span:last-child { grid-column:1/-1 }
}
@media(max-width:767px) {
  .plan { display:grid }
  .tabs { width:100%; display:grid; grid-template-columns:1fr 1fr }
  .tab { min-height:44px; padding:4px }
  thead { display:none }
  table, tbody, tr, td { display:block }
  .hs-table td { height:auto; border:none }
  tr + tr { border-top:1px solid var(--hs-border-subtle) }
  .hs-code { display:inline }
}
</style>
