<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { apiClient } from '../api/client';
import { quoteTime } from '../api/manual-research';
import { namedText } from '../utils/instrument-names';
import { boardNames, changeCell, type BoardRef } from './watch/watch-format';
import type { PoolItem } from './pool/pool-table';
import { dayQuotes, originalRatio, poolStocks, rankedReview, sectorStocks, stockRisk, type StockQuote, type HomeSector, type HomeStock, type StockView } from '../utils/home-stocks';

const props=defineProps<{day:string;historical:boolean;sectorRun:string;refreshKey:number;quoteKey?:string}>();
const emit=defineEmits<{risks:[items:string[]]}>();
const tabs={sector:'重点机会',watch:'我的自选',pool:'关注池'};
const tab=ref<keyof typeof tabs>('sector');
const rows=ref<HomeStock[]>([]), quotes=ref(new Map<string,StockQuote>());
const loading=ref(false), pricing=ref(false), error=ref(''), priceError=ref(''), note=ref('');
const open=ref(''), limit=ref(5), retry=ref(0);
const visible=computed(()=>rows.value.slice(0,limit.value));
const missing=computed(()=>rows.value.filter(row=>!quotes.value.has(row.code)).length);
const reportLink=ref('');
const reviewed=computed(()=>tab.value==='sector' && !!rows.value[0]?.selection);
const overview=computed(()=>tab.value==='watch'?'/watch':tab.value==='pool'?'/pool':reportLink.value || `/sectors?date=${props.day}`);
interface WatchItem {
  id:string;instrument_code:string;instrument_name:string;active:boolean;boards?:BoardRef[];
  daily_enabled:boolean;note?:string|null;change_pct_60d?:number|null;quote?:{date:string};
}
interface WatchHistory {run_id:string;date:string;status:string;branches?:{agent_id:string;status:string;output?:{summary:string;invalidation:string;counter_evidence:string[]}}[]}

watch(()=>[props.day,props.historical,props.sectorRun,tab.value],()=>{open.value='';limit.value=5;},{flush:'sync'});
watch(()=>[props.day,props.historical,props.sectorRun,props.refreshKey,tab.value,retry.value],async (_,__,onCleanup)=>{
  let cancelled=false;
  onCleanup(()=>{cancelled=true;});
  const {day,historical,sectorRun}=props;
  rows.value=[]; quotes.value=new Map(); error.value=''; priceError.value=''; note.value='';reportLink.value='';
  loading.value=false; pricing.value=false; emit('risks',[]);
  if (!day) return;
  if (tab.value!=='sector' && historical) {note.value='未保存所选日的名单，历史回看不展示当前名单。';return;}
  loading.value=true;
  if (tab.value==='sector') {
    if (!sectorRun) {note.value='暂无适用的板块研究，可切换到自选或关注池。';loading.value=false;return;}
    const r=await apiClient.get<HomeSector>(`/api/workbench/analysis/sector/runs/${encodeURIComponent(sectorRun)}`);
    if (cancelled) return;
    if (!r.ok) error.value=r.message;
    else if (r.data.run.run_id!==sectorRun || !r.data.run.target_date || r.data.run.target_date>day) error.value='板块批次与所选日期不匹配。';
    else {
      rows.value=sectorStocks(r.data,day,sectorRun);
      const {run,review}=r.data;
      reportLink.value=`/sectors?date=${run.target_date}&run=${sectorRun}`;
      const source=`板块 #${sectorRun} · ${run.formal?'正式':'非正式'}${run.status==='partial'?' · 部分完成':''}`;
      const applies=rows.value[0]?.views[0]?.applies || r.data.for_date;
      note.value=source+(applies?` · 适用 ${applies}`:'');
      if (review?.status==='pending') note.value+=' · 主 Agent 复核中，精选待发布。';
      else if (review?.status==='failed') error.value=`主 Agent 复核失败，暂无精选结果。${review.error||''}`;
      else if (review) {
        note.value+=rows.value.length?' · 主 Agent 精选':' · 本次复核暂无适用的精选标的';
        if (rows.value.length<rankedReview(review).length) note.value+=' · 部分标的缺少对应日期或已完成的派别来源';
        if (review.shortfall) note.value+=` · ${namedText(review.shortfall)}`;
      } else if ((r.data.branches ?? []).some(b => b.completed && Boolean(b.shortlist))) {
        note.value+=rows.value.length?' · 各派自对比精选':' · 各派初选对比后暂无精选标的';
      } else if (!rows.value.length) note.value+=' · 暂无适用的候选';
    }
  } else if (tab.value==='watch') {
    const r=await apiClient.get<WatchItem[]>('/api/workbench/watch');
    if (cancelled) return;
    if (!r.ok) error.value=r.message;
    else {
      const active=r.data.filter(i=>i.active);
      rows.value=active.slice(0,100).map(i=>({code:i.instrument_code,name:i.instrument_name || i.instrument_code,
        watchId:i.id,board:boardNames(i.boards).broad,views:[],daily:i.daily_enabled,note:i.note,
        change60:i.quote?.date===day ? i.change_pct_60d : null}));
      note.value=active.length?'展开查看最近研究及各方观点。':'暂无自选标的。';
      if (active.length>100) note.value+=' 仅展示前 100 只。';
    }
  } else {
    const r=await apiClient.get<{items:PoolItem[];total:number}>('/api/workbench/pool?page=1&page_size=100');
    if (cancelled) return;
    if (!r.ok) error.value=r.message;
    else {
      rows.value=poolStocks(r.data.items,day);
      note.value=rows.value.length?'仅展示有效及待复核来源，过期条件仅供回看。':'暂无有效关注来源。';
      if (r.data.total>r.data.items.length) note.value+=' 仅展示第一页。';
    }
  }
  loading.value=false;
},{immediate:true});

