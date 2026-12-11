<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { apiClient } from '../api/client';
import UiSelect from './forms/UiSelect.vue';
const props = defineProps<{runId:string; agentNames:Record<string,string>}>();
interface EventRow {id:string;seq:number;kind:string;name:string|null;status:string|null;occurred_at:string;duration_ms:number|null;branch_id:string;stage:string|null;attempt:number;payload:Record<string,unknown>}
const fields = {input_tokens:'输入',output_tokens:'输出',total_tokens:'供应商总量',cache_read_tokens:'缓存读取',cache_write_tokens:'缓存写入',reasoning_tokens:'推理'} as const;
type Usage = Partial<Record<keyof typeof fields,number|null>>;
interface Counts { model_calls:number; metered_calls:number; unknown_calls:number }
interface Coverage extends Counts { partial:boolean; by_branch:Array<Counts & {branch_id:string; attempt:number}>; unmetered_branches:string[] }
interface Response {run_id:string;dispatch_scope:string|null;dispatch_no:number|string|null;events:EventRow[];next_cursor:number|null;options:{branches:string[];attempts:number[];has_unmetered:boolean};metrics:{coverage:Coverage;totals:Usage & {metered_attempts:number};attempts:Array<Usage & {run_key:string;status:string}>}}
const response=ref<Response|null>(null), events=ref<EventRow[]>([]), cursor=ref<number|null>(null);
const branch=ref('*'), attempt=ref('*'), pending=ref(false), error=ref('');
function branchLabel(id:string) { return props.agentNames[id.replace(/^agent:/,'')] ?? (id || '运行级（无分支）'); }
const branchOptions=computed(()=>[{value:'*',label:'全部分支'},...(response.value?.options.branches ?? []).map(id=>({value:id,label:branchLabel(id)}))]);
const attempts=computed(()=>[{value:'*',label:'全部尝试'},...(response.value?.options.attempts ?? []).map(a=>({value:String(a),label:`尝试 ${a}`}))]);
const kinds:Record<string,string>={model:'模型调用',tool:'工具调用',failure:'执行失败',ready:'数据就绪',trigger:'触发',queue:'入队',wait:'等待',claim:'领取',freeze:'冻结',retry:'重试',receipt:'提交回执',publish:'发布',delivery:'通知投递'};
const statuses:Record<string,string>={ok:'成功',complete:'完成',error:'错误',failed:'失败',success:'成功',toolUse:'请求工具',stop:'结束',length:'达到长度上限',aborted:'已中止'};
const nums=(n:unknown)=>typeof n==='number' && Number.isFinite(n)?n.toLocaleString('zh-CN'):'未知';
const instant=new Intl.DateTimeFormat('zh-CN',{timeZone:'Asia/Shanghai',month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',second:'2-digit',hour12:false});
function ts(s:string){const n=Date.parse(s);return Number.isFinite(n)?instant.format(n):'时点未知'}
function details(e:EventRow) {
  const p=e.payload||{}; const parts:string[]=[];
  if(e.kind==='model') parts.push(`输入 ${nums(p.input_tokens)} / 输出 ${nums(p.output_tokens)} Token`);
  for(const [key,label] of Object.entries({tool_calls:'工具数',step:'步骤',submission_id:'回执编号',error_code:'错误码',revision_id:'修订',model_key:'模型',status_reason:'状态原因'})){
    const val=p[key]; if(typeof val==='number'||typeof val==='string')parts.push(`${label}：${val}`);
  }
  // Render public scalar diagnostics only; never dump tool arguments or raw responses.
  if(typeof p.error==='string' && /^[A-Z][A-Z0-9_]{1,96}$/.test(p.error))parts.push(`错误码：${p.error}`);
  return parts.join(' · ');
}
let sequence=0;
async function read(more=false){
  const seq=++sequence;
  const q=new URLSearchParams({limit:'40'});
  if(branch.value!=='*')q.set('branch_id',branch.value);
  if(attempt.value!=='*')q.set('attempt',attempt.value);
  if(more && cursor.value!=null)q.set('cursor',String(cursor.value));
  if(!more){events.value=[];cursor.value=null;}
  pending.value=true;error.value='';
  const res=await apiClient.get<Response>(`/api/job-runs/${encodeURIComponent(props.runId)}/timeline?${q}`);
  if(seq!==sequence)return;
  pending.value=false;
  if(!res.ok){error.value=`执行明细读取失败：${res.message}（${res.code}）`;return;}
  response.value=res.data;
  events.value=more?[...events.value,...res.data.events]:res.data.events;cursor.value=res.data.next_cursor;
}
watch([branch,attempt],()=>read(),{immediate:true});
</script>
<template>
  <section class="timeline" aria-label="Agent 执行详情">
    <div class="card-head"><h3>Token 用量</h3><span class="inline-hint">整次运行 · 含重试</span></div>
    <template v-if="response"><p v-if="response.dispatch_no!=null">调度编号：{{ response.dispatch_scope }} #{{ response.dispatch_no }}</p>
      <p v-if="!response.metrics.totals.metered_attempts && !response.metrics.coverage.model_calls" class="inline-hint">历史未计量：此运行暂无计量记录，Token 用量未知。</p>
      <template v-else>
        <p v-if="response.metrics.coverage.model_calls">模型调用 {{ response.metrics.coverage.model_calls }} 次 · 已计量 {{ response.metrics.coverage.metered_calls }} 次 · 用量未知 {{ response.metrics.coverage.unknown_calls }} 次</p>
        <p v-else class="inline-hint">有运行计量记录，但缺少逐次模型调用记录，调用覆盖情况未知。</p>
        <p v-if="response.metrics.coverage.partial" class="inline-hint"><span class="pill warn">部分未知</span> 以下仅为已知用量合计，不代表整次运行消耗。</p>
        <p v-else-if="response.metrics.coverage.model_calls && !response.metrics.coverage.metered_calls" class="inline-hint">已记录调用，但没有调用返回用量。</p>
        <div class="token-grid"><div v-for="(label,key) in fields" :key="key"><small>{{ label }}</small><strong>{{ nums(response.metrics.totals[key]) }}</strong></div></div>
        <p class="inline-hint">未上报的字段显示「未知」；缓存和推理不重复计入总量。</p>
        <details v-if="response.metrics.coverage.by_branch.length"><summary>按分支和尝试查看计量覆盖</summary><ul><li v-for="c in response.metrics.coverage.by_branch" :key="`${c.branch_id}:${c.attempt}`">{{ branchLabel(c.branch_id) }} · 尝试 {{ c.attempt }}：{{ c.model_calls }} 次调用，已计量 {{ c.metered_calls }} 次，未知 {{ c.unknown_calls }} 次</li></ul></details>
        <details v-if="response.metrics.attempts.length"><summary>按运行账查看用量</summary><ul><li v-for="m in response.metrics.attempts" :key="m.run_key"><code>{{ m.run_key }}</code> · 输入 {{ nums(m.input_tokens) }} / 输出 {{ nums(m.output_tokens) }} · {{ statuses[m.status] || m.status }}</li></ul></details>
      </template>
      <p v-if="response.options.has_unmetered" class="inline-hint">部分尝试没有计量记录。</p>
    </template>
    <div class="card-head"><h3>执行时间线</h3><span class="inline-hint">按记录顺序 · 北京时间</span></div>
    <div v-if="response && (response.options.branches.length || response.options.attempts.length)" class="form-actions">
      <UiSelect aria-label="执行分支" v-model="branch" :options="branchOptions"/><UiSelect aria-label="执行尝试" v-model="attempt" :options="attempts"/>
    </div>
    <p v-if="pending" role="status">正在读取执行明细…</p>
    <p v-if="error" role="alert">{{ error }} <button class="btn small" @click="read(cursor!=null)">重试读取</button></p>
    <p v-if="response && !pending && !error && !events.length" class="inline-hint">{{ branch!=='*'||attempt!=='*' ? '当前筛选下没有事件。' : '此运行暂无逐步事件。可查看运行状态、起止时间和已有日志。' }}</p>
    <ol v-if="events.length"><li v-for="e in events" :key="e.id"><div><time :datetime="e.occurred_at">{{ ts(e.occurred_at) }}</time> · {{ branchLabel(e.branch_id) }} · 尝试 {{ e.attempt }}</div><strong>{{ kinds[e.kind] || e.kind }}</strong> {{ e.name }} <span class="pill" v-if="e.status" :class="e.kind==='failure'||e.status==='error'?'bad':''">{{ statuses[e.status] || e.status }}</span><p v-if="e.stage || e.duration_ms!=null">{{ e.stage }}<template v-if="e.duration_ms!=null"> · {{ nums(e.duration_ms) }} ms</template></p><p v-if="details(e)">{{ details(e) }}</p></li></ol>
    <button v-if="cursor!=null && !error" class="btn" :disabled="pending" @click="read(true)">加载更多事件</button>
  </section>
</template>
<style scoped>
/* Token 用量与执行时间线：颜色全部走 --hs-* 语义令牌，明暗双主题同一套样式（DESIGN.md §2） */
.timeline { display:grid;gap:8px;min-width:0;overflow-wrap:anywhere }
.timeline h3,.timeline p,.timeline .card-head { margin:0 }
.timeline h3 { font-size:15px }
/* Token 网格：内嵌槽底色 + 细线，数字等宽右对齐，扫描六项用量不抖动 */
.token-grid { display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:8px }
.token-grid>div {
  display:grid;gap:2px;min-width:0;padding:7px 9px;
  background:var(--hs-bg-inset);border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-inset);
}
.timeline small,.timeline time,.timeline li p { color:var(--hs-text-secondary) }
.timeline small { font-size:11px;letter-spacing:.04em;color:var(--hs-text-muted) }
.timeline .token-grid strong { font-size:13px;font-weight:600;color:var(--hs-text-primary);font-variant-numeric:tabular-nums }
/* 时间线事件：左缘细线代替卡片，事件时间等宽，状态徽标不换行 */
.timeline ol { list-style:none;margin:0;padding:0 }
.timeline li {
  font-size:13px;line-height:1.6;padding:5px 10px;margin:6px 0;
  border-inline-start:2px solid var(--hs-border-subtle);color:var(--hs-text-primary);
}
.timeline li time { font-variant-numeric:tabular-nums;color:var(--hs-text-muted) }
.timeline summary { cursor:pointer;color:var(--hs-accent-text);font-size:13px }
.timeline summary:focus-visible { outline:2px solid var(--hs-accent);outline-offset:2px }
.timeline .inline-hint { font-size:12px;color:var(--hs-text-muted) }
.timeline .btn { justify-self:start }
@media (max-width:520px) {
  .token-grid { grid-template-columns:repeat(2,minmax(0,1fr)) }
}
</style>
