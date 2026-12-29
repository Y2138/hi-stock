<script setup lang="ts">
import {computed, nextTick, onBeforeUnmount, ref, watch} from 'vue';
import {apiClient} from '../api/client';
import {quoteTime} from '../api/manual-research';
import {PRIMARY_INDICES} from '../utils/briefing';
import {openMarketDrawer} from '../utils/market-drawer';
import {recordedText} from '../utils/instrument-names';
import {formatEvidenceList, shanghaiClock} from '../utils/analysis-format';
import {signedPct} from '../utils/home-market';
import {mainScenario,studyFor,type MarketReport,type ScenarioView} from '../utils/market-report';
import RecomputedFacts from './RecomputedFacts.vue';
const props=defineProps<{report:MarketReport;code:string;asOf:string|null;unpublished:boolean}>();
const emit=defineEmits<{'update:code':[value:string]}>();
import {chartDay,marketPath,referenceLevels,type PathPoint} from '../utils/market-path';
interface Actual {code:string;bar_date:string;price:number|null;change_pct:number|null;price_source:string;as_of:string;segments:PathPoint[][];freq?:string}
const actual=ref<Actual[]>([]), quoteError=ref(false), pending=ref(false);
const names:Record<string,string>={base:'基准',bull:'偏强',bear:'偏弱'};
const target=computed(()=>props.report.for_date);
const clock=ref(shanghaiClock(new Date()));
const dayShown=computed(()=>chartDay(props.report,clock.value));
const baseline=computed(()=>!!dayShown.value && dayShown.value!==target.value);
let seq=0;
async function readActual(){
  const id=++seq,day=dayShown.value;
  const today=shanghaiClock(new Date()).date;
  quoteError.value=false;pending.value=false;
  if(!day||day>today||props.unpublished)return;
  pending.value=true;
  const res=await apiClient.get<{indices:Actual[]}>(day===today?'/api/workbench/home/indices':`/api/workbench/home/briefing?date=${day}`);
  if(id!==seq)return;
  pending.value=false;quoteError.value=!res.ok;
  actual.value=res.ok?res.data.indices.filter(q=>q.bar_date===day&&q.price!=null&&['quote','intraday','close'].includes(q.price_source)):[];
}
watch([()=>props.report.run_id,dayShown,()=>props.unpublished],()=>{actual.value=[];void readActual()},{immediate:true});
function refreshChart(){
  if(document.hidden)return;
  const previous=dayShown.value;
  clock.value=shanghaiClock(new Date());
  const {date,minutes}=clock.value;
  if(previous===dayShown.value&&!pending.value&&target.value===date&&minutes>=570&&minutes<=901)void readActual();
}
const tick=setInterval(refreshChart,60000);
document.addEventListener('visibilitychange',refreshChart);
onBeforeUnmount(()=>{clearInterval(tick);document.removeEventListener('visibilitychange',refreshChart);seq++});
const cards=computed(()=>PRIMARY_INDICES.map(meta=>{
  const index=props.report.indices?.find(i=>i.index_code===meta.code);
  const fact=props.report.facts?.find(f=>f.code===meta.code);
  const quote=actual.value.find(q=>q.code===meta.code);
  const main=mainScenario(index?.scenarios);
  return {meta,index,fact,quote,main,j:index?.judgement,mini:marketPath(quote?.segments??[])};
}));
const focus=computed(()=>cards.value.find(c=>c.meta.code===props.code));
const panel=ref<HTMLElement>();
function select(code:string,scroll=false){
  emit('update:code',code);
  if(scroll)void nextTick(()=>{panel.value?.focus({preventScroll:true});panel.value?.scrollIntoView({block:'start'})});
}
function explain(value:unknown){
  const source=props.report.plan_date || (props.asOf?quoteTime(props.asOf).slice(0,10):'');
  const t=source?`${source.slice(5)} `:'基准日';
  const d=target.value?`${target.value.slice(5)} `:'适用日';
  return recordedText(value,'').replace(/postclose:run:(\d+)/g,'盘后预期 #$1').replace(/preopen:run:(\d+)/g,'盘前调整 #$1')
    .replace(/news:(?:jin10:)?(\d+)/g,'消息 #$1').replace(/fund:margin_balance:(SH|SZ):(\d{4}-\d{2}-\d{2})/g,(_,m,d)=>`${m==='SH'?'沪市':'深市'} ${d} 融资余额`)
    .replace(/T\.prev_close/g,t+'前收').replace(/T\.close/g,t+'收盘')
    .replace(/(?<![a-zA-Z])T\s*(?:日|(?=前收|收盘|高|低|开|收|首|尾|同段))/g,t)
    .replace(/(?<![a-zA-Z])D\s*(?:日|(?=前收|收盘|高|低|开|收|首|尾|同段))/g,d);
}
function trigger(s:ScenarioView){return explain(s.b_point?.trigger||s.b_point?.missing||s.b_point?.state||'未记录介入条件')}
function stamp(q:Actual){return q.price_source==='close'?`${q.bar_date.slice(5)} 收盘`:`${quoteTime(q.as_of).slice(5,16)} 实际`}
function range(low:number,high:number){return low===high?low.toFixed(2):`${low.toFixed(2)}–${high.toFixed(2)}`}
const full=ref(false), cursor=ref<number>();
const levels=computed(()=>focus.value?.j?.levels?.length ? focus.value.j.levels : referenceLevels(focus.value?.fact,props.report.kind==='intraday'));
const chart=computed(()=>marketPath(focus.value?.quote?.segments??[],levels.value,full.value));
const active=computed(()=>chart.value?.points.at(cursor.value??-1));
watch([()=>props.code,()=>props.report.run_id,dayShown],()=>{full.value=false;cursor.value=undefined});
function inspectPoint(event:PointerEvent){
  const rect=(event.currentTarget as HTMLElement).getBoundingClientRect();
  const x=(event.clientX-rect.left)*240/rect.width;
  cursor.value=chart.value?.points.reduce((best,p,i,a)=>Math.abs(p.x-x)<Math.abs(a[best]!.x-x)?i:best,0);
}
function stepPoint(delta:number){
  const last=(chart.value?.points.length??1)-1;
  cursor.value=Math.max(0,Math.min(last,(cursor.value??last)+delta));
}
</script>
<template>
  <div class="matrix" data-testid="run-indices">
    <article v-for="{meta,index,main,j,quote,fact,mini} in cards" :key="meta.code" class="card decision" :class="{selected:code===meta.code}">
      <header>
        <button class="name" :aria-label="`查看${meta.name}行情`" @click="openMarketDrawer({...meta,kind:'index'})">{{meta.name}} <small>{{meta.code}} ↗</small></button>
        <span v-if="index?.decision" class="change">{{index.decision==='adjust'?'盘前调整':'盘前维持'}}</span>
        <button v-if="index" class="more" @click="select(meta.code,true)">深入分析 ↓</button>
      </header>
      <div class="prices num">
        <div v-if="quote&&!baseline"><small>{{stamp(quote)}}</small><strong>{{quote.price?.toFixed(2)}}</strong> <b :class="(quote.change_pct??0)>0?'up':(quote.change_pct??0)<0?'down':''">{{signedPct(quote.change_pct)}}</b></div>
        <div v-if="fact?.close!=null"><small>{{report.kind==='intraday'?'原判断': '基准'}} {{(fact.date||report.plan_date||asOf && quoteTime(asOf).slice(0,10))?.slice(5)}}{{report.kind==='intraday'&&asOf?' '+quoteTime(asOf).slice(11,16):' 收盘'}}</small><strong>{{fact.close.toFixed(2)}}</strong><span v-if="!quote||baseline"> {{signedPct(fact.return_pct)}}</span></div>
        <svg v-if="quote && mini?.lines.length" viewBox="0 0 240 100" preserveAspectRatio="none" role="img" :aria-label="`${meta.name} ${quote.bar_date} 实际分时`"><path v-for="(path,k) in mini.lines" :key="k" :d="path" stroke="currentColor" stroke-width="1.4" fill="none" vector-effect="non-scaling-stroke"/></svg>
      </div>
      <template v-if="index && main">
        <div class="probabilities num"><span v-for="s in index.scenarios" :key="s.key" :class="{dominant:s.key===main.key}">{{names[s.key]||s.label}} <b>{{s.probability}}%</b></span></div>
        <p class="outlook">{{explain(index.opening_outlook||main.title||j?.outlook||main.path_hint)}}</p>
        <div v-if="j?.levels?.length" class="levels num"><span v-for="l in j.levels" :key="l.kind+l.low+l.high">{{l.kind}} <b>{{range(l.low,l.high)}}</b></span></div>
        <div class="rule"><b>B 点</b><span>{{trigger(main)}}</span></div>
        <div class="rule risk"><b>失效</b><span>{{explain(main.invalidation)}}</span></div>
      </template>
      <p v-else class="muted">{{unpublished?'本次尚未收到该指数的有效回执。':'原报告未记录该指数的情景。'}}</p>
    </article>
  </div>
  <p v-if="quoteError" role="alert">实际行情读取失败，原判断已保留。<button class="btn small" @click="readActual">重试</button></p>
  <section ref="panel" class="card deep" tabindex="-1" v-if="focus">
    <header><h2>{{focus.meta.name}} · 行情与推演</h2><div class="tabs"><button v-for="item in cards" :key="item.meta.code" :aria-pressed="item.meta.code===code" @click="select(item.meta.code)">{{item.meta.name}}</button></div></header>
    <template v-if="focus.index">
      <div class="comparison">
      <figure v-if="chart && active && focus.quote" class="path-chart num">
        <figcaption><b>{{focus.quote.bar_date}} {{baseline?'基准日实盘':'实际走势'}}</b> {{focus.quote.freq?.replace('m',' 分钟') || '分时'}} · {{chart.points.length}} 点
          <strong>{{active.at}}　{{active.price.toFixed(2)}}</strong>
          <button v-if="levels.length" :aria-pressed="full" @click="full=!full">{{full?'聚焦实际走势':'展开全部点位'}}</button>
        </figcaption>
        <p v-if="!focus.j?.levels?.length" class="reference-note">原报告未记录可核关键位。{{levels.length?`以下仅为 ${focus.fact?.date||report.plan_date||'原报告'} 基准行情参考。`:'缺少基准行情。'}}</p>
        <div v-if="chart.above.length" class="legend edge"><b>↑ 上方</b><span v-for="(b,k) in chart.above" :key="k" :data-kind="b.kind">{{b.kind}} {{range(b.low,b.high)}}</span></div>
        <div class="plot" tabindex="0" role="slider" :aria-label="`${focus.meta.name} 分时采样点`" :aria-valuemin="1" :aria-valuemax="chart.points.length" :aria-valuenow="(cursor??chart.points.length-1)+1" :aria-valuetext="`${active.at} ${active.price.toFixed(2)}`"
          @pointermove="inspectPoint" @pointerdown="inspectPoint" @pointerleave="($event.pointerType==='mouse')&&(cursor=undefined)" @keydown.left.prevent="stepPoint(-1)" @keydown.right.prevent="stepPoint(1)" @blur="cursor=undefined">
          <div v-for="tick in chart.ticks" :key="tick.pos" class="grid-line" :style="{top:tick.pos+'%'}"><span>{{tick.price.toFixed(2)}}</span></div>
          <div v-for="(b,k) in chart.bands" :key="k" class="band" :data-kind="b.kind" :style="{top:b.top+'%',height:(b.bottom-b.top)+'%'}"></div>
          <svg viewBox="0 0 240 100" preserveAspectRatio="none" aria-hidden="true">
            <path v-for="(path,k) in chart.lines" :key="k" :d="path" stroke="currentColor" stroke-width="2" fill="none" vector-effect="non-scaling-stroke"/>
          </svg>
          <i v-for="(p,k) in chart.points" :key="k" :class="{active:p===active}" :style="{left:p.x/2.4+'%',top:p.y+'%'}"></i>
        </div>
        <div class="axis"><span>09:30</span><span>11:30 / 13:00</span><span>15:00</span></div>
        <div v-if="chart.below.length" class="legend edge"><b>↓ 下方</b><span v-for="(b,k) in chart.below" :key="k" :data-kind="b.kind">{{b.kind}} {{range(b.low,b.high)}}</span></div>
        <div v-if="chart.bands.length" class="legend"><b>图中</b><span v-for="(b,k) in chart.bands" :key="k" :data-kind="b.kind">{{b.kind}} {{range(b.low,b.high)}}</span></div>
      </figure>
      <p v-else-if="pending" role="status">正在读取实际走势…</p>
      <p v-else class="muted">{{quoteError?'实际走势暂时无法加载':dayShown?`${dayShown} 暂无可用分时采样点`:target?`${target} 尚未开盘`:'缺少适用日期'}}</p>
      <div class="forecast">
      <h3>{{target||'适用日待核'}} · 模型判断</h3>
      <div v-if="focus.j" class="rationale">
        <p v-if="focus.j.outlook"><b>主要判断</b>　{{explain(focus.j.outlook)}}</p>
        <p v-if="focus.j.action"><b>操作思路</b>　{{explain(focus.j.action)}}</p>
        <p v-if="focus.j.risk"><b>主要风险</b>　{{explain(focus.j.risk)}}</p>
        <details v-if="focus.j.drivers?.length || focus.j.levels?.length" :key="`${report.run_id}:${focus.meta.code}`">
          <summary>判断依据<template v-if="focus.j.drivers?.length"> · {{focus.j.drivers.length}} 条</template><template v-if="focus.j.levels?.length"> · {{focus.j.levels.length}} 个关键位</template></summary>
          <ul v-if="focus.j.drivers?.length"><li v-for="d in focus.j.drivers" :key="d">{{explain(d)}}</li></ul>
          <p v-for="l in focus.j.levels" :key="l.kind+l.low+l.high"><b>{{l.kind}} {{range(l.low,l.high)}}</b>　{{explain(l.basis)}}</p>
        </details>
      </div>
      <p v-else-if="focus.index.trend_summary">{{explain(focus.index.trend_summary)}}</p>
      <p v-if="focus.index.adjust_reason"><b>盘前变化</b>　{{explain(focus.index.adjust_reason)}}</p>
      <RecomputedFacts :key="`research:${report.run_id}:${focus.meta.code}`" :label="focus.meta.name"
        :items="focus.index.recomputed" :impact="focus.index.case_impact"
        :study="studyFor(focus.index.study, focus.meta.code, '指数未复权日线')" />
      </div>
      </div>
      <h3 class="scenario-label">{{target||'适用日待核'}} · 三种走势假设</h3>
      <div class="paths">
        <article v-for="s in focus.index.scenarios" :key="s.key" :class="{primary:s.key===focus.main?.key}">
          <h3>{{names[s.key]||s.label}} · {{s.probability}}%</h3>
          <strong v-if="s.title">{{s.title}}</strong><p>{{explain(s.path_hint)}}</p>
          <p><b>B 点 · {{s.b_point?.state||'待核'}}</b><br>{{trigger(s)}}</p>
          <p><b>失效条件</b><br>{{explain(s.invalidation)}}</p>
        </article>
      </div>
      <details><summary>技术分析与引用依据</summary><p>{{explain(focus.index.trend_summary)}}</p><p>{{formatEvidenceList(focus.index.evidence_refs??[]).join(' · ')}}</p></details>
    </template>
    <p v-else>该指数暂无已提交的情景。</p>
  </section>
