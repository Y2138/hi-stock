<script setup lang="ts">
import UiConfirmAction from "../components/forms/UiConfirmAction.vue";
import { namedText, resolveNames } from "../utils/instrument-names";
import UiInput from "../components/forms/UiInput.vue";
import { today } from "@internationalized/date";
import UiSelect from "../components/forms/UiSelect.vue";
import SideDrawer from "../components/SideDrawer.vue";
import ManualResearchPanel from "../components/ManualResearchPanel.vue";
// 07 · 关注池：§4.7 数据表格一行一标的，点行开 §4.8 抽屉按 结论/计划/证据 三层看入池依据；
// 抽屉内就地单来源复核、标失效、交回原 Agent，并可手动移除整个标的（全部未失效来源标失效，历史保留）。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";
import { openMarketDrawer } from "../utils/market-drawer";
import { openTaskRunDrawer } from "../utils/task-run-drawer";
import { buildRows, day, preparation, removeDescription, removeNotice, sourceSort, type EvidenceDetail, type PoolItem, type Source } from "../components/pool/pool-table";
import { quoteTime } from '../api/manual-research';

interface PoolPage { items: PoolItem[]; total: number; page: number; page_size: number; preparation_unavailable?: boolean }
interface AgentOption { id: string; name: string; is_main?: boolean; preset_key?: string | null }
interface ReviewDecision {
  entry_id: string; instrument_code: string; reviewer: string; reviewer_agent_id: string | null;
  reviewer_version_no: number | null; state: string; verdict: string | null;
  reason: string | null; evidence: string[]; error: string | null;
}
interface ReviewRun { run_id: string; date: string; decisions: ReviewDecision[]; summary: Record<string, number> }