watch([rows,()=>props.quoteKey],async (_,__,onCleanup)=>{
  let cancelled=false;
  onCleanup(()=>{cancelled=true;});
  const day=props.day;
  if (!rows.value.length) return;
  pricing.value=true;
  const codes=rows.value.slice(0,100).map(row=>row.code).join(',');
  const r=await apiClient.get<{items:StockQuote[]}>(`/api/workbench/home/quotes?date=${encodeURIComponent(day)}&codes=${encodeURIComponent(codes)}`);
  if (cancelled) return;
  pricing.value=false;
  priceError.value=r.ok?'':r.message;
  quotes.value=r.ok?dayQuotes(r.data.items ?? [],day):new Map();
  emit('risks',rows.value.map(row=>stockRisk(row,day,quotes.value.get(row.code))).filter(Boolean));
},{immediate:true});

const history=ref<StockView[]>([]), historyState=ref('');
const selectedId=computed(()=>rows.value.find(row=>row.code===open.value)?.watchId);
watch(()=>[selectedId.value,tab.value,props.day,props.historical],async (_,__,onCleanup)=>{
  let cancelled=false;
  onCleanup(()=>{cancelled=true;});
  history.value=[];historyState.value='';
  if (!open.value || tab.value!=='watch' || props.historical) return;
  const id=selectedId.value;
  if (!id) return;
  historyState.value='读取研究中…';
  const r=await apiClient.get<WatchHistory[]>(`/api/workbench/watch/items/${encodeURIComponent(id)}/history?limit=1`);
  if (cancelled) return;
  if (!r.ok) {historyState.value=r.message;return;}
  const run=r.data[0];
  if (run?.date && run.date<=props.day && ['success','partial'].includes(run.status)) {
    for (const b of run.branches ?? []) if (b.status==='success' && b.output) {
      history.value.push({date:run.date,source:`Agent #${b.agent_id} · 研究 #${run.run_id}`,reason:b.output.summary,risk:b.output.invalidation,
        counter:b.output.counter_evidence,link:`/watch?item=${id}&date=${run.date}&run=${run.run_id}`});
    }
  }
  historyState.value=history.value.length?'':'最近一次研究暂无可读结论。';
});
const cells=computed(()=>visible.value.map(row=>{
  const quote=quotes.value.get(row.code), view=row.views[0];
  return {row,quote,view,change:changeCell(quote?.change_pct),warning:stockRisk(row,props.day,quote)};
}));
</script>

