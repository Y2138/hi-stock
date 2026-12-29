<script setup lang="ts">
import {computed,ref,watch} from 'vue';
import {apiClient} from '../api/client';
import {boardLeaders,signedPct,type Pulse} from '../utils/home-market';
import {openTaskRunDrawer} from '../utils/task-run-drawer';
interface Pick {board_code:string;name:string;reason:string}
interface Branch {agent_name:string;boards:Pick[];completed:boolean;shortlist?:{items:{code:string;rank:number}[]}|null}
const props=defineProps<{pulse:Pulse|null;day:string;run:string;produced:string;applies:string;message:string;loading:boolean;refreshKey:number}>();
const tab=ref('领涨行业'),branches=ref<Branch[]>([]),failed=ref(false),busy=ref(false),count=ref(0),formal=ref(false);
const reviewStatus=ref(''),branchShortlisted=ref(false);
const pickLabel=computed(()=>reviewStatus.value==='complete'?`精选 ${count.value} 只`:reviewStatus.value?'复核未完成':branchShortlisted.value?`各派精选 ${count.value} 只`:`${count.value} 只候选`);
const emit=defineEmits<{highlight:[string];pickLabel:[string]}>();
let seq=0;
async function load(){
  const id=++seq;branches.value=[];failed.value=false;count.value=0;busy.value=!!props.run;reviewStatus.value='';branchShortlisted.value=false;emit('pickLabel','');
  if(!props.run)return;
  const res=await apiClient.get<{branches:Branch[];run:{formal:boolean;target_date:string};candidates:{instrument_code:string}[];review?:{status:string;items:{rank:number}[]}}>(`/api/workbench/analysis/sector/runs/${props.run}`);
  if(id!==seq)return;
  busy.value=false;
  if(!res.ok||res.data.run.target_date!==props.produced){failed.value=true;return}
  branches.value=res.data.branches??[];formal.value=res.data.run.formal;
  reviewStatus.value=res.data.review?.status??'';
  if (res.data.review) {
    count.value=(res.data.review.items??[]).filter(i=>i.rank>0).length;
  } else if (branches.value.some(b=>b.completed && Boolean(b.shortlist))) {
    branchShortlisted.value=true;
    const picked=new Set<string>();
    for (const b of branches.value) {
      if (!b.completed || !b.shortlist) continue;
      for (const item of b.shortlist.items ?? []) if (item.rank > 0) picked.add(item.code);
    }
    count.value=picked.size;
  } else {
    count.value=new Set(res.data.candidates?.map(c=>c.instrument_code)).size;
  }
  emit('pickLabel',pickLabel.value);
}
watch(()=>[props.run,props.refreshKey],load,{immediate:true});
const picks=computed(()=>{
  const map=new Map<string,{name:string;code:string;views:{agent:string;reason:string}[]}>();
  for(const b of branches.value) for(const p of b.boards??[]){
    const item=map.get(p.board_code)??{name:p.name,code:p.board_code,views:[]};
    if(!item.views.some(v=>v.agent===b.agent_name))item.views.push({agent:b.agent_name,reason:p.reason});
    map.set(p.board_code,item);
  }
  return map;
});
const moves=computed(()=>new Map([...(props.pulse?.industries??[]),...(props.pulse?.concepts??[])].map(b=>[b.code,b])));
const groups=computed(()=>[...picks.value.values()].map(b=>({...b,pct:moves.value.get(b.code)?.change_pct})).sort((a,b)=>b.views.length-a.views.length||(b.pct??-Infinity)-(a.pct??-Infinity)));
const leaders=computed(()=>boardLeaders(props.pulse,tab.value));
const maxMove=computed(()=>Math.max(...leaders.value.map(b=>Math.abs(b.change_pct??0)),0.01));
const expanded=ref(false);
watch(groups,rows=>{const g=rows[0];emit('highlight',g?`${g.name} · ${g.views.length} 派关注`:'')},{immediate:true});
watch(()=>props.run,()=>expanded.value=false);
</script>
<template>
<div class="boards">
<section class="card">
  <header><h2>板块强弱</h2><RouterLink :to="{path:'/structure',query:{date:day}}">市场结构 →</RouterLink></header>
  <nav aria-label="板块排行"><button v-for="t in ['领涨行业','领跌行业','热门概念']" :key="t" :aria-pressed="t===tab" @click="tab=t">{{t}}</button></nav>
  <template v-if="leaders.length">
    <div class="rank muted"><span>板块</span><span>{{pulse?.board_basis==='equal_weight'?'等权涨跌':'涨跌幅'}}</span><span>上涨 / 成分</span><span>涨停</span></div>
    <div class="rank num" v-for="b in leaders" :key="b.code"><span>{{b.name}} <small v-if="picks.has(b.code)">入选</small></span><span class="bar" :class="b.change_pct!>0?'up':'down'"><i :style="{width:Math.abs(b.change_pct??0)*100/maxMove+'%'}"></i>{{signedPct(b.change_pct)}}</span><span>{{b.up??'—'}} / {{b.total??'—'}}</span><span>{{b.limit_up??'—'}}</span></div>
  </template>
  <p v-else class="muted">{{loading?'正在读取板块行情…':`暂无可核的${tab}数据`}}</p>
