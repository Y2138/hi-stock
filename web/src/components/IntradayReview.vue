<script setup lang="ts">
import { computed,ref,watch } from 'vue';
import { movement, review, segmentProgress, type IntradayReview } from '../api/intraday-review';
import { quoteTime } from '../api/manual-research';
import { desk,pct } from '../api/research';
const props=defineProps<{run:string; prior:string; code:string; name:string}>();
const open=ref(false),loading=ref(false),error=ref(''),priorError=ref('');
const report=ref<IntradayReview>(),previous=ref<IntradayReview>();
const row=computed(()=>report.value?.indices?.find(x=>x.code===props.code));
const before=computed(()=>previous.value?.indices?.find(x=>x.code===props.code));
const price=(n?:number|null)=>n==null?'—':n.toFixed(2);
let seq=0;
const sending=ref(false),message=ref(''),child=ref('');
watch(()=>props.run,()=>{child.value='';message.value=''});
async function reassess(){
 if(sending.value||child.value||!report.value?.shadow_enabled||report.value.shadow_run)return;
 const id=props.run;sending.value=true;message.value='';
 const res=await desk.reassess(id);sending.value=false;if(id!==props.run)return;
 if(!res.ok){message.value=res.code==='NETWORK'?'受理状态未知，请先查自主研究记录。':res.message;return}
 child.value=res.data.run_id;message.value=res.data.reused?'已复用该时点的重判，未重复调用模型。':'已受理，不覆盖原报告。';
}
async function read(){
 const key=++seq; error.value='';priorError.value='';loading.value=true;
 const [a,b]=await Promise.all([review(props.run),props.prior?review(props.prior):null]);
 if(key!==seq)return;
 loading.value=false;
 if(!a.ok){error.value=a.message;return}
 report.value=a.data;
 if(b?.ok&&b.data.day===a.data.day&&Date.parse(b.data.observe_after)<=Date.parse(a.data.observe_after))previous.value=b.data;
 else if(b)priorError.value='前一时点未完成或无法对照';
}
watch(()=>[props.run,props.prior,open.value],()=>{seq++;report.value=undefined;previous.value=undefined;if(open.value)void read()});
</script>
<template>
 <section class="card intraday-review">
  <div class="card-head"><h2>盘中判断回看 · {{name}}</h2><span class="pill">#{{run}} · 不计正式评分</span><button class="btn" :aria-expanded="open" @click="open=!open">{{open?'收起对账':'展开对账'}}</button></div>
  <template v-if="open">
   <p v-if="loading" role="status">正在核对发布后的完整行情…</p>
   <p v-else-if="error" role="alert">{{error}} <button class="btn" @click="read">重读</button></p>
   <template v-else-if="report&&row">
    <p class="muted">基准 {{quoteTime(report.anchor_at)}} · 仅计 {{quoteTime(report.observe_after)}} 之后开始的完整半小时段 · 截至 {{quoteTime(report.as_of)}}</p>
    <div class="panes">
     <div><b>当时的收盘预测</b><p v-if="before">前次 #{{prior}}　{{pct(before.point_pct)}} → 本次 {{pct(row.point_pct)}}</p><p v-else>本次 {{pct(row.point_pct)}} · {{priorError||'无更早的同日盘中版本'}}</p><p>区间 {{pct(row.low_pct)}} 至 {{pct(row.high_pct)}}</p></div>
     <div><b>实际收盘</b><p v-if="row.actual_pct!=null">{{price(row.close)}}　<strong :class="row.actual_pct>0?'hs-up':row.actual_pct<0?'hs-down':''">{{pct(row.actual_pct)}}</strong></p><p v-else>暂无可核收盘</p><p v-if="row.direction_hit!=null&&row.interval_hit!=null">方向{{row.direction_hit?'符合':'不符'}} · 区间{{row.interval_hit?'覆盖':'未覆盖'}}</p></div>
      <div><b>后续下探</b><p>{{segmentProgress(report.ended_segments,row.observed_segments,row.expected_segments,report.next_segment_end)}}</p><p>基准 {{price(row.anchor_price)}} · 已核最低 {{price(row.observed_low)}}</p><p v-if="row.low_pct_from_anchor!=null">低点相对基准 {{pct(row.low_pct_from_anchor)}}</p></div>
    </div>
    <p v-for="gap in [...(report.gaps||[]),...(row.gaps||[])]" :key="gap" class="gap">{{gap}}</p>
    <div v-if="row.observed_segments"><p v-for="(x,i) in row.levels" :key="i">{{x.kind}} · {{price(x.low)}}{{x.low===x.high?'':' – '+price(x.high)}}　{{movement(x)}}</p></div>
    <small class="muted">时刻为北京时间段末。价位穿越不代表全部条件达成或实际成交；缺段不补零。</small>
    <div v-if="report.shadow_run&&code==='000001.SH'" class="card-head">
     <small>{{report.shadow_status==='success'?'该时点已有独立重判':'该时点正在独立重判'}}，查看记录不重复调用模型。</small>
     <router-link :to="{path:'/research',query:{run:report.shadow_run}}">查看重判 #{{report.shadow_run}}</router-link>
    </div>
    <div v-else-if="before&&code==='000001.SH'&&report.shadow_enabled" class="card-head">
     <small>使用两次冻结行情和前次预期，调用 1 位 Agent，不读取后续行情，不计正式评分。</small>
     <button v-if="!child" class="btn" :disabled="sending" @click="reassess">{{sending?'提交中…':'独立重判上证'}}</button>
     <span v-if="message" role="status">{{message}}</span><router-link v-if="child" :to="{path:'/research',query:{run:child}}">查看 #{{child}}</router-link>
    </div>
   </template>
   <p v-else>此指数没有可核判断。</p>
  </template>
 </section>
</template>
<style scoped>
.intraday-review{font-size:14px;line-height:1.6;overflow-wrap:anywhere;font-variant-numeric:tabular-nums}.card-head .btn{margin-left:auto}.panes{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:10px}.panes>div{background:var(--hs-bg-inset);border-radius:7px;padding:12px}.gap{color:var(--hs-status-warn)}p{margin:8px 0}.muted{font-size:12px;color:var(--hs-text-secondary)}@media(max-width:767px){.panes{grid-template-columns:1fr}.btn{min-height:44px}}
</style>