<template>
  <section class="card home-stocks" aria-label="个股机会与风险">
    <header><h2>重点个股</h2>
      <div role="group" aria-label="标的范围" class="switches">
        <button v-for="(title,key) in tabs" :key="key" type="button" :aria-pressed="tab===key" @click="tab=key">{{ title }}</button>
      </div>
      <RouterLink v-if="!historical || tab==='sector'" :to="overview">{{ tab==='sector'?'板块分析':tabs[tab] }} →</RouterLink>
    </header>
    <p v-if="loading" role="status">读取{{ tabs[tab] }}中…</p>
    <p v-if="error || priceError" role="alert">{{ error || `行情读取失败，${priceError}` }} <button type="button" class="btn small" @click="retry++">重读</button></p>
    <p v-if="note" class="caption">{{ note }}<template v-if="rows.length"> · {{ rows.length }} 只 · {{ day }} 行情<span v-if="pricing">读取中…</span><span v-else-if="missing && !priceError">缺 {{ missing }} 只</span></template></p>
    <template v-if="rows.length">
      <div class="line labels" :class="{reviewed}" aria-hidden="true"><span>标的 / 板块</span><span>价格 / 涨跌幅</span><span>{{ tab==='watch'?'每日复核':reviewed?'精选依据':'原研究 / 状态' }}</span><span>{{ tab==='watch'?'自选备注':reviewed?'介入条件':'原入场条件' }}</span><span>{{ tab==='watch'?'近 60 个交易日':reviewed?'主要风险':'止损与失效条件' }}</span><span></span></div>
      <article v-for="{row,quote,view,change,warning} in cells" :key="row.code">
        <div class="line stock" :class="{reviewed}">
          <div><strong><span v-if="row.selection" class="rank">{{row.selection.rank}}</span>{{ row.name }}</strong><small>{{ row.code }}</small><small v-if="row.board">{{ row.board }}</small></div>
          <div class="price"><template v-if="quote"><strong>{{ quote.price.toFixed(2) }}</strong> <span :class="change.cls">{{ change.text }}</span><small>{{ quoteTime(quote.as_of).slice(11) }}</small></template><span v-else>{{ pricing?'读取中…':'缺当日行情' }}</span></div>
          <template v-if="row.selection">
            <div class="plan"><b>精选</b>{{ namedText(row.selection.reason || '未记录精选依据') }}</div>
            <div class="plan"><b>介入</b>{{ namedText(row.selection.condition || '未记录介入条件') }}</div>
            <div class="plan risk"><b>风险</b><span v-if="warning" class="alert">{{ warning }}</span>{{ namedText(row.selection.risk || '未记录风险') }}</div>
          </template>
          <template v-else>
          <div class="origin"><template v-if="view">{{ view.source.split(' · ')[0] }}<small>{{ row.views.length>1 ? `${row.views.length} 份观点 · ` : '' }}{{ view.applies && view.applies<day?'历史计划':view.entry?.status || '仅观察' }}</small></template><span v-else>每日复核{{ row.daily?'已开启':'未开启' }}</span>
            <small v-if="view?.score">推荐度 {{ view.score }}/100</small><small v-if="originalRatio(view?.entry)">原盈亏比 {{ originalRatio(view?.entry) }}（未扣费）</small>
          </div>
          <div v-if="!row.watchId" class="plan"><b>入场</b>{{ view?.entry?.condition || '条件未记录' }}</div>
          <div v-if="!row.watchId" class="plan risk"><b>风险</b><span v-if="warning" class="alert">{{ warning }}</span><span v-if="view?.entry?.stop_price">止损 {{ view?.entry?.stop_price?.toFixed(2) }} 元 · </span>{{ view?.risk || '失效条件未记录' }}</div>
          <template v-else><div class="plan"><b>备注</b>{{ row.note || '暂无备注' }}</div>
             <div class="plan"><b>近 60 日</b><span :class="changeCell(row.change60).cls">{{ changeCell(row.change60).text }}</span></div></template>
          </template>
          <button type="button" class="toggle" :aria-expanded="open===row.code" :aria-label="`${row.name}研究依据`" @click="open=open===row.code?'':row.code">{{ open===row.code?'收起':'依据' }} {{ open===row.code?'−':'+' }}</button>
        </div>
        <div v-if="open===row.code" class="detail">
          <p v-if="row.watchId && historyState" role="status">{{ historyState }}</p>
          <div v-for="(v,i) in row.watchId?history:row.views" :key="i" class="opinion">
            <strong>{{ v.source }} · {{ v.date }}</strong> <span v-if="v.applies">适用 {{ v.applies }}</span>
            <RouterLink v-if="v.link" :to="v.link">查看详情 →</RouterLink>
            <p>{{ v.reason || '原报告未提供理由' }}</p>
            <p v-if="v.entry?.condition">入场 · {{ v.entry.condition }}</p>
            <p v-if="v.risk">失效 · {{ v.risk }}</p><p v-if="v.counter?.length">反证 · {{ v.counter.join(' · ') }}</p>
            <p v-if="v.entry?.target_price && v.entry.target_evidence">压力 {{ v.entry.target_price }} 元 · {{ v.entry.target_evidence }}</p>
            <small>原推荐度 {{ v.score ? `${v.score}/100`:'未提供' }} · 原盈亏比 {{ originalRatio(v.entry) ? `${originalRatio(v.entry)}（未扣费）`:'缺核算依据' }}</small>
          </div>
        </div>
      </article>
      <button v-if="limit<rows.length" class="btn small more" type="button" @click="limit+=5">查看更多（{{ limit }}/{{ rows.length }}）</button>
    </template>
  </section>
