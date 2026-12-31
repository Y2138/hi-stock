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
interface ToolSummary { tool_name:string; calls:number; success_calls:number; failed_calls:number; total_ms:number; result_bytes:number }
interface SessionToolCall { seq:number; tool_name:string; status:string; duration_ms:number; args_bytes:number; result_bytes:number; started_at?:string; request_preview?:string; gaps?:string[] }
interface SessionTurn { turn:number; run_key:string; status:string; input_tokens:number|null; output_tokens:number|null; total_ms:number|null; tools:SessionToolCall[] }
interface SessionBranch { branch_id:string; turns:SessionTurn[] }
interface Response {run_id:string;dispatch_scope:string|null;dispatch_no:number|string|null;events:EventRow[];next_cursor:number|null;options:{branches:string[];attempts:number[];has_unmetered:boolean};metrics:{coverage:Coverage;totals:Usage & {metered_attempts:number;tool_calls?:number};attempts:Array<Usage & {run_key:string;status:string}>;tools?:ToolSummary[]};session_steps?:SessionBranch[]}
const response=ref<Response|null>(null), events=ref<EventRow[]>([]), cursor=ref<number|null>(null);
const branch=ref('*'), attempt=ref('*'), pending=ref(false), error=ref('');
function branchLabel(id:string) {
  if (id === 'sector:review') return '主审复核';
  return props.agentNames[id.replace(/^agent:/,'')] ?? (id || '运行级（无分支）');
}
const toolLabels:Record<string,string> = {
  read_market_bars:'指数历史日线', analyze_native:'隔离SQL计算', discard_research:'舍弃计算结果', query_native_table:'隔离SQL计算', read_native_result:'读取计算结果', verify_research:'复核计算数值',
  query_research:'历史研判对照', read_board_members:'板块成分行情', read_sector_history:'个股前复权历史', read_sector_peers:'板块同行样本',
  discover_sector_stocks:'全市场线索发现', read_review_quotes:'主审候选行情表', query_fundamentals:'财务与估值', query_research_news:'公告与资讯',
  search_experiences:'经验检索', submit_market_commentary:'提交盘面解读', submit_market_conclusion:'提交指数结论', submit_market_recap:'提交盘后复盘',
  submit_sector_selection:'提交板块候选', submit_sector_review:'提交主审复核',
};
const toolLabel = (name:string) => toolLabels[name] ? `${toolLabels[name]} (${name})` : name;
const filteredSessions = computed(() => {
  const list = response.value?.session_steps ?? [];
  if (branch.value === '*') return list;
  return list.filter(item => item.branch_id === branch.value);
});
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
    <div class="card-head"><h3>Agent 会话过程</h3><span class="inline-hint">按分支与轮次 · 仅公开工具与校验行为</span></div>
    <template v-if="response">
      <div v-if="response.metrics.tools?.length" class="tool-chips">
        <span v-for="t in response.metrics.tools" :key="t.tool_name" class="pill" :class="t.failed_calls && !t.success_calls ? 'bad' : t.failed_calls ? 'warn' : ''">
          {{ toolLabels[t.tool_name] || t.tool_name }} · {{ t.calls }}次<template v-if="t.failed_calls">（{{ t.failed_calls }}败）</template>
        </span>
      </div>
      <p v-if="!filteredSessions.length" class="inline-hint">此运行暂无会话步骤记录（仅新版计量运行记录逐轮工具过程）。</p>
      <div v-else class="session-list">
        <details v-for="group in filteredSessions" :key="group.branch_id" class="session-branch" :open="filteredSessions.length <= 2">
          <summary>
            <strong>{{ branchLabel(group.branch_id) }}</strong>
            <span class="inline-hint"> · {{ group.turns.length }} 轮模型调用 · {{ group.turns.reduce((n, t) => n + t.tools.length, 0) }} 次工具调用</span>
          </summary>
          <ol class="turn-list">
            <li v-for="turn in group.turns" :key="turn.run_key" class="turn-item">
              <div class="turn-head">
                <strong>第 {{ turn.turn }} 轮</strong>
                <span class="pill" :class="turn.status === 'failed' || turn.status === 'error' ? 'bad' : ''">{{ statuses[turn.status] || turn.status }}</span>
                <span class="num-meta">输入 {{ nums(turn.input_tokens) }} / 输出 {{ nums(turn.output_tokens) }}<template v-if="turn.total_ms!=null"> · {{ nums(turn.total_ms) }} ms</template></span>
              </div>
              <ul v-if="turn.tools.length" class="tool-steps">
                <li v-for="tc in turn.tools" :key="`${turn.run_key}:${tc.seq}`" class="tool-step">
                  <div class="tool-step-head">
                    <span class="tool-name">{{ toolLabel(tc.tool_name) }}</span>
                    <span class="pill" :class="tc.status !== 'success' ? 'bad' : ''">{{ statuses[tc.status] || tc.status }}</span>
                    <span class="num-meta">{{ nums(tc.duration_ms) }} ms · 返回 {{ nums(tc.result_bytes) }} B</span>
                  </div>
                  <p v-if="tc.request_preview" class="req-preview"><code>{{ tc.request_preview }}</code></p>
                  <p v-for="gap in tc.gaps || []" :key="gap" class="tool-gap">缺口：{{ gap }}</p>
                </li>
              </ul>
              <p v-else class="inline-hint">本轮无工具调用（直接输出或仅模型推理）。</p>
            </li>
          </ol>
        </details>
      </div>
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
.tool-chips { display:flex;flex-wrap:wrap;gap:6px }
.session-list { display:grid;gap:8px }
.session-branch {
  padding:8px 10px;background:var(--hs-bg-inset);
  border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-inset);
}
.session-branch summary { color:var(--hs-text-primary);font-size:13px }
.turn-list { list-style:none;margin:8px 0 0;padding:0;display:grid;gap:6px }
.turn-item {
  padding:6px 8px;margin:0;border-inline-start:2px solid var(--hs-border-default);
  background:var(--hs-bg-surface);border-radius:0 var(--hs-radius-inset) var(--hs-radius-inset) 0;
}
.turn-head,.tool-step-head { display:flex;flex-wrap:wrap;align-items:center;gap:6px;font-size:12px }
.num-meta { font-variant-numeric:tabular-nums;color:var(--hs-text-muted);font-size:12px }
.tool-steps { list-style:none;margin:6px 0 0;padding:0;display:grid;gap:4px }
.tool-step { padding:4px 6px;background:var(--hs-bg-inset);border-radius:var(--hs-radius-inset) }
.tool-name { font-weight:500;color:var(--hs-text-primary) }
.req-preview { margin:3px 0 0;font-size:11px;color:var(--hs-text-secondary);word-break:break-all }
.tool-gap { margin:2px 0 0;font-size:11px;color:var(--hs-status-warn) }
@media (max-width:520px) {
  .token-grid { grid-template-columns:repeat(2,minmax(0,1fr)) }
}
</style>