interface EntryReviewDecision {
  reviewer: string; reviewer_version_no: number | null; reviewer_version_id: string | null;
  review_baseline_version_id: string | null; review_baseline_version_no: number | null;
  state: string; verdict: string | null; reason: string | null; evidence: string[];
  error: string | null; takeover: boolean;
}
interface EntryReviewView {
  run_id: string; date: string; status: string;
  entry_id: string; instrument_code: string; instrument_name: string | null;
  entry_status: string; entry_version_id: string; entry_updated_at: string;
  invalidation: string; evidence: string; reviewer: string | null; reviewer_agent_id: string | null;
  /** 复核时刻保存的原条件与取证：历史回读不拼当前来源。 */
  entry_invalidation: string | null; entry_evidence: string | null;
  facts_dates: string[]; captured_at: string | null;
  decision: EntryReviewDecision | null;
  confirmation: { at: string; run_id: string; invalidated_by_ref: string; reason: string } | null;
  action: string;
}
const STATUS_LABEL: Record<string, string> = {
  active: "关注中", review_required: "待复核", invalidated: "已失效（该来源）",
};
const STATUS_PILL: Record<string, string> = { active: "ok", review_required: "warn", invalidated: "bad" };
const instance = ref<InstanceInfo | null>(null);
const items = ref<PoolItem[]>([]);
const agents = ref<AgentOption[]>([]);
const review = ref<ReviewRun | null>(null);
const status = ref("active");
const query = ref(''), group = ref(''), detailCode = ref(''), sourceId = ref('');
const listHeading = ref<HTMLElement|null>(null);
const busy = ref(false), loading = ref(true), loadError = ref('');
const entryReview = ref<EntryReviewView | null>(null);
const reviewBusy = ref(false), reviewError = ref<string | null>(null), reviewNotice = ref<string | null>(null);
const reviewConflict = ref(false), suggestionOpen = ref(true), suggestionBusy = ref(false);
const error = ref<string|null>(null), notice = ref<string|null>(null);
const canWrite = computed(() => instance.value?.can_write && instance.value.write_capabilities?.includes('plan'));
const agentName = (id:string) => agents.value.find(a=>a.id===id)?.name || `Agent #${id}`;
const isOld = (s:Source) => !!day(s) && day(s)<today('Asia/Shanghai').toString();
const matches=(s:Source)=>!status.value || s.status===status.value;
const groups=computed(()=>{
  // 首项「全部流派」是默认视图：首屏看全当前状态下的标的，行内标出各自的流派，再按需收窄
  const all={value:'',label:'全部流派',count:items.value.filter(i=>i.sources.some(matches)).length};
  const ids=new Set(agents.value.filter(a=>a.preset_key && !a.is_main).map(a=>a.id));
  for(const i of items.value)for(const s of i.sources)ids.add(s.agent_id);
  return [all, ...[...ids].sort((a,b)=>a.localeCompare(b,'en',{numeric:true})).map(id=>({value:id,label:agentName(id),count:items.value.filter(i=>i.sources.some(s=>s.agent_id===id && matches(s))).length}))];
});
const term=computed(()=>query.value.trim().toLowerCase());
const now=ref(new Date()), partial=ref(false);
const rows=computed(()=>buildRows(items.value,status.value,group.value,query.value,now.value));
const item=computed(()=>items.value.find(i=>i.instrument_code===detailCode.value));
const sources=computed(()=>[...(item.value?.sources||[])].sort(sourceSort));
const source=computed(()=>sources.value.find(s=>s.id===sourceId.value));
const state=computed(()=>source.value && preparation(source.value,now.value));
const plan=computed(()=>source.value?.preparation);
const sourceOptions=computed(()=>sources.value.map(s=>({value:s.id,label:`${agentName(s.agent_id)} · ${s.entry_date} · v${s.agent_version_no??s.agent_version_id} · ${STATUS_LABEL[s.status]||s.status}`})));
const drawerTitle=computed(()=>item.value?.instrument_name||'名称待核');
const removableCount=computed(()=>item.value?item.value.sources.filter(s=>s.status!=='invalidated').length:0);
function groupSelect(id:string){group.value=id;sessionStorage.setItem('pool.producer',id);query.value='';}
function inspect(i:PoolItem,s:Source){detailCode.value=i.instrument_code;sourceId.value=s.id;}
function back(){
  resetEntryReview();removeError.value=null;
  const code=detailCode.value;detailCode.value='';sourceId.value='';
  // 抽屉是覆盖层，列表滚动不动；关掉后按 data-code 把焦点还给触发行的按钮，不滚动。
  void nextTick(()=>{
    const hit=code?document.querySelector<HTMLElement>(`.pool-table .row-hit[data-code="${CSS.escape(code)}"]`):null;
    (hit&&hit.isConnected?hit:listHeading.value)?.focus({preventScroll:true});
  });
}
let sequence=0;
async function load(){
  const seq=++sequence;loading.value=true;loadError.value='';
  try {
    const [catalog,inst,first]=await Promise.all([apiClient.get<AgentOption[]>('/api/agents'),apiClient.get<InstanceInfo>('/api/workbench/instance'),apiClient.get<PoolPage>('/api/workbench/pool?page=1&page_size=100')]);
    if(seq!==sequence)return;
    if(!catalog.ok)throw Error(catalog.message);if(!first.ok)throw Error(first.message);
    const batch=[...first.data.items];
    let unavailable=!!first.data.preparation_unavailable;
    for(let n=2;n<=Math.ceil(first.data.total/first.data.page_size);n++){
      const r=await apiClient.get<PoolPage>(`/api/workbench/pool?page=${n}&page_size=${first.data.page_size}`);
      if(seq!==sequence)return;if(!r.ok)throw Error(r.message);batch.push(...r.data.items);
      unavailable ||= !!r.data.preparation_unavailable;
    }
    if(new Set(batch.map(i=>i.instrument_code)).size!==first.data.total || batch.length!==first.data.total)throw Error('读取期间关注池发生变化，请重新读取。');
    instance.value=inst.ok?inst.data:null;agents.value=catalog.data;items.value=batch;
    partial.value=unavailable;now.value=new Date();
    const saved=group.value || sessionStorage.getItem('pool.producer');
    group.value=(groups.value.find(g=>g.value===saved)||groups.value.find(g=>g.count)||groups.value[0])?.value||'';
  }catch(e){if(seq===sequence)loadError.value=e instanceof Error?e.message:'无法读取关注池';}finally{if(seq===sequence)loading.value=false;}
}
watch(source, s=>{if(s)void resolveNames(s.evidence_detail)}, {immediate:true});
function refList(s:Source):string[]{const raw=s.evidence_detail?.evidence_refs?.length?s.evidence_detail.evidence_refs:s.evidence;return Array.isArray(raw)?raw:raw?[raw]:[];}
function refs(s:Source){return refList(s).join(' · ')||'当次未记录';}
const refCount=computed(()=>source.value?refList(source.value).length:0);
function quote(i:PoolItem){openMarketDrawer({code:i.instrument_code,name:i.instrument_name||'名称待核',kind:'stock'});}
async function runReview(): Promise<void> {
  busy.value = true; error.value = null; notice.value = null;
  const today = new Date().toISOString().slice(0, 10);
  const result = await apiClient.post<ReviewRun>("/api/workbench/pool/review", { date: today });
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  review.value = result.data;
  const summary = result.data.summary;
  notice.value = `复核 ${result.data.date}：成功 ${summary.success ?? 0}、待复核 ${summary.pending ?? 0}、失败 ${summary.failed ?? 0}`;
  await load();
}

async function retryFailed(): Promise<void> {
  if (!review.value) return;
  busy.value = true; error.value = null; notice.value = null;
  const result = await apiClient.post<ReviewRun>("/api/workbench/pool/review/retry", {
    run_id: review.value.run_id, date: review.value.date,
  });
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  notice.value = `只重试失败来源：重试 ${result.data.summary.retried ?? 0} 条`;
  await load();
}

async function handover(source: Source): Promise<void> {
  // 就地动作的回执写在抽屉里（reviewNotice），页面级提示会被抽屉遮住。
  reviewError.value = null; reviewNotice.value = null;
  const result = await apiClient.post<{ review_owner: string }>(`/api/workbench/pool/entries/${source.id}/handover`, {
    expected_updated_at: source.updated_at,
  });
  if (!result.ok) { reviewError.value = `${result.message}（${result.code}）`; return; }
  reviewNotice.value = `已交回 #${source.agent_id} 复核（原产出版本不变）`;
  await load();
}

