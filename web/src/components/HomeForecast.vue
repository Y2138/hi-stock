<script setup lang="ts">
import {computed,ref,watch} from 'vue';
import {apiClient} from '../api/client';
import {forecasts,signedPct,forecastChange} from '../utils/home-market';
import {reportOfDetail,type MarketReport,type MarketRunDetail} from '../utils/market-report';
import {pct} from '../api/research';
import {openTaskRunDrawer} from '../utils/task-run-drawer';
const props=defineProps<{day:string; previous:string; phase:string; refreshKey:number; indices:{code:string;name:string;price:number|null;bar_date:string|null;change_pct:number|null}[]}>();
const base='/api/workbench/';
const versions=ref<MarketReport[]>([]), chosen=ref(''), loading=ref(false), failed=ref(false);
const recap=ref<MarketReport>(),partial=ref('');
const labels={preopen:'盘前',postclose:'盘后',intraday:'盘中',recap:'复盘'};
const active=computed(()=>versions.value.find(r=>r.run_id===chosen.value)??versions.value[0]);
let seq=0;
async function load(){
  const id=++seq,day=props.day;
  loading.value=true;failed.value=false;partial.value='';versions.value=[];recap.value=undefined;
  const [current,prev,tl]=await Promise.all([
    apiClient.get<MarketReport[]>(`${base}expectations?date=${day}&limit=50`),
    props.previous?apiClient.get<{versions:MarketReport[]}>(`${base}expectations/next-open?date=${props.previous}`):null,
    apiClient.get<{items:{run_id:string;published:boolean;status:string;session_phase:string}[]}>(`${base}analysis/market/timeline?date=${day}`)
  ]);
  if(id!==seq)return;
  const rows=current.ok?[...current.data]:[];
  if(prev?.ok)rows.push(...prev.data.versions.filter(r=>r.for_date===day));
  failed.value=!current.ok||prev?.ok===false||!tl.ok;
  if(tl.ok){
    const points=[...tl.data.items].reverse();
    partial.value=points.find(r=>r.status==='partial'&&!r.published)?.run_id??'';
    const live=points.find(r=>r.published&&r.session_phase==='intraday');
    if(live&&!rows.some(r=>r.run_id===live.run_id)){
      const detail=await apiClient.get<MarketRunDetail>(`${base}analysis/market/runs/${live.run_id}`);
      if(id!==seq)return;
      const report=detail.ok&&!detail.data.unpublished?reportOfDetail(detail.data):null;
      if(report&&report.kind==='intraday'&&report.run_id===live.run_id&&report.target_date===day)rows.push(report);else failed.value=true;
    }
  }
  recap.value=rows.find(r=>r.kind==='recap'&&r.formal&&r.target_date===day);
  versions.value=forecasts(day,rows,['晚间复盘','历史回看','收盘对照'].includes(props.phase));
  loading.value=false;
}
watch(()=>[props.day,props.previous,props.refreshKey],()=>{chosen.value='';void load()},{immediate:true});
const next=computed(()=>active.value && active.value.for_date!==props.day);
const rows=computed(()=>props.indices.map(q=>{
  const i=active.value?.indices?.find(i=>i.index_code===q.code);
  const scenario=[...(i?.scenarios??[])].sort((a,b)=>b.probability-a.probability)[0];
  const review=!next.value && active.value?.formal && active.value.kind!=='intraday'?recap.value?.deviations?.find(d=>d.startsWith(q.name)):'';
  return {q,scenario,review,trend:i?.trend_summary,change:forecastChange(active.value,versions.value,q.code)};
}));
</script>
<template>
<section class="card forecast" data-testid="home-report">
  <header><h2>{{next?'下一交易日计划':phase==='盘前计划'?'盘前计划':'预期与实际表现'}}</h2>
    <span v-if="active" class="muted">适用 {{active.for_date}}</span>
    <RouterLink :to="{path:'/expectation',query:{date:active?.target_date??day,run:active?.run_id}}">大盘结论 →</RouterLink>
  </header>
  <p v-if="loading" role="status">正在读取大盘结论…</p>
  <p v-if="failed" role="alert">部分版本读取失败 <button class="btn small" @click="load">重试</button></p>
  <p v-if="partial"><button class="btn small" @click="openTaskRunDrawer({runId:partial,kind:'agent'})">#{{partial}} 部分完成，查看执行详情</button></p>
  <template v-if="active">
    <div class="versions"><button v-for="r in versions" :key="r.run_id" :aria-pressed="active.run_id===r.run_id" @click="chosen=r.run_id">{{r.target_date.slice(5)}} {{labels[r.kind]}} · {{r.formal?'正式':'非正式'}} #{{r.run_id}}</button></div>
    <div v-if="!next&&phase!=='盘前计划'" class="muted note">{{active.formal ? recap?'展开各指数查看正式复盘。':'实际涨跌与情景并列，尚无正式复盘。':'仅供参考，不计入正式预期验证。'}}</div>
    <div class="forecasts">
      <details v-for="{q,scenario,trend,review,change} in rows" :key="active.run_id+q.code">
        <summary><span class="quote"><b>{{q.name}}</b><span v-if="q.bar_date===day&&q.price!=null" class="num" :class="(q.change_pct??0)>0?'up':(q.change_pct??0)<0?'down':''">{{next?'基准 ':''}}{{signedPct(q.change_pct)}}</span></span>
          <span class="scenario"><strong v-if="scenario">{{scenario.label}} {{scenario.probability}}%</strong><span>{{scenario?.path_hint||trend||'走势未记录'}}</span></span>
          <span class="condition"><b>B 点</b>{{scenario?.b_point?.trigger||scenario?.b_point?.state||'待核'}}</span><span class="more" aria-hidden="true">⌄</span>
        </summary>
        <div v-if="change" class="change"><b>收盘预测{{change.changed?'调整':'维持'}}</b> · 盘后 #{{change.parent}} {{pct(change.before)}} → 盘前 #{{active.run_id}} {{pct(change.after)}}<p>{{change.reason||'原回执未说明调整理由'}}</p></div>
        <p><b>失效条件</b>　{{scenario?.invalidation||'未记录'}}</p>
        <p v-if="review"><b>复盘 #{{recap?.run_id}}</b>　{{review}}</p>
        <p v-if="trend"><b>原判断</b>　{{trend}}</p>
      </details>
    </div>
    <details v-if="active.commentary?.summary || active.gaps?.length" class="original"><summary>研判依据与缺项 · #{{active.run_id}}</summary><p>{{active.commentary?.summary}}</p><p v-for="g in active.gaps" :key="g">{{g}}</p></details>
  </template>
  <p v-else-if="!loading&&!failed" class="muted">暂无适用于 {{day}} 的已发布预期。</p>
