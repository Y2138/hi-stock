<script setup lang="ts">
import {ref} from 'vue';
import {desk,pct,verdict,type OriginalCases,type CaseLink,decisions,linkState} from '../api/research';
import {quoteTime} from '../api/manual-research';
const props=defineProps<{claim:string}>();
const data=ref<OriginalCases>(),loading=ref(false),open=ref(false),failed=ref(false);
const links=ref<CaseLink[]>(),checking=ref(false),expanded=ref(false);
async function trace(){
  expanded.value=!expanded.value;if(!expanded.value||checking.value)return;
  checking.value=true;const r=await desk.links(props.claim);checking.value=false;
  links.value=r.ok?r.data.filter(x=>x.claim_id===props.claim):undefined;
}
async function read(){
  if(loading.value)return;
  loading.value=true;failed.value=false;
  const r=await desk.cases(props.claim);loading.value=false;
  if(r.ok&&r.data.anchor===props.claim)data.value=r.data;else failed.value=true;
}
function toggle(){open.value=!open.value;if(open.value&&!data.value)void read()}
</script>
<template>
 <div class="actions"><button class="btn" :aria-expanded="open" @click="toggle">{{open?'收起相近判断':'查看当时可见的相近判断'}}</button>
 <button class="btn" :aria-expanded="expanded" @click="trace">{{expanded?'收起后续引用':'查看后续引用'}}</button></div>
 <div v-if="open" class="cases">
  <p v-if="loading" role="status">正在读取原时点案例…</p>
  <p v-else-if="failed" role="alert">暂时无法读取案例。<button class="btn" @click="read">重读</button></p>
  <template v-else-if="data">
   <p>截至 {{quoteTime(data.cutoff)}} · 本次收涨概率 {{data.anchor_probability_pct}}%</p>
   <p v-if="!data.cases.length">没有可靠的同指数、同时段历史判断。</p>
   <template v-else>
    <small>按点预测、收涨概率和区间宽度选出 {{data.cases.length}} 条，再核对当时可见的后果。未比较市场环境，不代表原报告已采用。</small>
    <p v-for="c in data.cases" :key="c.claim_id"><b>{{c.for_date}} · #{{c.claim_id.split(':')[1]}}</b> · {{c.same_version?'同版本':'角色或模型版本不同'}}<br>预测 {{pct(c.point_pct)}} · 收涨概率 {{c.probability_pct}}%<br>
     <span v-if="c.outcome?.actual_pct!=null">实际 {{pct(c.outcome.actual_pct)}} · {{verdict(c.status)}}</span><span v-else>当时无可核结果</span>
    </p>
   </template>
  </template>
 </div>
 <div v-if="expanded" class="cases">
  <p v-if="checking" role="status">核对后续引用中…</p>
  <p v-else-if="!links" role="alert">后续引用暂不可用，请收起后重试。</p>
  <p v-else-if="!links.length">暂无已完成的影子研究引用此判断。</p>
  <template v-else><small>后续影子研究的原始取舍，不计为独立验证。</small>
   <p v-for="x in links" :key="x.run_id"><RouterLink :to="{query:{run:x.run_id}}">研究 #{{x.run_id}}</RouterLink> · {{decisions[x.decision]}} · {{linkState(x)}}</p>
  </template>
 </div>
</template>
<style scoped>
.actions{display:flex;flex-wrap:wrap;gap:8px}
.cases{font-variant-numeric:tabular-nums;line-height:1.6;border-left:2px solid var(--hs-border-subtle);padding-left:12px}.cases small{color:var(--hs-text-secondary)}
</style>