</template>
<style scoped>
.matrix,.paths{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px}.matrix .decision,.deep{margin:0;min-width:0;overflow-wrap:anywhere;padding:16px;font-size:14px;line-height:1.55}.matrix .selected{border-color:var(--hs-accent-border)}header,.tabs,.prices,.levels,.probabilities{display:flex;align-items:center;flex-wrap:wrap;gap:6px 10px}button{cursor:pointer;color:inherit;border:0;background:transparent;font:inherit;padding:0}.name,h2{font-size:17px;font-weight:650;margin:0}.name small,small{font-size:12px;color:var(--hs-text-secondary);font-weight:400}.more,.change,summary{color:var(--hs-accent-text);font-size:13px}.more,.tabs{margin-left:auto}.prices{gap:8px 20px;margin:8px 0}.prices small{display:block}.prices strong{font-size:20px}.prices>div+div strong{font-size:16px;color:var(--hs-text-secondary)}.prices svg{flex:1;min-width:74px;max-width:145px;height:42px;margin-left:auto;color:var(--hs-accent)}.up{color:var(--hs-market-up)}.down{color:var(--hs-market-down)}.probabilities{gap:4px;background:var(--hs-bg-inset);padding:3px;border-radius:var(--hs-radius-inset);font-size:13px}.probabilities span{flex:1;text-align:center;padding:4px 0;border-radius:5px}.dominant,.tabs button[aria-pressed=true]{color:var(--hs-accent-text);background:var(--hs-accent-soft);font-weight:600}.outlook{margin:10px 0;font-weight:600}.levels{font-size:13px;gap:4px 10px;margin:8px 0}.levels span{background:var(--hs-bg-inset);padding:4px 8px;border-radius:5px}.rule{display:grid;grid-template-columns:38px minmax(0,1fr);gap:6px;margin-top:7px}.rule b{color:var(--hs-accent-text)}.rule.risk{color:var(--hs-text-secondary);font-size:13px}.risk b{color:var(--hs-status-danger)}.deep{scroll-margin-top:68px;margin-top:14px}.tabs button{padding:6px 10px;border-radius:6px;font-size:13px}.paths{grid-template-columns:repeat(3,minmax(0,1fr));margin:12px 0}.paths article{border-radius:var(--hs-radius-inset);padding:14px;background:var(--hs-bg-inset);border:1px solid var(--hs-border-subtle)}.paths .primary{border-color:var(--hs-accent-border)}h3{margin:0 0 8px;color:var(--hs-accent-text)}.deep p{margin:8px 0;color:var(--hs-text-secondary)}.deep b{color:var(--hs-text-primary)}summary{cursor:pointer}
@media(max-width:900px){.matrix,.paths{grid-template-columns:minmax(0,1fr)}.tabs{margin-left:0;gap:4px}.tabs button{padding:4px 7px}button,summary{min-height:44px}.matrix .decision,.deep{padding:12px}.prices{margin-top:0}.prices svg{max-width:100%}}
.comparison{display:grid;grid-template-columns:minmax(0,56fr) minmax(0,44fr);gap:24px;margin:16px 0 20px;align-items:start}
.forecast{border-left:1px solid var(--hs-border-subtle);padding-left:20px;min-width:0}.forecast h3,.scenario-label{font-size:15px;margin:0}.forecast details{margin-top:8px}
.path-chart{margin:0;min-width:0;font-size:12px;color:var(--hs-text-secondary)}figcaption b{font-size:14px;color:var(--hs-text-primary)}
@media(max-width:1050px){.comparison{grid-template-columns:minmax(0,1fr);gap:16px}.forecast{border-left:none;border-top:1px solid var(--hs-border-subtle);padding:14px 0 0}}
figcaption,.legend{display:flex;flex-wrap:wrap;align-items:center;gap:6px 14px}
.legend span{white-space:nowrap}.edge{padding:6px 10px;background:var(--hs-bg-inset);border-radius:var(--hs-radius-inset)}.reference-note{margin:8px 0 0}
figcaption strong{color:var(--hs-text-primary);font-size:14px}figcaption button{margin-left:auto;background:var(--hs-accent-soft);color:var(--hs-accent-text);border-radius:6px;padding:5px 10px}
.plot{position:relative;height:clamp(180px,17vw,242px);margin:18px 8px 6px 62px;cursor:crosshair;touch-action:pan-y;background:var(--hs-bg-inset)}
.grid-line,.band{position:absolute;width:100%;border-top:1px solid var(--hs-chart-grid)}.grid-line span{position:absolute;right:calc(100% + 9px);white-space:nowrap;transform:translateY(-50%)}
.plot::before{content:'';position:absolute;left:50%;height:100%;border-left:1px dashed var(--hs-chart-ref)}
[data-kind="支撑"]{color:var(--hs-status-ok)}[data-kind="失效"]{color:var(--hs-status-danger)}[data-kind="压力"]{color:var(--hs-status-warn)}[data-kind="确认"]{color:var(--hs-text-primary)}
.band{border-top:1px dashed currentColor;background:color-mix(in srgb,currentColor 9%,transparent)}
.plot svg{position:absolute;inset:0;width:100%;height:100%;color:var(--hs-accent)}.plot i{position:absolute;transform:translate(-50%,-50%);border-radius:50%;width:5px;height:5px;background:var(--hs-accent)}.plot i.active{width:10px;height:10px;border:2px solid var(--hs-bg-inset);z-index:1}
.axis{margin-left:62px;margin-right:8px;display:flex;justify-content:space-between}.legend{margin-top:12px}.legend [data-kind]::before{content:'';display:inline-block;width:14px;margin-right:5px;vertical-align:middle;border-top:2px dashed currentColor}
</style>