async function invalidate(source: Source): Promise<void> {
  reviewError.value = null; reviewNotice.value = null;
  const result = await apiClient.post<{ status: string }>(`/api/workbench/pool/entries/${source.id}/invalidate`, {
    reason: "该来源被后续证据否定", expected_updated_at: source.updated_at,
  });
  if (!result.ok) { reviewError.value = `${result.message}（${result.code}）`; return; }
  reviewNotice.value = `该来源已标失效，同标的其它来源仍保留`;
  await load();
}

const removeBusy = ref(false), removeError = ref<string | null>(null);
const drawer = ref<InstanceType<typeof SideDrawer> | null>(null);
/** 手动移除整个标的：全部未失效来源标失效（原因固定），历史保留，之后板块分析再选中可重新入池。 */
async function removeInstrument(): Promise<void> {
  const target = item.value;
  if (!target || !canWrite.value || removeBusy.value) return;
  const name = drawerTitle.value;
  removeBusy.value = true; removeError.value = null;
  const r = await apiClient.post<{ instrument_code: string; entries: Source[] }>(`/api/workbench/pool/instruments/${target.instrument_code}/remove`, {});
  removeBusy.value = false;
  if (!r.ok) { removeError.value = `${r.message}（${r.code}）`; return; }
  await load();
  // 移除成功后的关闭与点关闭按钮走同一段离场动画，结束后由 back 收尾
  if (drawer.value) drawer.value.close(); else back();
  error.value = null;
  notice.value = removeNotice(name, r.data.entries.length);
}

const statusCounts = computed(() => {
  const counts = { active: 0, review_required: 0, invalidated: 0, all: items.value.length };
  for (const item of items.value) {
    if (item.sources.some((s) => s.status === "active")) counts.active += 1;
    if (item.sources.some((s) => s.status === "review_required")) counts.review_required += 1;
    if (item.sources.some((s) => s.status === "invalidated")) counts.invalidated += 1;
  }
  return counts;
});
const statusOptions = computed(() => [
  { value: "active", label: `关注中 (${statusCounts.value.active})` },
  { value: "review_required", label: `待复核 (${statusCounts.value.review_required})` },
  { value: "invalidated", label: `已失效 (${statusCounts.value.invalidated})` },
  { value: "", label: `全部状态 (${statusCounts.value.all})` },
]);
const STATUS_FILTER_LABEL: Record<string, string> = {
  active: "关注中",
  review_required: "待复核",
  invalidated: "已失效",
  "": "全部状态",
};
const activeStatusCount = computed(() => {
  if (!status.value) return statusCounts.value.all;
  return statusCounts.value[status.value as "active" | "review_required" | "invalidated"] ?? 0;
});

