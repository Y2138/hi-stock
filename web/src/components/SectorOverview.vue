<script setup lang="ts">
import {computed,ref,watch,onBeforeUnmount} from 'vue';
import {apiClient} from '../api/client';
import {namedText} from '../utils/instrument-names';
import {openMarketDrawer} from '../utils/market-drawer';
import {quoteTime} from '../api/manual-research';
import {signedPct,type Pulse} from '../utils/home-market';
import {dayQuotes,originalRatio,type StockQuote} from '../utils/home-stocks';
import {referencePrice,summarizeSector,type SectorSource} from '../utils/sector-overview';
import {shanghaiClock} from '../utils/analysis-format';
import RecomputedFacts from './RecomputedFacts.vue';
import { studyFor } from '../utils/market-report';
const props=defineProps<{branches:SectorSource[];run:string;applies:string;produced:string;readonlyPlan?:boolean;live?:boolean}>();
const emit=defineEmits<{source:[id:string]}>();
const summary=computed(()=>summarizeSector(props.branches));
const board=ref(''),allBoards=ref(false),allStocks=ref(false);
const filter=ref<'shortlisted'|'all'|'shared'|'disputed'>('all');
watch(()=>[props.run,summary.value.hasShortlist],()=>{
  filter.value=summary.value.hasShortlist?'shortlisted':'all';
},{immediate:true});
const selected=computed(()=>summary.value.boards.find(b=>b.code===board.value));
const consensus=computed(()=>summary.value.stocks.filter(s=>s.branches.size>1));
const disputed=computed(()=>summary.value.stocks.filter(s=>s.disputed));
const matches=computed(()=>summary.value.stocks.filter(s=>(!selected.value||selected.value.stocks.has(s.code))&&
  (filter.value==='all'||(filter.value==='shortlisted'?s.shortlistedBranches.size>0:filter.value==='shared'?s.branches.size>1:s.disputed))));
