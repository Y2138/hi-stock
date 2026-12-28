<script setup lang="ts">
import { ref, watch } from 'vue';
import { apiClient } from '../api/client';
import { verdictLabel, formatPrice } from '../utils/topic-chart.js';
interface Decision {run_id:number; day:string; score:number; verdict:string; price_status:string; verified_close:number|null}
interface Pair {code:string; current:Decision; previous:Decision|null; score_delta:number|null; same_version:boolean|null; gaps:string[]}
const props=defineProps<{topic:string;day:string;code:string;run:number}>();
const item=ref<Pair>(), error=ref(''), busy=ref(false), gaps=ref<string[]>([]);
let seq=0;
async function load(){
 const token=++seq; busy.value=true;item.value=undefined;gaps.value=[];error.value='';
 const result=await apiClient.get<{items:Pair[];gaps:string[]}>(`/api/workbench/topic-review/${encodeURIComponent(props.topic)}?day=${encodeURIComponent(props.day)}`);
 if(token!==seq)return;
 busy.value=false;
 if(!result.ok){error.value=result.message;return}
 item.value=result.data.items.find(x=>x.code===props.code&&x.current.run_id===props.run);
 gaps.value=item.value?.gaps??result.data.gaps;
}
watch(()=>[props.topic,props.day,props.code,props.run],load,{immediate:true});
</script>
<template>
 <section class="hs-tier" aria-label="主题判断变化">
  <h3 class="hs-tier-title">前后判断对照</h3>
  <p v-if="busy" role="status">正在核对已发布记录…</p>
  <p v-else-if="error" role="alert">{{error}} <button class="btn" @click="load">重读</button></p>
  <template v-else-if="item">
   <p v-if="item.previous">{{item.previous.day}} · #{{item.previous.run_id}}　{{verdictLabel(item.previous.verdict)}} · {{item.previous.score}} 分</p>
   <p>{{item.current.day}} · #{{item.current.run_id}}　{{verdictLabel(item.current.verdict)}} · {{item.current.score}} 分<span v-if="item.score_delta!=null">（{{item.score_delta>0?'+':''}}{{item.score_delta}}）</span></p>
   <p :class="{gap:item.current.price_status!=='matched'}">{{item.current.price_status==='matched'?'原收盘价核对一致':item.current.price_status==='mismatch'?'原收盘价与保留行情不符':'原时点收盘价不可核'}}<span v-if="item.current.verified_close!=null"> · {{formatPrice(item.current.verified_close)}}</span></p>
   <small>按前一可见研究日对照。推荐度不是概率，变化不等于预测命中。</small>
  </template>
  <p v-else>没有可核的同版回执。</p>
  <p v-for="g in gaps" :key="g" class="gap">{{g}}</p>
 </section>
</template>
<style scoped>
p{margin:6px 0;font-size:14px;font-variant-numeric:tabular-nums;overflow-wrap:anywhere}.gap{color:var(--hs-status-warn)}small{color:var(--hs-text-secondary)}@media(max-width:767px){button{min-height:44px}}
</style>