const missingLabels: Record<string,string> = {reason:'入池理由', indicators:'关键指标', entry:'介入计划', evidence_refs:'来源引用'};
function metricText(m: EvidenceDetail['key_metrics'][number]) {
  const value = Number(m.value);
  return m.unit === '元' && Number.isFinite(value) && Math.abs(value) >= 100000000 ? `${(value/100000000).toFixed(2)} 亿元` : `${m.value} ${m.unit || ''}`;
}
const REVIEW_ACTION_LABEL: Record<string, string> = {
  pending_confirmation: "建议失效 · 待确认", confirmed: "已确认失效", stale: "建议已陈旧",
  invalidated_elsewhere: "已由另一次复核失效",
  no_action: "无待确认动作", in_flight: "复核中", failed: "复核未完成",
};
// 两个计数分开：「抽屉代次」只在切来源/关闭/卸载时变，迟到回包据此丢弃；
// 「请求序号」只让同一抽屉内更晚的读取覆盖更早的读取。混用会把正常回包误判成过期。
let entryReviewDrawer = 0;
let entryReviewReq = 0;
let entryPollTimer: number | null = null;
/** 正在跟踪的那一次运行（entry + 原号）：暂停后按它继续，不转读“最新一次”。 */
let entryFollow: { entryId: string; runId: string } | null = null;
const entryReviewLoadError = ref<string|null>(null);
const entryPollPaused = ref('');
function stopEntryPoll(){if(entryPollTimer!==null){clearTimeout(entryPollTimer);entryPollTimer=null;}}
function resetEntryReview(){
  entryReviewDrawer += 1;entryReviewReq += 1;stopEntryPoll();
  entryFollow=null;entryPollPaused.value='';
  entryReview.value=null;entryReviewLoadError.value=null;
  reviewError.value=null;reviewNotice.value=null;reviewConflict.value=false;suggestionOpen.value=true;
}
async function loadEntryReview(runId?:string):Promise<boolean>{
  const id=source.value?.id;
  if(!id){entryReview.value=null;return false;}
  const drawer=entryReviewDrawer;
  const seq=++entryReviewReq;
  const query=runId?`?run_id=${encodeURIComponent(runId)}`:'';
  const r=await apiClient.get<EntryReviewView>(`/api/workbench/pool/entries/${id}/reviews${query}`);
  if(drawer!==entryReviewDrawer||id!==sourceId.value)return false;
  if(seq!==entryReviewReq)return false;
  if(!r.ok){
    // 读取失败不等于「没有建议」：保留上一次内容并明说读取失败。
    entryReviewLoadError.value=`${r.message}（${r.code}）`;
    return false;
  }
  entryReviewLoadError.value=null;
  entryReview.value=r.data;
  return true;
}
/** 只按受理的原号在途轮询，直到终态；切来源/关闭/卸载/读取失败即停。 */
function keepPollingEntryReview(attempt=0){
  const view=entryReview.value;
  if(!view||view.action!=="in_flight"||!view.run_id||entryPollTimer!==null)return;
  const drawer=entryReviewDrawer,entryId=view.entry_id,runId=view.run_id;
  entryFollow={entryId,runId};
  entryPollPaused.value='';
  if(attempt>=75){
    // 到上限明确暂停，而不是静默停在“复核中”；之后按这一条运行继续跟踪。
    entryPollPaused.value=`已暂停跟踪（运行 #${runId}）：等待已超过 3 分钟，可继续跟踪这一次运行。`;
    return;
  }
  entryPollTimer=window.setTimeout(async()=>{
    entryPollTimer=null;
    if(drawer!==entryReviewDrawer||sourceId.value!==entryId)return;
    const ok=await loadEntryReview(runId);
    if(drawer!==entryReviewDrawer||sourceId.value!==entryId)return;
    if(!ok){
      entryPollPaused.value=`已暂停跟踪（运行 #${runId}）：读取失败，可继续跟踪这一次运行。`;
      return;
    }
    if(entryReview.value?.action==="in_flight"){keepPollingEntryReview(attempt+1);return;}
    reviewNotice.value="复核已结束：请查看本次结果，确认前不改任何来源状态。";
  },2400);
}
/** 继续跟踪同一条运行（不改读“最新一次”）。 */
async function resumeEntryFollow(){
  const follow=entryFollow;
  if(!follow||follow.entryId!==sourceId.value)return;
  entryPollPaused.value='';
  const ok=await loadEntryReview(follow.runId);
  if(follow.entryId!==sourceId.value)return;
  if(!ok){
    entryPollPaused.value=`已暂停跟踪（运行 #${follow.runId}）：读取失败，可继续跟踪这一次运行。`;
    return;
  }
  if(entryReview.value?.action==="in_flight"){keepPollingEntryReview();return;}
  reviewNotice.value="复核已结束：请查看本次结果，确认前不改任何来源状态。";
}
/** 读取失败后的重试：仍按当前这一条运行读，不落到“最新一次”。 */
async function retryEntryReview(){
  const runId=entryReview.value?.run_id||entryFollow?.runId||'';
  const ok=await loadEntryReview(runId||undefined);
  if(ok)keepPollingEntryReview();
}
watch(sourceId, ()=>{resetEntryReview();void loadEntryReview().then(ok=>{if(ok)keepPollingEntryReview();});});
async function reviewEntry(){
  if(!source.value||!canWrite.value)return;
  const entryId=source.value.id,expectedUpdatedAt=source.value.updated_at,drawer=entryReviewDrawer;
  stopEntryPoll();
  reviewBusy.value=true;reviewError.value=null;reviewNotice.value=null;reviewConflict.value=false;
  const r=await apiClient.post<{run_id:string;state:string;reused:boolean;in_flight:boolean}>(
    `/api/workbench/pool/entries/${entryId}/review`,{expected_updated_at:expectedUpdatedAt});
  reviewBusy.value=false;
  if(drawer!==entryReviewDrawer||entryId!==sourceId.value)return;
  if(!r.ok){reviewError.value=`${r.message}（${r.code}）`;return;}
  suggestionOpen.value=true;
  // 在途与完成都按受理的原号回读，不读“最新一条”以免串到别的运行。
  const ok=await loadEntryReview(r.data.run_id);
  if(drawer!==entryReviewDrawer||entryId!==sourceId.value)return;
  if(!ok)return;
  reviewNotice.value = r.data.in_flight ? "该来源已有复核在进行，已按原运行号跟踪，未重复调用模型。"
    : r.data.reused ? "同日已有可复用的复核结果，直接回读，未重复调用模型。"
    : r.data.state==="pending" ? "本次记为待复核：缺少指定日或上一开市日行情，未调用模型。"
    : r.data.state==="failed" ? "复核失败，可稍后重试；来源状态未改变。"
    : "复核完成：建议仅供查看，确认前不改来源状态。";
  if(entryReview.value?.action==="in_flight")keepPollingEntryReview();
}
async function confirmEntryInvalidation(){
  if(!source.value||!entryReview.value||!canWrite.value)return;
  const entryId=source.value.id,runId=entryReview.value.run_id,expectedUpdatedAt=source.value.updated_at;
  const drawer=entryReviewDrawer;
  const superseded=()=>drawer!==entryReviewDrawer||entryId!==sourceId.value||entryReview.value?.run_id!==runId;
  suggestionBusy.value=true;reviewError.value=null;reviewNotice.value=null;reviewConflict.value=false;
  const r=await apiClient.post<{idempotent:boolean}>(
    `/api/workbench/pool/entries/${entryId}/reviews/${runId}/confirm-invalidation`,
    {expected_updated_at:expectedUpdatedAt});
  if(superseded()){suggestionBusy.value=false;return;}
  suggestionBusy.value=false;
  if(!r.ok){
    if(r.code==="REVISION_CONFLICT"){reviewConflict.value=true;reviewError.value="该来源已变化，旧建议不能确认；请刷新后重新核对。";}
    else if(r.code==="RUN_NOT_SETTLED"){reviewError.value="该建议尚未成功结算，不能确认；来源状态未改变。";}
    else reviewError.value=`${r.message}（${r.code}）`;
    return;
  }
  reviewNotice.value = r.data.idempotent ? "该建议已确认过，返回原回执。" : "已确认失效：只改了所选来源，同标的其它来源保持不变。";
  stopEntryPoll();
  await load();
  if(entryId===sourceId.value)await loadEntryReview(runId);
}
function cancelEntryReview(){suggestionOpen.value=false;reviewNotice.value="已取消，未修改任何来源状态。";reviewError.value=null;reviewConflict.value=false;}
async function reloadSource(){
  stopEntryPoll();
  await load();
  const ok=await loadEntryReview();
  reviewConflict.value=false;reviewError.value=null;
  if(ok)keepPollingEntryReview();
}
let clock:number;
onMounted(()=>{void load();clock=window.setInterval(()=>{now.value=new Date()},15000)});
onBeforeUnmount(()=>{window.clearInterval(clock);stopEntryPoll();entryReviewDrawer+=1;});
</script>