</section>
</template>
<style scoped>
.change{padding:10px 12px;background:var(--hs-bg-inset);border-radius:var(--hs-radius-inset);font-variant-numeric:tabular-nums;line-height:1.65}.change p{margin-bottom:0;color:var(--hs-text-secondary)}
.forecast{padding:14px 16px;font-size:13px;min-width:0;overflow-wrap:anywhere}header,.versions,.quote{display:flex;align-items:center;gap:8px;flex-wrap:wrap}h2{margin:0;font-size:16px}a{color:var(--hs-accent-text);margin-left:auto}.versions{margin:10px 0}.versions button{border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-inset);background:var(--hs-bg-inset);padding:6px 10px;color:var(--hs-text-secondary);cursor:pointer;font-size:13px}.versions button[aria-pressed=true]{color:var(--hs-accent-text);border-color:var(--hs-accent-border);background:var(--hs-accent-soft)}.note{margin-bottom:8px;font-size:12px}details{border-top:1px solid var(--hs-border-subtle)}summary{cursor:pointer}.forecasts summary{display:grid;grid-template-columns:88px minmax(0,1.25fr) minmax(0,1fr) 14px;gap:16px;align-items:start;padding:11px 0;line-height:1.6;list-style:none}.quote{flex-direction:column;align-items:start;gap:0;font-size:14px}.scenario strong,.condition b{color:var(--hs-accent-text);margin-right:8px}.condition{color:var(--hs-text-secondary)}.scenario,.condition{display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden}details[open] :is(.scenario,.condition){display:block}details[open] .more{transform:rotate(180deg)}.up{color:var(--hs-market-up)}.down{color:var(--hs-market-down)}.original summary{padding-top:10px;color:var(--hs-text-secondary)}p{line-height:1.7;margin:6px 0 12px}
@media(max-width:767px){.forecasts summary{grid-template-columns:1fr 16px;gap:4px}.quote{flex-direction:row;gap:8px}.scenario,.condition{grid-column:1/-1}.more{grid-row:1;grid-column:2}.versions button,.original summary{min-height:44px}}
</style>
