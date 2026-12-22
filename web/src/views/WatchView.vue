<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue';
import { today } from '@internationalized/date';
import { apiClient } from '../api/client';
import type { InstanceInfo } from '../api/types';
import { instrumentName, namedText, resolveNames } from '../utils/instrument-names';
import { openMarketDrawer } from '../utils/market-drawer';
import { openTaskRunDrawer } from '../utils/task-run-drawer';
import UiInstrumentSearch, {type InstrumentChoice} from '../components/forms/UiInstrumentSearch.vue';
import UiConfirmAction from '../components/forms/UiConfirmAction.vue';
import {useRoute} from 'vue-router';
import {linkedDay} from '../utils/briefing';
import UiCheckbox from '../components/forms/UiCheckbox.vue';
import UiSelect from '../components/forms/UiSelect.vue';
import UiInput from '../components/forms/UiInput.vue';
import UiDatePicker from '../components/forms/UiDatePicker.vue';
import SideDrawer from '../components/SideDrawer.vue';
import ManualResearchPanel from '../components/ManualResearchPanel.vue';
import {boardNames, changeCell, runPrefill} from '../components/watch/watch-format';
interface Quote {close:number;date:string;change_pct:number|null}
interface Item {id:string;instrument_code:string;instrument_name?:string;instrument_kind?:string;note:string|null;active:boolean;daily_enabled:boolean;daily_agent_ids:string[];updated_at:string;latest_research_date?:string|null;quote:Quote|null;change_pct_60d:number|null;boards:{code:string;name:string}[]}
interface Output {summary:string;points:string[];evidence:string[];counter_evidence:string[];invalidation:string;gaps:string[]}
interface Branch {agent_id:string;version_no:number;status:string;output?:Output|null;error:string|null}
interface Run {run_id:string;date:string;trigger:string;status:string;branches?:Branch[];gaps?:string[];reused?:boolean;date_adjusted?:boolean;date_note?:string|null;question?:string|null}
interface Agent {id:string;name:string;run_ready:boolean;is_main?:boolean}
const labels:Record<string,string>={queued:'排队中',waiting:'等待数据',running:'研究中',partial:'部分成功',success:'已完成',failed:'失败',cancelled:'已取消',skipped:'已跳过',pending:'待执行',missed:'错过窗口'};
const status=(s:string)=>labels[s]||s;
const trigger=(s:string)=>s==='manual'?'手动研究':s==='scheduled'||s==='cron'?'每日复核':s;
const inFlight=(s:string)=>['queued','running','waiting','pending'].includes(s);
const route=useRoute();
const items=ref<Item[]>([]), current=ref<Item|null>(null), agents=ref<Agent[]>([]), canWrite=ref(false);
const allActive=computed(()=>items.value.filter(i=>i.active)), archived=ref(false);
const visible=computed(()=>items.value.filter(i=>archived.value?!i.active:i.active));
const title=(i:Item)=>instrumentName(i.instrument_code,i.instrument_name);
const agentName=(id:string)=>agents.value.find(a=>a.id===id)?.name || `Agent #${id}`;
const available=computed(()=>agents.value.filter(a=>a.run_ready&&!a.is_main));
const history=ref<Run[]>([]), runId=ref(''), agentId=ref('');
const run=computed(()=>history.value.find(r=>r.run_id===runId.value));
const branch=computed(()=>run.value?.branches?.find(b=>b.agent_id===agentId.value));
const submitted=ref<Run|null>(null);
const agentNames=computed(()=>Object.fromEntries(agents.value.map(a=>[a.id,a.name])));
const picker=ref<InstanceType<typeof UiInstrumentSearch>|null>(null), reading=ref(false);
const busy=ref(false), listLoading=ref(true), listError=ref(''), historyBusy=ref(false), historyError=ref(''), notice=ref(''), error=ref('');
const form=ref<''|'manual'|'daily'>(''), date=ref(''), question=ref(''), manual=ref<string[]>([]), daily=ref<string[]>([]);
const dateHint=computed(()=>date.value ? '按指定交易日研究。当日行情未就绪时等待数据。' : '自动采用最近可研究的已收盘日，并补取当前可得的研究资料。');
// 重新复核预填只在每个标的第一次展开面板时套用；重跑标记同一次提交失败重试沿用，成功即清
const prefilled=ref(false);
let rerunToken='';
let seq=0, readId=0, timer:ReturnType<typeof setTimeout>;
// 列表表格展示：涨跌双编码、板块主辅拆分都在纯助手模块里
const boardOf=(i:Item)=>boardNames(i.boards);
const dayCell=(i:Item)=>changeCell(i.quote?.change_pct??null);
const d60Cell=(i:Item)=>changeCell(i.change_pct_60d);
const latestQuoteDate=computed(()=>{let d='';for(const i of visible.value)if(i.quote&&i.quote.date>d)d=i.quote.date;return d;});
const primaryLabel=computed(()=>history.value.length?'重新复核':'发起研究');
const submitLabel=computed(()=>history.value.length?'开始复核':'提交研究');
const dailyPill=(i:Item)=>!i.active?'历史可查':i.daily_enabled?'已开启':'未开启';
function chooseRun(id:string, keepBranch=false){runId.value=id;const bs=run.value?.branches||[];if(!keepBranch||!bs.some(b=>b.agent_id===agentId.value))agentId.value=(bs.find(b=>b.output)||bs[0])?.agent_id||'';}
async function reloadHistory(itemId:string, preferred=runId.value){
  clearTimeout(timer);const id=++readId; historyBusy.value=true; historyError.value='';
  const r=await apiClient.get<Run[]>(`/api/workbench/watch/items/${itemId}/history?limit=100`);
  if(id!==readId||current.value?.id!==itemId)return;
  historyBusy.value=false;if(!r.ok){historyError.value=r.message;return;}
  history.value=r.data;
  if(submitted.value?.run_id && !r.data.some(x=>x.run_id===submitted.value?.run_id))history.value=[submitted.value,...r.data];
  else submitted.value=null;
  const next=history.value.find(x=>x.run_id===preferred)||history.value.find(x=>x.branches?.some(b=>b.output))||history.value[0];chooseRun(next?.run_id||'',next?.run_id===runId.value);
  void resolveNames(branch.value?.output);
  if(history.value.some(x=>inFlight(x.status)))timer=setTimeout(()=>void reloadHistory(itemId),6000);
}
function select(i:Item){
  if(current.value?.id!==i.id){current.value=i;form.value='';question.value='';date.value='';manual.value=[];daily.value=[...i.daily_agent_ids];history.value=[];submitted.value=null;prefilled.value=false;rerunToken='';chooseRun('');error.value='';notice.value='';}
  reading.value=true;
  void reloadHistory(i.id);
}
function closeDrawer(){
  const id=current.value?.id;reading.value=false;
  // 关抽屉即停在途轮询：清定时器并作废在途回包；卸载兜底在 onBeforeUnmount
  clearTimeout(timer);readId++;
  // 关抽屉不跳滚动：焦点按 data-id 回到触发行的按钮；行已被移出时落到表内第一行
  void nextTick(()=>{const hit=document.querySelector<HTMLButtonElement>(`#watch-table .row-hit[data-id="${id}"]`)||document.querySelector<HTMLButtonElement>('#watch-table .row-hit');hit?.focus({preventScroll:true});});
}
async function load(preferred?:string, open=false){const id=++seq; listLoading.value=true;listError.value='';
  const [r,inst,a]=await Promise.all([apiClient.get<Item[]>('/api/workbench/watch?include_removed=1'),apiClient.get<InstanceInfo>('/api/workbench/instance'),apiClient.get<Agent[]>('/api/agents')]);
  if(id!==seq)return;listLoading.value=false;canWrite.value=inst.ok&&inst.data.can_write&&!!inst.data.write_capabilities?.includes('plan');agents.value=a.ok?a.data:[];
  if(!r.ok){listError.value=r.message;return;}items.value=r.data;void resolveNames(r.data);
  // 首屏只出表格不自动开抽屉；只有明确 open（搜索添加、深链）才打开对应标的
  const item=items.value.find(i=>i.id===(preferred||current.value?.id));
  if(item){if(open)select(item);else if(current.value?.id===item.id)current.value=item;}
}
function toggleArchive(){archived.value=!archived.value;}
async function pick(i:InstrumentChoice){const exists=allActive.value.find(x=>x.instrument_code===i.code);if(exists){archived.value=false;picker.value?.reset();select(exists);return;}
  if(!canWrite.value||busy.value)return;busy.value=true;error.value='';notice.value='';const r=await apiClient.post<{item:Item;added:boolean}>('/api/workbench/watch/items',{instrument_code:i.code});
  if(r.ok){archived.value=false;picker.value?.reset();await load(r.data.item.id,true);notice.value=r.data.added?`已添加${i.name}`:`${i.name}已在自选中`;}else error.value=r.message;busy.value=false;
}
async function remove(i:Item){if(busy.value)return;busy.value=true;const r=await apiClient.post(`/api/workbench/watch/items/${i.id}/remove`,{expected_updated_at:i.updated_at});if(r.ok){await load();notice.value=`已移出${title(i)}，历史报告可在「已移出」查看。`;}else error.value=r.message;busy.value=false;}
async function openForm(which:'manual'|'daily'){
  const i=current.value;if(!i)return;form.value=form.value===which?'':which;if(!form.value)return;
  if(which==='daily'){daily.value=[...i.daily_agent_ids];return;}
  // 预填只套一次：Agent 与研究问题取最近一次运行，日期仍按最近可研究日，不沿用旧运行日期
  if(!prefilled.value){prefilled.value=true;const p=runPrefill(history.value[0],available.value.map(a=>a.id));
    manual.value=p.agentIds.length?p.agentIds:available.value.slice(0,1).map(a=>a.id);question.value=p.question;}
}
function toggle(list:string[],id:string){return list.includes(id)?list.filter(s=>s!==id):[...list,id]}
async function dailySave(){const i=current.value;if(!i||busy.value)return;busy.value=true;error.value='';const r=await apiClient.post<Item>(`/api/workbench/watch/items/${i.id}/daily`,{enabled:daily.value.length>0,agent_ids:daily.value,expected_updated_at:i.updated_at});if(r.ok){form.value='';await load(i.id);notice.value=`${title(i)}的每日复核设置已保存。`;}else error.value=r.message;busy.value=false;}
async function execute(retry?:Run){const i=current.value;if(!i||busy.value)return;busy.value=true;error.value='';notice.value='';
  if(retry)rerunToken='';
  // 重跑标记：每次新提交生成一个，绕过同日去重追加新运行；同一次提交重试沿用同一标记
  else if(!rerunToken)rerunToken=crypto.randomUUID();
  const r=retry?await apiClient.post<Run>(`/api/workbench/watch/runs/${retry.run_id}/retry`,{}):await apiClient.post<Run>(`/api/workbench/watch/items/${i.id}/run`,{...(date.value?{date:date.value}:{}),agent_ids:manual.value,question:question.value.trim()||null,rerun_token:rerunToken});busy.value=false;if(current.value?.id!==i.id)return;
  if(!r.ok){error.value=r.code==='EXECUTOR_REQUIRED'?'研究执行器未接入，未产生研究报告。':`${r.message}（${r.code}）`;return;}rerunToken='';form.value='';const x=r.data;
  notice.value=x.reused?`复用了原运行 #${x.run_id}，未调用模型`:`${x.run_id?`运行 #${x.run_id} · `:''}${status(x.status)}${x.date_adjusted ? ' · ' + namedText(x.date_note || `实际研究日：${x.date}`) : ''}${x.gaps?.length?'：'+namedText(x.gaps.join('；')):''}`;submitted.value=x;await reloadHistory(i.id,x.run_id);
}
onMounted(async()=>{await load();const id=route.query.item,requested=route.query.run,d=linkedDay(route.query.date);if(typeof id==='string'&&typeof requested==='string'&&d){const i=items.value.find(i=>i.id===id);if(!i){error.value='原研究标的未找到。';return;}archived.value=!i.active;select(i);await reloadHistory(i.id,requested);if(!history.value.some(r=>r.date===d && r.run_id===requested)){history.value=[];chooseRun('');historyError.value='指定日期的研究报告未找到。';}return;}});onBeforeUnmount(()=>{++seq;++readId;clearTimeout(timer)});
</script>
<template><div class="watch">
  <header class="card card-head"><h1 class="page-title">自选研究</h1><span class="muted">{{ allActive.length }} 个自选</span></header>
  <ManualResearchPanel kind="watch" subject="all" label="批量复核 · 已启用每日复核的自选" :disabled="!allActive.some(i => i.daily_enabled)" />
  <div class="card search-card"><UiInstrumentSearch ref="picker" :existing="allActive.map(i=>i.instrument_code)" :can-write="canWrite && !listError && !listLoading" :busy="busy" @choose="pick" /></div>
  <p v-if="notice&&!reading" role="status">{{ notice }}</p><p v-if="error&&!reading" role="alert">{{ error }}</p>
  <section class="card roster"><div class="card-head"><h2>{{ archived?'已移出':'自选列表' }}</h2><button v-if="items.some(i=>!i.active)||archived" class="btn small" @click="toggleArchive">{{ archived?'返回自选':'已移出' }}</button></div>
    <p v-if="listLoading" role="status">正在读取自选…</p><p v-else-if="listError" role="alert">自选列表读取失败：{{ listError }} <button class="btn small" @click="load()">重试</button></p>
    <div v-else-if="!visible.length" class="empty-box"><p>{{ archived?'没有已移出的标的。':'暂无自选。搜索标的名称或代码后，可从目录添加。' }}</p></div>
    <template v-else><div class="table-scroll"><table id="watch-table" class="hs-table">
      <thead><tr><th>标的</th><th class="hide-m">所属板块</th><th class="num-col">最新收盘</th><th class="num-col hide-m">当日涨跌</th><th class="num-col">近 60 日涨跌</th><th>每日复核</th></tr></thead>
      <tbody><tr v-for="i in visible" :key="i.id" :aria-selected="reading&&current?.id===i.id" @click="select(i)">
        <td><button type="button" class="row-hit" :data-id="i.id" :aria-expanded="reading&&current?.id===i.id"><span class="row-main"><span class="hs-name">{{ title(i) }}</span><span class="hs-code">{{ i.instrument_code }}</span></span><span v-if="i.note" class="cell-secondary">{{ i.note }}</span></button></td>
        <td class="hide-m board-cell"><span class="board-main">{{ boardOf(i).broad||'—' }}</span><span v-if="boardOf(i).narrow" class="cell-secondary">{{ boardOf(i).narrow }}</span></td>
        <td class="num-col"><template v-if="i.quote"><span class="num">{{ i.quote.close.toFixed(2) }}</span><span class="cell-secondary quote-date">{{ i.quote.date.slice(5) }} 收</span></template><span v-else class="hs-dash">—</span></td>
        <td class="num-col hide-m"><span :class="dayCell(i).cls">{{ dayCell(i).text }}</span></td>
        <td class="num-col"><template v-if="i.change_pct_60d!=null"><span :class="d60Cell(i).cls">{{ d60Cell(i).text }}</span></template><template v-else><span class="hs-dash">—</span><span class="cell-secondary quote-date">日线不足</span></template></td>
        <td><span class="pill" :class="{ok:i.active&&i.daily_enabled}">{{ dailyPill(i) }}</span></td>
      </tr></tbody>
    </table></div>
    <p v-if="latestQuoteDate" class="hs-table-caption">行情截至 {{ latestQuoteDate }} 收盘 · 近 60 日指 60 个交易日</p></template>
  </section>

  <SideDrawer v-if="reading&&current" :title="title(current)" :subtitle="current.instrument_code" @close="closeDrawer">
    <template #meta><span class="pill" :class="{ok:current.daily_enabled}">{{ dailyPill(current) }}</span>
      <button class="btn ghost small" @click="openMarketDrawer({code:current.instrument_code,name:title(current),kind:current.instrument_kind||'auto'})">查看行情</button></template>
    <div class="watch-drawer"><p v-if="notice" role="status">{{ notice }}</p><p v-if="error" role="alert">{{ error }}</p>
    <ManualResearchPanel kind="watch" :subject="current.id" :label="`单股研究 · ${title(current)}`" :disabled="!current.active" :agents="available" :initial-agents="current.daily_agent_ids" />
    <div class="hs-tiers">
      <section class="hs-tier"><h3 class="hs-tier-title">研究结论</h3>
        <p v-if="historyBusy&&!history.length" role="status">正在读取研究记录…</p>
        <p v-else-if="historyError" role="alert" class="hs-drawer-error">历史读取失败：{{ historyError }} <button class="btn small" @click="reloadHistory(current.id)">重试读取</button></p>
        <p v-else-if="!run" class="hs-body-text">{{ title(current) }}暂无研究记录。</p>
        <template v-else><p v-if="branch?.error" role="alert" class="hs-drawer-error">分支失败：{{ branch.error }}</p>
          <template v-if="branch?.output"><p class="hs-lead">{{ namedText(branch.output.summary) }}</p>
            <h4 class="sec-title">关键要点</h4><ul class="points"><li v-for="point in branch.output.points" :key="point">{{ namedText(point) }}</li></ul>
            <p v-if="branch.output.counter_evidence?.length" class="hs-body-text"><strong>反证</strong> · {{ namedText(branch.output.counter_evidence.join('；')) }}</p>
            <p v-if="branch.output.invalidation" class="hs-body-text hs-danger"><strong>失效条件</strong> · {{ namedText(branch.output.invalidation) }}</p>
            <details v-if="branch.output.gaps?.length" class="gaps"><summary>数据缺项（{{ branch.output.gaps.length }}）</summary><ul class="points"><li v-for="gap in branch.output.gaps" :key="gap">{{ namedText(gap) }}</li></ul></details></template>
          <p v-else-if="!branch?.error" class="hs-body-text">{{ inFlight(run.status)?'本次运行尚未生成研究结论。':'该分支没有已保存的研究结论。' }}</p>
          <p v-for="gap in run.gaps" :key="gap" class="hs-note">缺项 · {{ namedText(gap) }}</p></template>
      </section>
      <section v-if="run" class="hs-tier"><h3 class="hs-tier-title">运行与分支</h3>
        <p v-if="history[0] && run && history[0].run_id!==run.run_id" class="latest-status">最近一次运行 <button type="button" class="run-link" data-testid="watch-latest-run"
          @click="openTaskRunDrawer({ runId: history[0].run_id, kind: 'agent', agentNames })">#{{ history[0].run_id }}</button> · {{ status(history[0].status) }} <button class="btn small" @click="chooseRun(history[0].run_id)">查看该次运行</button></p>
        <div class="form-actions run-line"><UiSelect v-if="history.length>1" aria-label="研究批次" :model-value="runId" :options="history.map(r=>({value:r.run_id,label:`${r.date} · #${r.run_id} · ${status(r.status)}`}))" @update:model-value="chooseRun" /><span v-else class="num">{{ run.date }} · <button type="button" class="run-link" data-testid="watch-run"
          :aria-label="`查看运行 #${run.run_id} 的执行详情`"
          @click="openTaskRunDrawer({ runId: run.run_id, kind: 'agent', agentNames })">#{{ run.run_id }}</button></span><small class="muted">{{ trigger(run.trigger) }} · {{ status(run.status) }}</small></div>
        <div v-if="(run.branches?.length||0)>1" class="branch-line"><UiSelect v-model="agentId" aria-label="研究分支" :options="run.branches!.map(b=>({value:b.agent_id,label:`${agentName(b.agent_id)} · ${status(b.status)}`}))" /></div>
        <p v-if="branch" class="hs-body-text branch-meta"><strong>{{ agentName(branch.agent_id) }}</strong> · v{{ branch.version_no }} · {{ status(branch.status) }}</p>
        <p v-if="current.active&&run.branches?.some(b=>b.status==='failed')" class="form-actions"><button class="btn small" :disabled="busy||!canWrite||inFlight(run.status)" @click="execute(run)">只重试失败分支</button></p>
        <!-- 执行记录与 Token 统一进全站执行详情抽屉：窄抽屉里不再嵌一长串事件列表 -->
        <div class="timeline"><button type="button" class="btn small" data-testid="watch-run-timeline"
          @click="openTaskRunDrawer({ runId: run.run_id, kind: 'agent', agentNames })">查看执行记录与 Token</button></div>
      </section>
      <section v-if="run" class="hs-tier"><h3 class="hs-tier-title">证据与出处</h3>
        <details class="evi"><summary>研究问题 · 原始证据 · 运行信息</summary>
          <dl class="hs-facts"><dt>研究问题</dt><dd>{{ run.question?namedText(run.question):'当次未记录问题' }}</dd>
            <dt>原始证据</dt><dd class="hs-evidence">{{ branch?.output?.evidence?.join(' · ') || '当次未记录' }}</dd>
            <dt>运行号</dt><dd class="num"><button type="button" class="run-link" data-testid="watch-run-evidence"
              @click="openTaskRunDrawer({ runId: run.run_id, kind: 'agent', agentNames })">#{{ run.run_id }}</button></dd>
            <dt>研究日</dt><dd class="num">{{ run.date }}</dd>
            <dt>触发方式</dt><dd>{{ trigger(run.trigger) }} · {{ status(run.status) }}</dd></dl></details>
      </section>
    </div></div>
    <template #footer><div class="drawer-foot" v-if="current">
      <section v-if="form==='manual'&&current.active" class="config"><h3>{{ primaryLabel }} · {{ title(current) }}</h3>
        <label class="field"><span>目标交易日</span><UiDatePicker v-model="date" :max="today('Asia/Shanghai').toString()" aria-label="研究目标交易日" /></label>
        <button v-if="date" type="button" class="btn small ghost" @click="date=''">恢复自动选择</button>
        <small class="muted">{{ dateHint }}</small>
        <label class="field"><span>研究问题（选填）</span><UiInput v-model="question" placeholder="希望重点研究什么？" /></label>
        <div class="form-actions"><label v-for="a in available" :key="a.id" class="check"><UiCheckbox :model-value="manual.includes(a.id)" @update:model-value="manual=toggle(manual,a.id)" />{{ a.name }}</label></div>
        <small v-if="!available.length" class="muted">没有可运行的研究 Agent。</small>
        <div class="form-actions"><button class="btn primary" :disabled="busy||!canWrite||!manual.length||manual.length>6" @click="execute()">{{ busy?'提交中…':submitLabel }}</button><small class="muted">将调用 {{ manual.length }} 个 Agent</small></div>
      </section>
      <section v-if="form==='daily'&&current.active" class="config"><h3>每日复核 · {{ title(current) }}</h3><p class="hs-body-text">选择 Agent 后保存，即在交易日数据就绪后复核；取消全部选择即关闭。</p><div class="form-actions"><label v-for="a in available" :key="a.id" class="check"><UiCheckbox :model-value="daily.includes(a.id)" @update:model-value="daily=toggle(daily,a.id)" />{{ a.name }}</label></div><div class="form-actions"><button class="btn" :disabled="busy||!canWrite||daily.length>6" @click="dailySave">保存复核设置</button></div></section>
      <div class="foot-row">
        <button v-if="current.active" class="btn primary small" :disabled="!canWrite||busy" :aria-expanded="form==='manual'" @click="openForm('manual')">{{ primaryLabel }}</button>
        <button v-if="current.active" class="btn small" :disabled="!canWrite||busy" :aria-expanded="form==='daily'" @click="openForm('daily')">每日复核设置</button>
        <div v-if="current.active" class="hs-actions-end"><UiConfirmAction label="移出自选" :title="`从自选移出${title(current)}？`" description="移出后不再参与每日复核，历史报告保留。" :disabled="busy||!canWrite" @confirm="remove(current)" /></div>
      </div>
    </div></template>
  </SideDrawer>