<template><div class="pool-page">
  <header class="card card-head"><h1 class="page-title">关注池</h1><span v-if="!loading&&!loadError" class="pill">全池 {{ items.length }} 个标的</span><div class="head-actions"><button class="btn small" :disabled="loading" @click="load">刷新列表</button><button class="btn small" :disabled="busy||!canWrite" @click="runReview">运行每日复核</button></div></header>
  <ManualResearchPanel kind="pool" subject="all" label="全池复核 · 全部有效来源" :disabled="!items.some(i => i.sources.some(s => s.status !== 'invalidated'))" />
  <p v-if="notice" role="status">{{ notice }}</p><p v-if="error" role="alert">{{ error }}</p><p v-if="review?.summary.failed"><button class="btn" :disabled="busy||!canWrite" @click="retryFailed">只重试失败来源</button></p>
  <p v-if="loading" role="status">正在读取完整关注池…</p><p v-else-if="loadError" class="card" role="alert">关注池读取失败：{{ loadError }} <button class="btn small" @click="load">重试读取</button></p>
  <section v-else class="card listing"><div class="card-head"><h2 ref="listHeading" tabindex="-1">交易准备</h2><div class="head-actions"><UiInput type="search" v-model="query" aria-label="跨流派搜索" placeholder="跨流派搜名称或代码"/><UiSelect v-model="status" aria-label="状态筛选" :options="statusOptions"/></div></div>
    <p v-if="partial" role="alert">部分计划或买点检查读取失败，仅供核对原始来源。<button class="btn small" @click="load">重试读取</button></p>
    <p v-else class="inline-hint">按买点检查时的价格排序，距区间 1% 内标为接近，越过不追上限除外。入区仍需核对触发条件。</p>
    <div v-if="!term && groups.length" class="desktop-groups form-actions" role="group" aria-label="原产出流派"><button v-for="g in groups" :key="g.value" type="button" class="btn small" :aria-pressed="group===g.value" :class="{primary:group===g.value}" @click="groupSelect(g.value)">{{ g.label }} · {{ g.count }}</button></div>
    <div v-if="!term && groups.length" class="mobile-group-wrap">
      <UiSelect aria-label="原产出流派" :model-value="group" :options="groups.map(g=>({value:g.value,label:`${g.label} · ${g.count}`}))" @update:model-value="groupSelect"/>
    </div>
    <p class="hs-table-caption">{{ term ? '跨流派搜索结果' : (group ? agentName(group) : '全部流派') }} · {{ rows.length }} 个标的 <button v-if="term" class="btn small" @click="query=''">清除搜索</button></p>
    <p v-if="!items.length" class="muted">关注池暂无入池记录。</p>
    <div v-else-if="!rows.length" class="empty-box pool-empty">
      <p v-if="term">当前「{{ STATUS_FILTER_LABEL[status] || status }}」下没有匹配该名称或代码的标的。</p>
      <p v-else-if="status && activeStatusCount === 0">当前「{{ STATUS_FILTER_LABEL[status] || status }}」下暂无标的（全池共 {{ items.length }} 个标的，分布在其他状态）。</p>
      <p v-else>该流派在当前状态下暂无标的。</p>
      <div class="form-actions pool-empty-actions">
        <button v-if="status" type="button" class="btn small primary" @click="status = ''">查看全部状态（{{ items.length }}）</button>
        <button v-if="statusCounts.review_required && status !== 'review_required'" type="button" class="btn small" @click="status = 'review_required'">看待复核（{{ statusCounts.review_required }}）</button>
      </div>
    </div>
    <table v-else class="hs-table pool-table">
      <thead><tr><th scope="col">标的</th><th scope="col">板块</th><th scope="col" class="num-col col-date">适用日</th><th scope="col">交易准备</th></tr></thead>
      <tbody>
        <tr v-for="r in rows" :key="r.item.instrument_code" :aria-selected="detailCode===r.item.instrument_code?'true':undefined" @click="inspect(r.item,r.first)">
          <td><button type="button" class="row-hit" :data-code="r.item.instrument_code" :aria-expanded="detailCode===r.item.instrument_code?'true':'false'"><span class="hs-name">{{ r.item.instrument_name || '名称待核' }}</span> <span class="hs-code">{{ r.item.instrument_code }}</span><span class="cell-secondary row-agents">{{ r.groups.map(agentName).join('、') }}</span></button></td>
          <td>{{ r.first.board_name || '板块待核' }}</td>
          <td class="num-col col-date">{{ r.state.date || '—' }}</td>
          <td><span class="pill" :class="{warn:r.state.priority===2,ok:r.state.priority===0}">{{ r.state.label || STATUS_LABEL[r.first.status] }}</span><span class="cell-secondary entry-status">{{ r.state.quote || (r.first.preparation ? r.first.preparation.price_zone || r.first.preparation.day : r.first.evidence_detail?.entry?.price_zone) }}</span></td>
        </tr>
      </tbody>
    </table>
  </section>
  <SideDrawer v-if="detailCode && item && source" ref="drawer" :title="drawerTitle" :subtitle="item.instrument_code" @close="back">
    <template #meta>
      <span class="pill" :class="STATUS_PILL[item.status]||''">{{ STATUS_LABEL[item.status]||item.status }}</span>
      <button type="button" class="btn ghost small" @click="quote(item)">查看行情</button>
      <RouterLink class="btn small" :to="{path:'/entry',query:{code:item.instrument_code}}">买点检查</RouterLink>
    </template>
    <label class="field drawer-source"><span>原产出流派与来源（{{ sources.length }} 份）</span><UiSelect v-model="sourceId" :options="sourceOptions" /></label>
    <ManualResearchPanel kind="pool" :subject="source.id" :label="`单来源复核 · ${drawerTitle} · ${agentName(source.agent_id)}`" :disabled="source.status === 'invalidated'" />
    <p class="inline-hint">{{ source.board_name||'板块待核' }} · {{ source.review_owner==='main_agent'?'主 Agent 接手':source.review_owner==='source_agent'?'原 Agent 复核':'该来源复核归属待核' }}</p>
    <div class="hs-tiers">
      <section v-if="state?.label" class="hs-tier">
        <h3 class="hs-tier-title">交易准备 · {{ state.label }}</h3>
        <p v-if="partial" role="alert">计划或检查读取失败，请刷新列表。</p>
        <p v-if="plan" class="inline-hint">{{ plan.kind==='entry_review'?'存量复核':plan.kind==='sector_plan'?'主审计划':'更新计划' }} #{{ plan.run_id }} · {{ plan.for_date || plan.day }} {{ plan.window }}</p>
        <p v-if="plan?.price_zone" class="num-col">观察区间 {{ plan.price_zone }} {{ plan.setup==='pullback'?'回踩':plan.setup==='breakout'?'突破':'' }}</p>
        <p v-if="plan?.condition">触发：{{ namedText(plan.condition) }}</p>
        <p v-if="plan?.invalidation">失效：{{ namedText(plan.invalidation) }}</p>
        <p v-if="plan?.reason">{{ namedText(plan.reason) }}</p>
        <p v-if="plan?.next_check">下一步：{{ namedText(plan.next_check) }}</p>
        <p v-if="plan?.price && plan.quote_at" class="inline-hint">计划参考价 {{ plan.price }} · {{ quoteTime(plan.quote_at) }}</p>
        <p v-if="source.check" class="inline-hint">{{ state.quote?'本次':'原时点' }}检查 #{{ source.check.run_id }} · {{ source.check.price || '价格待核' }} · {{ quoteTime(source.check.quote_at) }}</p>
      </section>
      <section class="hs-tier">
        <h3 class="hs-tier-title">结论</h3>
        <p class="hs-lead">{{ namedText(source.evidence_detail?.reason||'当次未记录理由。') }}</p>
        <p v-if="!source.evidence_detail" class="hs-note">该来源暂无可核的冻结提交。</p>
        <p v-else-if="source.evidence_detail.missing.length" class="hs-note">缺少 {{ source.evidence_detail.missing.map(k=>missingLabels[k]||k).join('、') }}</p>
        <div v-if="source.evidence_detail?.key_metrics.length" class="hs-metrics">
          <span v-for="m in source.evidence_detail.key_metrics" :key="m.name" class="hs-metric"><small>{{ m.name }}</small><b>{{ metricText(m) }}</b><small class="observed">{{ m.observed_at }}</small></span>
        </div>
      </section>
      <section class="hs-tier">
        <h3 class="hs-tier-title">原入池计划</h3>
        <dl class="hs-facts">
          <dt>适用日</dt><dd class="num-col">{{ day(source)||'适用日期待核' }} <span v-if="isOld(source)" class="pill warn">历史计划</span></dd>
          <dt>介入状态</dt><dd>{{ source.evidence_detail?.entry?.status||'介入状态未记录' }}</dd>
          <dt>触发条件</dt><dd>{{ namedText(source.evidence_detail?.entry?.condition||'当次未记录观察条件。') }}</dd>
          <dt>价格区间</dt><dd class="num-col">{{ source.evidence_detail?.entry?.price_zone || '—' }}</dd>
          <dt>失效条件</dt><dd class="is-danger">{{ namedText(source.evidence_detail?.entry?.invalidation||source.invalidation||'当次未记录') }}</dd>
          <template v-if="source.invalidated_reason"><dt>失效原因</dt><dd class="is-danger">{{ source.invalidated_reason }}</dd></template>
        </dl>
        <div class="entry-review">
          <h4>单来源复核</h4>
          <p class="inline-hint">只复核当前选中的这一条来源；发现失效先给建议，确认后才改这一条，同标的其它来源不动。每日全池复核规则不变。</p>
          <p v-if="reviewNotice" role="status" class="review-note">{{ reviewNotice }}</p>
          <p v-if="reviewError" role="alert" class="review-error">{{ reviewError }} <button v-if="reviewConflict" type="button" class="btn small" @click="reloadSource">刷新来源</button></p>
          <p v-if="entryReviewLoadError" role="alert" class="review-error">复核记录读取失败：{{ entryReviewLoadError }} <button type="button" class="btn small" @click="retryEntryReview">重试读取</button></p>
          <p v-if="entryPollPaused" role="status" class="review-note">{{ entryPollPaused }} <button type="button" class="btn small" @click="resumeEntryFollow">继续跟踪此运行</button></p>
          <p v-if="entryReview && entryReview.action==='in_flight'" class="inline-hint" role="status">该来源正在复核（
            <button type="button" class="run-link" data-testid="pool-entry-run"
                    :aria-label="`查看运行 #${entryReview.run_id} 的执行详情`"
                    @click="openTaskRunDrawer({ runId: entryReview.run_id, kind: 'agent' })">运行 #{{ entryReview.run_id }}</button>），结果出来后需要你确认，确认前不改任何来源状态。</p>
          <div v-if="entryReview && entryReview.action!=='none' && entryReview.action!=='in_flight'" class="suggestion">
            <p class="suggestion-head"><span class="pill" :class="{warn:entryReview.action==='pending_confirmation', danger:entryReview.action==='confirmed'||entryReview.action==='invalidated_elsewhere'}">{{ REVIEW_ACTION_LABEL[entryReview.action]||entryReview.action }}</span>
              <span class="inline-hint">{{ entryReview.date }} ·
                <button v-if="entryReview.run_id" type="button" class="run-link" data-testid="pool-review-run"
                        :aria-label="`查看运行 #${entryReview.run_id} 的执行详情`"
                        @click="openTaskRunDrawer({ runId: entryReview.run_id, kind: 'agent' })">运行 #{{ entryReview.run_id }}</button>
                <template v-else>运行 —</template></span></p>
            <p v-if="entryReview.decision?.reason">{{ entryReview.decision.reason }}</p>
            <p v-if="entryReview.decision?.error" class="review-error">{{ entryReview.decision.error }}</p>
            <p v-if="entryReview.decision?.verdict==='invalidated'"><strong>原失效条件</strong> · {{ namedText(entryReview.entry_invalidation||'当次未记录') }}</p>
            <ul v-if="entryReview.decision?.evidence?.length" class="facts"><li v-for="(f,i) in entryReview.decision.evidence" :key="i">{{ f }}</li></ul>
            <p class="inline-hint">本次取证 {{ entryReview.facts_dates.join(' / ') || '—' }} · 取证时点 {{ entryReview.captured_at || '—' }}</p>
            <p class="inline-hint">实际复核身份 {{ agentName(entryReview.reviewer_agent_id || source.agent_id) }} · v{{ entryReview.decision?.reviewer_version_no ?? '—' }} · 基线 v{{ entryReview.decision?.review_baseline_version_no ?? '—' }} · <button v-if="entryReview.run_id" type="button" class="run-link" data-testid="pool-review-run-foot"
                        :aria-label="`查看运行 #${entryReview.run_id} 的执行详情`"
                        @click="openTaskRunDrawer({ runId: entryReview.run_id, kind: 'agent' })">运行 #{{ entryReview.run_id }}</button><template v-else>运行 —</template></p>
            <p v-if="entryReview.confirmation" class="review-note">已确认回执 · {{ entryReview.confirmation.at }} · {{ entryReview.confirmation.invalidated_by_ref }}</p>
            <div class="form-actions" v-if="entryReview.action==='pending_confirmation' && suggestionOpen">
              <button class="btn danger" :disabled="!canWrite||suggestionBusy" @click="confirmEntryInvalidation">{{ suggestionBusy ? '正在确认…' : '确认将此来源标为失效' }}</button>
              <button class="btn" :disabled="suggestionBusy" @click="cancelEntryReview">取消</button>
              <span class="inline-hint">确认前来源仍是「{{ STATUS_LABEL[source.status]||source.status }}」。</span>
            </div>
            <div class="form-actions" v-else-if="entryReview.action==='stale'">
              <button class="btn small" @click="reloadSource">刷新来源并重新核对</button>
              <span class="inline-hint">该来源在建议之后已被更新，旧建议不能再确认。</span>
            </div>
            <div class="form-actions" v-else-if="entryReview.action==='confirmed'">
              <span class="inline-hint">重复确认不会重复写，返回同一回执。</span>
            </div>
          </div>
        </div>
      </section>
      <section class="hs-tier">
        <h3 class="hs-tier-title">证据</h3>
        <details class="pool-evidence">
          <summary>证据与来源（{{ refCount }} 条锚点）</summary>
          <p class="hs-evidence"><button type="button" class="run-link" data-testid="pool-source-run"
                    :aria-label="`查看运行 #${source.source_run_id} 的执行详情`"
                    @click="openTaskRunDrawer({ runId: source.source_run_id, kind: 'agent' })">运行 #{{ source.source_run_id }}</button> · {{ source.source_ref }}</p>
          <p class="hs-evidence">{{ refs(source) }}</p>
          <div class="form-actions pool-evidence-actions">
            <button class="btn" :disabled="!canWrite||source.status==='invalidated'" @click="handover(source)">交回原 Agent</button>
            <UiConfirmAction label="标失效" :title="`将${drawerTitle}的这一来源标为失效？`" :description="`只更新 ${agentName(source.agent_id)} 于 ${source.entry_date} 提交的来源，其他来源保持不变。`" :disabled="!canWrite||source.status==='invalidated'" @confirm="invalidate(source)"/>
          </div>
        </details>
      </section>
    </div>
    <template #footer>
      <p v-if="removeError" class="hs-drawer-error footer-error" role="alert">{{ removeError }}</p>
      <button type="button" class="btn primary" :disabled="!canWrite||reviewBusy||source.status==='invalidated'" @click="reviewEntry">{{ reviewBusy ? '正在复核该来源…' : '复核此来源' }}</button>
      <span v-if="!canWrite" class="inline-hint">只读实例：可查看建议与回执，不能发起或确认。</span>
      <span v-else-if="source.status==='invalidated'" class="inline-hint">该来源已失效，历史可回读，不再发起复核。</span>
      <div class="hs-actions-end form-actions">
        <UiConfirmAction label="标失效" :title="`将${drawerTitle}的这一来源标为失效？`" :description="`只更新 ${agentName(source.agent_id)} 于 ${source.entry_date} 提交的来源，其他来源保持不变。`" :disabled="!canWrite||source.status==='invalidated'" @confirm="invalidate(source)"/>
        <UiConfirmAction label="移除该标的" :title="`从关注池移出${drawerTitle}？`" :description="removeDescription(removableCount)" :disabled="!canWrite||!removableCount||removeBusy" @confirm="removeInstrument"/>
      </div>
    </template>
  </SideDrawer>