</section>
<section class="card" data-testid="home-sector">
  <header><h2>{{applies>day?'下个交易日关注':'研究关注方向'}}</h2><button v-if="run" class="link" @click="openTaskRunDrawer({runId:run,kind:'agent'})">#{{run}}</button><RouterLink :to="{path:'/sectors',query:{date:produced||day,run:run||undefined}}">板块分析 →</RouterLink></header>
  <p v-if="busy" class="muted">正在读取研究分支…</p><p v-else-if="failed">分支读取失败 <button class="btn small" @click="load">重试</button></p>
  <template v-else-if="branches.length">
    <p class="muted">{{formal?'正式':'非正式'}} · 适用 {{applies}} · {{branches.filter(b=>b.completed).length}}/{{branches.length}} 派完成 · {{pickLabel}}</p>
    <div class="pick muted"><span>方向</span><span>研究覆盖</span><span>{{day.slice(5)}} {{pulse?.board_basis==='equal_weight'?'等权涨跌':'涨跌'}}</span></div>
    <details v-for="g in groups.slice(0,expanded?undefined:5)" :key="g.code">
      <summary class="pick"><span>› {{g.name}}</span><span :class="{shared:g.views.length>1}">{{g.views.length>1?`${g.views.length} 派共同关注`:g.views[0]?.agent}}</span><b class="num" :class="(g.pct??0)>0?'up':(g.pct??0)<0?'down':''">{{signedPct(g.pct)}}</b></summary>
      <p v-for="v in g.views" :key="v.agent"><b>{{v.agent}}</b> · {{v.reason||'未记录理由'}}</p>
    </details>
    <button v-if="groups.length>5" class="link all" :aria-expanded="expanded" @click="expanded=!expanded">{{expanded?'收起':`全部 ${groups.length} 个方向`}} {{expanded?'↑':'↓'}}</button>
    <p v-if="!groups.length" class="muted">暂无入选板块</p>
  </template>
  <p v-else class="muted">{{message||'暂无适用的板块结论'}}</p>
</section>
</div>
</template>
<style scoped>
.boards{display:grid;grid-template-columns:minmax(0,1.15fr) minmax(0,1fr);gap:14px;align-items:start}.card{min-width:0;padding:14px 16px;font-size:13px;overflow-wrap:anywhere}header,nav{display:flex;align-items:center;gap:8px;flex-wrap:wrap}h2{font-size:16px;margin:0}a,.link,small,.shared{color:var(--hs-accent-text)}a{margin-left:auto}button{background:none;border:0;cursor:pointer;color:inherit;padding:0;font:inherit}nav{margin:9px 0;gap:4px}nav button{padding:5px 10px;border-radius:var(--hs-radius-inset);color:var(--hs-text-secondary)}nav button[aria-pressed=true],small{background:var(--hs-accent-soft);color:var(--hs-accent-text);font-weight:600}small{padding:2px 4px;border-radius:4px}.pick,.rank{display:grid;align-items:center;gap:6px;min-height:36px;text-align:right;grid-template-columns:1.15fr 1fr 82px 42px;border-top:1px solid var(--hs-border-subtle)}.pick{grid-template-columns:1fr 1.2fr 84px}.pick span:first-child,.rank span:first-child{text-align:left;font-weight:600}.muted{font-size:12px;font-weight:400}.pick.muted,.rank.muted{min-height:28px;border:none}summary{cursor:pointer;list-style:none}summary:hover{background:var(--hs-bg-inset)}.all{margin-top:6px}.bar{position:relative;font-weight:600;padding:2px 6px}.bar i{position:absolute;right:0;top:0;height:100%;background:currentColor;opacity:.1;border-radius:3px}.up{color:var(--hs-market-up)}.down{color:var(--hs-market-down)}details p{line-height:1.65;color:var(--hs-text-secondary)}
@media(max-width:950px){.boards{grid-template-columns:minmax(0,1fr)}}@media(max-width:767px){.card{padding:12px}.rank{grid-template-columns:1fr 66px 70px 30px}.pick{grid-template-columns:1fr 1.2fr 70px}button,summary.pick{min-height:44px}nav button{padding:4px 8px}}
</style>