const visible=computed(()=>allStocks.value||selected.value?matches.value:matches.value.slice(0,4));
const quotes=ref(new Map<string,StockQuote>()), pulse=ref<Pulse|null>(null),busy=ref(false),failed=ref(false);
const moves=computed(()=>new Map([...(pulse.value?.industries??[]),...(pulse.value?.concepts??[])].map(b=>[b.code,b.change_pct])));
const codes=computed(()=>summary.value.stocks.map(s=>s.code).join(','));
const at=computed(()=>pulse.value?.as_of?quoteTime(pulse.value.as_of).slice(5,16):'');
const quoteDay=ref('');
const opportunities=ref<HTMLElement>();
const title=computed(()=>{
  if(props.readonlyPlan)return '本日正式计划';
  if(props.live)return '已完成派别预览';
  const top=summary.value.boards[0];
  return top && top.views.size>1?`${top.name} · ${top.views.size} 派关注`:'板块与候选总览';
});
function focusStocks(){
  opportunities.value?.focus({preventScroll:true});
  opportunities.value?.scrollIntoView({block:'start'});
}
let seq=0;
async function read(){
  const id=++seq;
  const clock=shanghaiClock(new Date());
  const day=props.applies && (props.applies<clock.date || props.applies===clock.date && clock.minutes>=570)?props.applies:props.produced;
  if(day!==quoteDay.value){pulse.value=null;quotes.value=new Map()}
  quoteDay.value=day;
  busy.value=false;failed.value=false;
  if(!day||day>clock.date||props.live||day===clock.date&&clock.minutes<570)return;
  busy.value=true;
  const [p,q]=await Promise.all([
    apiClient.get<Pulse>(`/api/workbench/home/pulse?date=${day}`),
    codes.value?apiClient.get<{items:StockQuote[]}>(`/api/workbench/home/quotes?date=${day}&codes=${encodeURIComponent(codes.value)}`):null
  ]);
  if(id!==seq)return;
  busy.value=false;failed.value=!p.ok||q?.ok===false;
  pulse.value=p.ok&&p.data.date===day?p.data:null;
  quotes.value=q?.ok?dayQuotes(q.data.items??[],day):new Map();
}
watch(()=>[props.run,props.applies,codes.value,props.live],()=>{
  pulse.value=null;quotes.value=new Map();void read();
},{immediate:true});
const timer=setInterval(()=>{
  const t=shanghaiClock(new Date());
  if(!document.hidden&&!busy.value&&props.applies===t.date&&t.minutes>=570&&t.minutes<=901)void read();
},60000);
onBeforeUnmount(()=>{seq++;clearInterval(timer)});
function choose(code:string){board.value=code;filter.value='all';allStocks.value=false}
function tone(v?:number|null){return v==null||v===0?'':v>0?'gain':'loss'}
function entry(v?:string|null){return v?namedText(v):'未记录'}
</script>
<template>
<section class="sector-overview" aria-label="板块与候选总览">
  <header class="summary-head">
    <div><h2>{{title}}</h2>
      <span v-if="readonlyPlan" class="meta num">{{produced}} 产出 · #{{run}} · 适用 {{applies}}</span>
      <button v-if="consensus.length" class="focus-list" @click="choose('');filter='shared';focusStocks()">多派关注　{{consensus.map(s=>s.name).join('、')}} ↓</button>
    </div>
    <div class="numbers num"><span><b>{{summary.completed}}/{{branches.length}}</b> 派完成</span><span><b>{{summary.boards.length}}</b> 个方向</span><span v-if="summary.hasShortlist"><b>{{summary.shortlisted}}</b> 只精选</span><span><b>{{summary.stocks.length}}</b> 只{{summary.hasShortlist?'初选':'候选'}}</span><span><b>{{consensus.length}}</b> 只多派关注</span></div>
  </header>
  <div class="hint"><span v-if="at">{{at}} {{quoteDay===applies?'适用日':'分析日'}}行情对照 · </span><span v-else-if="busy">正在核对行情 · </span><span v-else-if="applies && !live">暂无可核行情 · </span>按关注派别数排序，介入与失效条件保留各派原判断。<button v-if="failed" class="link" @click="read">行情读取失败，重试</button></div>
  <div class="layout">
    <section class="directions">
      <header><h3>关注方向</h3><button type="button" class="link" @click="choose('')" :aria-pressed="!board">全部方向</button></header>
      <div class="rank meta"><span>板块</span><span>派别</span><span>候选</span><span>{{quoteDay.slice(5)}} 涨跌</span></div>
      <button v-for="b in summary.boards.slice(0,allBoards?undefined:6)" :key="b.code" class="rank num" :aria-pressed="board===b.code" @click="choose(board===b.code?'':b.code)">
        <strong>{{b.name}}</strong><span :class="{multiple:b.views.size>1}">{{b.views.size}} 派</span><span>{{b.stocks.size}} 只</span><b :class="tone(moves.get(b.code))">{{signedPct(moves.get(b.code))}}</b>
      </button>
      <button v-if="summary.boards.length>6" class="link all" :aria-expanded="allBoards" @click="allBoards=!allBoards">{{allBoards?'收起方向 ↑':`展开全部 ${summary.boards.length} 个方向 ↓`}}</button>
      <p v-if="!summary.boards.length" class="meta">暂无已提交的板块方向</p>
      <div v-if="selected" class="reason" :key="selected.code">
        <button class="link" @click="openMarketDrawer({code:selected.code,name:selected.name,kind:'board'})">{{selected.name}} 行情 ↗</button>
        <details v-for="v in selected.views.values()" :key="v.id"><summary>{{v.name}} · 关注理由</summary><p>{{entry(v.reason)}}</p><button class="link" @click="emit('source',v.id)">查看该派原文 →</button></details>
      </div>
    </section>
    <section ref="opportunities" class="opportunities" tabindex="-1">
      <header><h3>{{selected?.name||'重点个股'}} <span class="meta">{{matches.length}} 只</span></h3>
        <button v-if="selected" class="link" @click="choose('')">清除筛选 ×</button>
        <div v-else class="switch" role="group" aria-label="候选范围">
          <button v-if="summary.hasShortlist" :aria-pressed="filter==='shortlisted'" @click="filter='shortlisted'">各派精选 {{summary.shortlisted}}</button>
          <button :aria-pressed="filter==='all'" @click="filter='all'">{{summary.hasShortlist?'全部初选':'全部'}}</button>
          <button :aria-pressed="filter==='shared'" @click="filter='shared'">多派关注</button>
          <button :aria-pressed="filter==='disputed'" @click="filter='disputed'">有分歧 {{disputed.length}}</button>
        </div>
      </header>
      <div v-if="!matches.length" class="meta empty">{{selected?'该方向没有已提交的个股候选，可展开派别理由。':filter==='shortlisted'?'各派完成初选对比后，本次暂无精选标的，可切到「全部初选」查看淘汰依据。':filter==='shared'?'本批暂无多派同时关注的个股。':filter==='disputed'?'没有同时记录提名和明确反对的股票。未提名不代表反对。':'本批暂无已提交的个股候选。'}}</div>
      <article v-for="s in visible" :key="run+s.code+board" class="stock">
        <div class="line"><button class="name" @click="openMarketDrawer({code:s.code,name:s.name,kind:'stock'})">{{s.name}} <small>{{s.code}} ↗</small></button>
          <span :class="s.branches.size>1?'multiple':'meta'">{{s.branches.size}} / {{summary.completed}} 个已完成流派提名</span>
          <span v-if="quotes.get(s.code)" class="quote num"><small>{{quoteTime(quotes.get(s.code)?.as_of).slice(5,16)}}</small> {{quotes.get(s.code)?.price.toFixed(2)}} <b :class="tone(quotes.get(s.code)?.change_pct)">{{signedPct(quotes.get(s.code)?.change_pct)}}</b></span>
        </div>
        <div class="view" v-for="v in s.views" :key="v.id+v.board">
          <div class="line"><button class="source" @click="emit('source',v.id)">{{v.name}} ↗</button><span v-if="v.shortlistRank && v.shortlistRank>0" class="multiple num">本派精选 #{{v.shortlistRank}}</span><span v-else-if="v.shortlistRank===0" class="meta">初选未入选</span><span class="meta">{{v.board}}</span><span class="meta" v-if="referencePrice(v.pick)">原价 {{referencePrice(v.pick)}}</span><b v-if="originalRatio(v.pick.entry)" class="rr">原盈亏比 {{originalRatio(v.pick.entry)}}（未扣费）</b></div>
          <p class="rule"><b>介入</b><span>{{entry(v.pick.shortlist_item?.condition||v.pick.entry?.condition)}}</span></p>
          <p class="rule risk"><b>失效</b><span>{{entry(v.pick.shortlist_item?.risk||v.pick.entry?.invalidation||v.pick.invalidation)}}</span></p>
          <RecomputedFacts :label="v.name" :items="v.pick.recomputed" :impact="v.pick.case_impact"
            :study="studyFor(v.pick.study, s.code, '个股前复权日线')" />
          <details><summary>入选依据 · {{v.pick.counter_evidence?.length ? `本派反证 ${v.pick.counter_evidence.length} 条` : '本派未记录反证'}}</summary>
            <p v-if="v.pick.shortlist_item?.reason">派内对比 · {{entry(v.pick.shortlist_item.reason)}}</p>
            <p v-if="v.pick.entry?.target_price && v.pick.entry.target_evidence">压力 {{v.pick.entry.target_price.toFixed(2)}} 元 · {{v.pick.entry.target_evidence}}</p>
            <p v-if="v.pick.entry?.stop_price">原止损 {{v.pick.entry.stop_price.toFixed(2)}} 元</p>
            <p>{{entry(v.pick.reason)}}</p><p v-for="c in v.pick.counter_evidence" :key="c">本派反证 · {{entry(c)}}</p>
          </details>
        </div>
        <div v-for="o in s.opinions.values()" :key="o.id" class="view">
          <button type="button" class="source" @click="emit('source',o.id)">{{o.name}} ↗</button>
          <p class="rule" :class="{risk:o.decision==='oppose'}"><b>{{o.decision==='oppose'?'反对':'待核'}}</b><span>{{o.decision==='oppose'?'反对当前介入':'证据不足'}} · {{entry(o.reason)}}</span></p>
        </div>
        <details v-if="s.branches.size + s.opinions.size < branches.length" class="meta">
          <summary>其他流派 · 未提名不代表反对</summary>
          <p v-for="b in branches.filter(b => !s.branches.has(b.branch_id) && !s.opinions.has(b.branch_id))" :key="b.branch_id">{{b.agent_name || `Agent #${b.agent_id}`}} · {{b.completed ? '未提名，未记录对该股的判断' : '本轮未完成'}}</p>
        </details>
      </article>
      <button class="link all" v-if="matches.length>4 && !selected" :aria-expanded="allStocks" @click="allStocks=!allStocks">{{allStocks?'收起候选 ↑':`查看全部 ${matches.length} 只候选 ↓`}}</button>
    </section>
  </div>