</div></template>
<style scoped>
/* 基础规则必须排在媒体查询之前：同优先级下后出现的会盖掉窄屏的 display:block，流派下拉在手机上就没了 */
.mobile-group-wrap { display:none }
.desktop-groups,.mobile-group-wrap { margin:12px 0 }
@media (max-width:767px) {
  .desktop-groups { display:none }
  .mobile-group-wrap { display:block }
  .pool-table .col-date { display:none }
  .pool-table .row-hit { min-height:44px }
  .listing .head-actions { margin-inline-start:0 }
}
.pool-empty { margin-top:8px }
.pool-empty p { margin:0 0 10px }
.pool-empty-actions { justify-content:center }
/* 表格行即入口：首列按钮承载名称/代码/流派，其余单元格点击冒泡到行 */
.pool-table .row-hit { display:block }
.row-agents { display:block;margin-top:2px }
.entry-status { display:block;margin-top:2px;line-height:1.4;white-space:normal;overflow-wrap:anywhere;font-variant-numeric:tabular-nums }
.drawer-source { margin-bottom:6px }
.hs-tiers { margin-top:10px }
.pool-evidence summary { cursor:pointer;color:var(--hs-text-secondary) }
.pool-evidence[open] summary { margin-bottom:8px }
.pool-evidence-actions { margin-top:10px }
.entry-review { margin-top:14px;padding-top:12px;border-top:1px solid var(--hs-border-subtle) }
.entry-review h4 { margin:0 0 6px;font-size:13px;font-weight:600;color:var(--hs-text-primary) }
.entry-review p { margin:6px 0 }
.review-note { color:var(--hs-text-muted);font-size:12px }
.review-error { color:var(--hs-status-danger);font-size:12px }
.suggestion { margin-top:10px;padding:10px 12px;border:1px solid var(--hs-border-subtle);border-radius:8px }
.suggestion p { margin:8px 0 }
.suggestion-head { display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin:0 0 6px }
.facts { margin:6px 0 8px;padding-inline-start:18px }
.facts li { font-size:13px;margin:2px 0 }
.footer-error { flex-basis:100%;margin:0 }
/* 运行号入口：行内可点，叠层打开全站执行详情抽屉（§4.6） */
.run-link {
  padding:0;border:0;background:none;font:inherit;font-weight:600;color:var(--hs-accent-text);
  cursor:pointer;border-radius:4px;font-variant-numeric:tabular-nums;
  text-decoration:underline;text-underline-offset:3px;text-decoration-color:var(--hs-accent-border);
}
.run-link:hover { text-decoration-color:currentColor }
.run-link:focus-visible { outline:2px solid var(--hs-accent);outline-offset:2px }
</style>