</template>

<style scoped>
.home-stocks{min-width:0;overflow-wrap:anywhere;font-size:13px;font-variant-numeric:tabular-nums;line-height:1.55;color:var(--hs-text-secondary)}
header,.switches{display:flex;align-items:center;gap:12px;flex-wrap:wrap}
h2{margin:0;font-size:16px}h2,strong{color:var(--hs-text-primary)}
a,.toggle{color:var(--hs-accent-text);font-size:12px}header a{margin-left:auto}
.switches{background:var(--hs-bg-inset);border-radius:7px;padding:3px;gap:2px}
button{font:inherit;background:none;border:0;cursor:pointer;padding:5px 9px;color:inherit;border-radius:5px}
button[aria-pressed=true]{background:var(--hs-accent-soft);color:var(--hs-accent-text);font-weight:600}
small,.caption,.labels{font-size:12px;color:var(--hs-text-secondary)}small,.alert{display:block}
p{margin:6px 0}.caption{margin:10px 0}.alert,.risk b,[role=alert]{color:var(--hs-status-warn)}
.line{display:grid;grid-template-columns:1fr 1fr 1fr 2.3fr 2fr 54px;align-items:center;gap:12px;padding:10px 8px}
.rank{display:inline-block;color:var(--hs-accent-text);background:var(--hs-accent-soft);padding:0 5px;margin-right:5px;border-radius:4px}
@media(min-width:961px){.line.reviewed{grid-template-columns:1.2fr 1fr 1.9fr 1.9fr 1.6fr 54px}}
.labels,.detail{background:var(--hs-bg-inset);border-radius:6px}.labels{padding-block:6px}
article+article,.opinion+.opinion{border-top:1px solid var(--hs-border-subtle)}
.price strong,.price span{display:block;white-space:nowrap}.price strong{font-size:15px}.toggle{padding:6px 0}.toggle:hover,a:hover{text-decoration:underline}
.plan b{display:none}.detail{padding:4px 14px;margin-bottom:10px}.opinion{padding:10px 0}.opinion a{margin-left:10px}.more{margin-top:10px}
@media(max-width:960px){.line{grid-template-columns:1fr 1fr auto;gap:6px;padding:12px 0}.labels{display:none}.price{text-align:right}.toggle{grid-column:3;grid-row:1;padding:8px}.origin,.plan{grid-column:1/-1}.origin small{display:inline;margin-left:8px}.plan b{display:inline-block;margin-right:6px}.switches{order:3;width:100%;justify-content:space-evenly}.switches button{flex:1;white-space:nowrap;padding:7px 3px}}
</style>