</div></template>
<style scoped>
.roster { min-height:240px }
.table-scroll { overflow-x:auto }
.watch-drawer p { margin:8px 0 }
.watch-drawer>p:first-child { margin-top:0 }
/* 行入口：名称+代码一行、备注辅行；点击热区整格，移动端不低于 44px */
.row-hit { display:flex;flex-direction:column;align-items:flex-start;justify-content:center;gap:2px;width:100%;min-height:44px }
.row-main { display:flex;align-items:baseline;gap:8px;flex-wrap:wrap }
.board-cell .board-main,.quote-date { display:block }
.quote-date { font-size:11px;white-space:nowrap }
.watch-drawer .sec-title { margin:12px 0 4px;font-size:13px;color:var(--hs-text-primary) }
.points { margin:4px 0;padding-inline-start:18px;font-size:13px;line-height:1.8;color:var(--hs-text-secondary) }
.gaps,.evi { margin:8px 0 }
.gaps summary,.evi summary { cursor:pointer }
.latest-status { font-size:12px;color:var(--hs-text-secondary);margin:0 0 10px }
.latest-status button { margin-inline-start:8px }
.run-line { margin:6px 0;align-items:center }
.branch-line { margin:6px 0 }
.branch-meta { margin:6px 0 }
.timeline { margin-top:10px }
/* 运行号入口：行内可点，直开全站执行详情抽屉（§4.6） */
.run-link {
  padding:0;border:0;background:none;font:inherit;font-weight:600;color:var(--hs-accent-text);
  cursor:pointer;border-radius:4px;font-variant-numeric:tabular-nums;
  text-decoration:underline;text-underline-offset:3px;text-decoration-color:var(--hs-accent-border);
}
.run-link:hover { text-decoration-color:currentColor }
.run-link:focus-visible { outline:2px solid var(--hs-accent);outline-offset:2px }
/* 抽屉底部：就地配置面板在上，动作行在下；主要动作靠左，移出靠右 */
.drawer-foot { display:flex;flex-direction:column;gap:10px;width:100% }
.foot-row { display:flex;align-items:center;gap:10px;flex-wrap:wrap }
.config { display:grid;gap:10px;padding:12px;border:1px solid var(--hs-border-subtle);border-radius:8px;background:var(--hs-bg-inset);overflow-wrap:anywhere }
.config h3 { margin:0;font-size:14px }
.config .form-actions { align-items:center }
.check { display:inline-flex;align-items:center;gap:6px }
@media (max-width:767px) {
  .hide-m { display:none }
}
</style>