</section>
</template>
<style scoped>
.sector-overview{margin:14px 0 18px;font-size:13px;overflow-wrap:anywhere;line-height:1.55}.summary-head,header,.numbers,.line,.switch{display:flex;align-items:center;gap:6px 12px;flex-wrap:wrap}header{justify-content:space-between}h2,h3,p{margin:0}h2{font-size:17px}h3,.name{font-size:15px;font-weight:650}.summary-head{padding:12px 16px;background:var(--hs-accent-soft);border:1px solid var(--hs-accent-border);border-radius:var(--hs-radius-panel)}.meta,small,.hint{font-size:12px;color:var(--hs-text-secondary);font-weight:400}.hint{margin:9px 0}.numbers{gap:16px}.numbers b{display:block;font-size:21px;line-height:1.2;color:var(--hs-accent-text)}.numbers span{font-size:12px}.layout{display:grid;grid-template-columns:minmax(0,2fr) minmax(0,3fr);align-items:start;gap:16px}.layout>section{border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-panel);padding:14px;min-width:0}button{border:0;background:none;color:inherit;padding:0;font:inherit;text-align:left;cursor:pointer}button:hover,summary:hover{color:var(--hs-accent-text)}.link,.source,.rr{color:var(--hs-accent-text)}.rank{display:grid;width:100%;grid-template-columns:minmax(0,1fr) 48px 46px 64px;gap:6px;align-items:center;text-align:right;padding:8px 5px;border-bottom:1px solid var(--hs-border-subtle)}button.rank{min-height:46px}.rank>*:first-child{text-align:left}.multiple{font-size:12px;font-weight:600;color:var(--hs-accent-text);background:var(--hs-accent-soft);border-radius:5px;padding:2px 5px;text-align:center}.rank[aria-pressed=true],.rank:hover,.switch{background:var(--hs-bg-inset)}.rank[aria-pressed=true]{box-shadow:inset 3px 0 var(--hs-accent)}.gain{color:var(--hs-market-up)}.loss{color:var(--hs-market-down)}.all{margin-top:10px}.switch{gap:0;padding:3px;border-radius:7px}.switch button{padding:3px 9px;border-radius:5px}.switch button[aria-pressed=true]{color:var(--hs-accent-text);background:var(--hs-accent-soft);font-weight:600}.stock,.reason{margin-top:10px;padding-top:10px;border-top:1px solid var(--hs-border-subtle)}.quote{margin-left:auto;font-weight:600}.view{margin-top:6px}.view+.view{border-top:1px dashed var(--hs-border-subtle);padding-top:6px}.line{gap:3px 8px}.line .name{font-size:15px;font-weight:650}.source{font-weight:600}.rule{display:grid;grid-template-columns:32px 1fr;margin:3px 0}.rule b{color:var(--hs-accent-text)}summary{cursor:pointer;font-size:12px;color:var(--hs-text-secondary)}details p{margin:7px 0}.risk{color:var(--hs-status-danger)}.reason details,.empty{margin-top:10px}
@media(max-width:960px){.layout{grid-template-columns:minmax(0,1fr)}.numbers{gap:10px;justify-content:space-between;flex:1 0 100%}.numbers b{font-size:18px}.summary-head,.layout>section{padding:10px}.rank{grid-template-columns:minmax(0,1fr) 39px 37px 56px;gap:4px}.multiple{padding:1px 3px}.layout button,.layout summary{min-height:38px}.layout summary{line-height:38px}.layout .rank,.switch button{min-height:44px}.hint{line-height:1.55}.line{gap:4px}.quote{font-size:12px}.quote small{display:block;text-align:right}}
.view .rule.risk{color:var(--hs-text-secondary);font-size:12px}.view .rule.risk b{color:var(--hs-status-danger)}
.summary-head .focus-list{display:block;color:var(--hs-accent-text);font-weight:600;margin-top:3px}.opportunities{scroll-margin-top:68px}.rank{grid-template-columns:minmax(0,1fr) 46px 44px 82px}.stock .line .quote{font-size:14px}.rank.meta{align-items:end}.directions .all{margin-bottom:3px}.opportunities .view{padding-left:8px;border-left:2px solid var(--hs-border-subtle)}
@media(max-width:960px){.rank{grid-template-columns:minmax(0,1fr) 39px 34px 69px}.rank.meta{font-size:11px}.summary-head .focus-list{min-height:34px}.stock .quote{width:100%;margin-left:0}.stock .quote small{display:inline}.opportunities{scroll-margin-top:64px}}
</style>
