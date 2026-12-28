<script setup lang="ts">
import ForecastCases from '../components/ForecastCases.vue';
import {pairLabel,type IntradayPair,changeSummary,type Quality,decisions,linkState,type CaseLink} from '../api/research';
import { computed, onUnmounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { desk, modes, claimTitle, filingResult, entryResult, openingNote, pct, verdict, trialState, type Trial, type Mode, type Desk, type Outcomes } from '../api/research';
import { isActive, quoteTime, statusLabel } from '../api/manual-research';

const route=useRoute(), router=useRouter();
const checking=computed(()=>route.query.tab==='outcomes');
const testing=computed(()=>route.query.tab==='trials');
const trials=ref<Trial[]>();
const fields={probability:'上涨概率（%）',point:'点预测涨幅（%）',width:'区间宽度（百分点）'};
const trialLabels:Record<string,string>={shadow:'影子验证',validated:'统计通过',suspended:'已暂停',downgraded:'已降权',withdrawn:'已撤回'};
const confirmTrial=ref('');
async function withdraw(t:Trial){
 const head=t.history[0];if(!head||posting.value||confirmTrial.value!==t.plan.lesson_id)return;
 posting.value=true;const r=await desk.withdraw(t.plan.lesson_id,head.revision);posting.value=false;confirmTrial.value='';
 if(disposed||!testing.value)return;
 if(!r.ok){error.value=r.message;return}
 await load();
}
const selected=computed(()=>String(route.query.run||''));
const mode=ref<Mode>('market_shadow'), question=ref('');
const parent=ref<number>(),editor=ref<HTMLTextAreaElement>();
function follow(){if(!run.value||!report.value?.can_follow)return;parent.value=run.value.id;mode.value=run.value.mode;question.value='';notice.value='';editor.value?.focus()}
const examples:Record<Mode,string>={market_shadow:'近期指数表现和历史反例，是否足以改变盘后判断？',trend_shadow:'普跌时抗跌的股票，在随后修复时领涨还是补跌？',chip_shadow:'近期放量滞涨后，哪些股票出现抛压消化的迹象？',relay_shadow:'近几日涨停梯队如何变化？首板和连板的次日表现有何不同？'};
const view=ref<Desk>(), outcomes=ref<Outcomes>();
const loading=ref(false),posting=ref(false),error=ref(''),notice=ref('');
const run=computed(()=>view.value?.selected), report=computed(()=>view.value?.report), finding=computed(()=>report.value?.finding);
const pair=ref<IntradayPair>();
const verifying=ref(false),verification=ref('');
let auditSeq=0;
watch(()=>run.value?.id,()=>{auditSeq++;verifying.value=false;verification.value=''});
async function verify(){
  const id=run.value?.id;if(!id||verifying.value)return;
  const token=++auditSeq;verifying.value=true;verification.value='';
  const r=await desk.verify(id);if(token!==auditSeq||run.value?.id!==id)return;
  verifying.value=false;
  verification.value=r.ok&&r.data.run_id===id?`复算 ${r.data.recomputed} 步，${r.data.cells} 个引用数值一致。`:'复算未通过或证据暂不可用，请稍后重试。';
}
const busy=computed(()=>view.value?.runs.some(x=>x.mode===mode.value && isActive(x.status)));
const enabled=computed(()=>view.value?.enabled&&view.value.shadow_modes?.[mode.value]===true);
const days=computed(()=>[...new Set(outcomes.value?.items.map(x=>x.claim.for_date))]);
const day=ref('');
const quality=ref<Quality>();
const changes=computed(()=>quality.value?.changes.filter(x=>x.day===day.value)||[]);
const source=computed(()=>typeof route.query.claim==='string'&&/^index_close_v1:\d+:[A-Z0-9.]+:\d{4}-\d{2}-\d{2}$/.test(route.query.claim)?route.query.claim:'');
const judgments=computed(()=>outcomes.value?.items.filter(x=>source.value?x.claim_id===source.value:x.claim.for_date===day.value)||[]);
const names:Record<string,string>={'000001.SH':'上证综指','000300.SH':'沪深 300','000688.SH':'科创 50','399006.SZ':'创业板指'};
const links=ref<CaseLink[]>([]);
let serial=0,timer:number|undefined,disposed=false;
function choose(id:string){return router.replace({query:id?{run:id}:{}})}
async function load(){
  const token=++serial; window.clearTimeout(timer); loading.value=true;error.value='';confirmTrial.value='';
  if(testing.value){
    const r=await desk.trials();if(token!==serial)return;
    if(r.ok)trials.value=r.data.sort((a,b)=>b.plan.locked_at.localeCompare(a.plan.locked_at));else error.value=r.message;
  }else if(checking.value){
    const [r,q]=await Promise.all([desk.outcomes(source.value.split(':')[1]),desk.quality()]);if(token!==serial)return;
    quality.value=q.ok?q.data:undefined;
    if(r.ok){outcomes.value=r.data;if(!days.value.includes(day.value))day.value=r.data.items.find(x=>x.domain!=='disclosure_shadow')?.claim.for_date||days.value[0]||''}else error.value=r.message;
  }else{
    const r=await desk.read(selected.value);if(token!==serial)return;
    if(r.ok){
      view.value=r.data;pair.value=undefined;links.value=[];
      if(r.data.selected&&r.data.report?.finding?.case_uses?.length){const uses=await desk.links(r.data.selected.id);if(token!==serial)return;if(uses.ok)links.value=uses.data.filter(x=>x.run_id===r.data.selected?.id)}
      if(r.data.report?.reassessment){const c=await desk.comparisons();if(token!==serial)return;if(c.ok)pair.value=c.data.items.find(x=>x.run_id===r.data.selected?.id)}
      if(r.data.runs.some(x=>isActive(x.status)))timer=window.setTimeout(load,4000)
    }else error.value=r.message;
  }
  loading.value=false;
}
watch(()=>route.fullPath,()=>{parent.value=undefined;view.value=undefined;outcomes.value=undefined;trials.value=undefined;void load()},{immediate:true});
onUnmounted(()=>{disposed=true;serial++;window.clearTimeout(timer)});
async function start(){
  if(posting.value||busy.value||!enabled.value||!question.value.trim())return;
  posting.value=true; notice.value='';
  const r=await desk.start(mode.value,question.value,parent.value);posting.value=false;if(disposed)return;
  if(!r.ok){notice.value=r.code==='NETWORK'?'提交状态未知，请先刷新记录，避免重复调用。':r.message;return}
  notice.value=r.data.reused?`复用了原运行 #${r.data.run_id}，未重复调用模型。`:`已受理 #${r.data.run_id}`;
  if(selected.value===String(r.data.run_id))await load();else await choose(String(r.data.run_id));
}
</script>

<template>
 <div class="research">
  <header class="line"><h1>自主研究</h1><div class="switch"><button class="btn" :aria-pressed="!checking&&!testing" :disabled="posting" @click="choose('')">研究委托</button><button class="btn" :aria-pressed="checking" :disabled="posting" @click="router.replace({query:{tab:'outcomes'}})">判断核验</button><button class="btn" :aria-pressed="testing" :disabled="posting" @click="router.replace({query:{tab:'trials'}})">经验试验</button></div><button class="btn ghost end" :disabled="loading||posting" @click="load">刷新记录</button></header>
  <div v-if="error" class="card line" role="alert">{{ error }} <button class="btn" @click="load">重读</button><button v-if="selected" class="btn" @click="choose('')">最近记录</button></div>
  <div v-if="loading&&!view&&!outcomes&&!trials" class="card loading" role="status">正在读取研究记录…</div>
  <section v-if="testing&&trials" class="card">
   <h2>经验试验 · {{trials.length}} 项</h2>
   <p class="muted">只对照登记后的预测。至少 20 个独立事件，前后两窗都要减少概率误差，且方向误判率不增加。不会改写正式判断。</p>
   <p v-if="!trials.length">还没有可以验证的假设。</p>
   <details v-for="t in trials" :key="t.plan.lesson_id" :open="!!t.origin_run">
    <summary>{{names[t.scope.split(':')[2]??'']||t.scope.split(':')[2]}} · {{t.scope.split(':')[1]==='preopen'?'盘前':'盘后'}} · {{t.origin_run?'AI 假设':'预设对照'}}
     <span class="pill" :class="{bad:t.validation.state==='suspended',warn:t.validation.state==='shadow',ok:t.validation.state==='validated'}">{{trialLabels[t.validation.state]}}</span>
     <small>独立事件 {{t.validation.independent}} · 反例 {{t.validation.counterexamples}} · 待核 {{t.validation.pending}}</small>
    </summary>
    <div class="use">
     <strong>{{trialState(t.validation)}}</strong>
     <template v-if="t.rule"><p>{{fields[t.rule.field]}} 在 {{t.rule.min}} 至 {{t.rule.max}} 之间时，影子上涨概率{{t.rule.delta_pp>0?'上调':'下调'}} {{Math.abs(t.rule.delta_pp)}} 个百分点。</p>
      <p>{{t.rule.rationale}}</p><p>原适用边界：{{t.rule.boundary}}</p><p>原反证条件：{{t.rule.refutation}}</p>
     </template>
     <p v-else>将原上涨概率向 50% 收缩一半，与未调整的判断对照。</p>
      <div class="line"><small>来源 #{{t.source.split(':')[1]}} · {{quoteTime(t.plan.locked_at)}} 锁定</small><button v-if="t.origin_run" class="btn" @click="choose(String(t.origin_run))">回看委托 #{{t.origin_run}}</button></div>
      <p v-for="h in t.history" :key="h.revision" class="muted">第 {{h.revision}} 版 · {{quoteTime(h.changed_at)}} · {{trialLabels[h.validation.state]}} · {{trialState(h.validation)}}</p>
      <template v-if="t.history?.length&&['shadow','validated'].includes(t.validation.state)">
       <div v-if="confirmTrial===t.plan.lesson_id" class="line" role="group" aria-label="确认撤回试验"><span class="gap">停止后续配对，保留原记录。本版本不可恢复，不改变正式判断。</span><button class="btn" :disabled="posting" @click="confirmTrial=''">取消</button><button class="btn" :disabled="posting" @click="withdraw(t)">{{posting?'处理中…':'确认撤回'}}</button></div>
       <button v-else class="btn" :disabled="posting||loading||!!error" @click="confirmTrial=t.plan.lesson_id">撤回试验</button>
      </template>
    </div>
    <p class="muted" v-for="(w,i) in t.validation.windows" :key="i">{{i?'留出窗':'验证窗'}} · {{(i?t.plan.holdout_start:t.plan.start).slice(0,10)}} 至 {{(i?t.plan.end:t.plan.holdout_start).slice(0,10)}} 前 · {{w.clusters?`独立样本 ${w.clusters}，Brier 改善 ${w.brier_improvement.toFixed(4)}，误判 ${w.baseline_errors} → ${w.shadow_errors}`:'尚无成熟样本'}}</p>
   </details>
  </section>
  <template v-if="!checking&&view">
   <form class="card" @submit.prevent="start">
    <div class="line"><strong>盘后委托</strong><div class="switch"><button v-for="(name,key) in modes" :key="key" class="btn" type="button" :aria-pressed="mode===key" :disabled="posting||!!parent" @click="mode=key">{{name}}</button></div><span class="pill warn end">影子研究</span></div>
    <div v-if="parent" class="line use">仅用 #{{parent}} 的原始资料，不传旧答案、不新增预测。<button type="button" class="btn" :disabled="posting" @click="parent=undefined">取消追问</button></div>
    <textarea ref="editor" v-model="question" :disabled="posting" maxlength="450" rows="2" aria-label="研究问题" :placeholder="examples[mode]" />
    <div class="line"><small>{{parent?'按冻结资料追问':'开市日收盘后'}}调用 1 位 Agent，消耗模型用量。只读研究，不入池、不通知。</small><button class="btn primary end" :disabled="!enabled||!question.trim()||busy||posting||!!error">{{posting?'提交中…':busy?'研究中…':'发起研究'}}</button></div>
    <p v-if="!view.enabled" class="gap">隔离计算不可用，目前只能回看。</p><p v-else-if="!enabled" class="gap">{{modes[mode]}}已暂停新委托，仍可回看和复算。</p><p v-if="notice" role="status">{{notice}}</p>
   </form>
   <div class="layout">
    <section class="card history"><h2>研究记录</h2><p v-if="!view.runs.length" class="muted">暂无委托</p>
     <button v-for="x in view.runs" :key="x.id" :aria-current="x.id===run?.id" :disabled="posting" @click="choose(String(x.id))"><strong>{{modes[x.mode]}} · #{{x.id}}</strong><small>{{quoteTime(x.at).slice(5,16)}} · {{statusLabel(x.status)}}</small></button>
    </section>
    <article class="card" :key="run?.id">
     <p v-if="!run">选择研究方向，输入问题后发起首次委托。</p>
     <template v-else>
      <div class="line"><h2>{{modes[run.mode]}} · #{{run.id}}</h2><span class="pill" :class="{ok:run.status==='success',bad:run.status==='failed',warn:run.status==='partial'}">{{statusLabel(run.status)}}</span></div>
       <small>{{report?.origin?'追问发起':report?.reassessment?'重判发起':'研究截止'}} {{quoteTime(run.at)}} · 北京时间</small>
      <p v-if="isActive(run.status)" role="status">研究中，正在跟踪原运行…</p>
      <p v-else-if="!report||!finding" class="gap">{{view.issue||'未取得完整结论，没有正式发布。可刷新记录或重新委托。'}}</p>
      <template v-else>
       <p v-if="run.status==='partial'" class="gap">仅展示已完成部分，未正式发布。</p>
       <small> · 取数窗口至 {{report.window_end||'未记录'}} · 适用日 {{report.for_date||'未确定'}} · {{report.steps}} 步计算</small>
       <div v-if="report.reassessment&&finding.revision" class="use">
        <strong>{{report.reassessment.historical?'历史重判':'盘中影子'}} · {{finding.revision.choice==='maintain'?'维持':'调整'}}上证收盘预期</strong>
        <p>#{{report.reassessment.prior}} {{quoteTime(report.reassessment.prior_anchor)}} → #{{report.reassessment.source}} {{quoteTime(report.reassessment.anchor)}}</p>
        <p>{{pct(report.reassessment.baseline[finding.revision.code])}} → {{pct(finding.revision.point_pct)}} · {{finding.revision.reason}}</p>
        <small>冻结资料截至 {{quoteTime(report.reassessment.cutoff)}}，未向模型提供本次原判断或后续结果，不计正式评分。</small>
        <template v-if="pair"><p>同期原预测 {{pct(pair.original_pct)}} · 重判 {{pct(pair.revised_pct)}} · 实际 {{pct(pair.actual_pct)}}</p>
         <p v-if="pair.original_error_pp!=null&&pair.revised_error_pp!=null">绝对误差 {{pair.original_error_pp.toFixed(3)}} → {{pair.revised_error_pp.toFixed(3)}} 个百分点</p>
         <small>{{pairLabel(pair)}}。同截止不等于输入材料完全相同。</small></template>
        <p v-else-if="!loading" class="gap">对照暂不可用，请刷新记录。</p>
       </div>
        <div v-if="report.origin" class="use line">同截止对照 · {{quoteTime(report.origin.cutoff)}} · {{report.origin.input_count}} 份原始资料<button class="btn" @click="choose(String(report.origin.run_id))">回看 #{{report.origin.run_id}}</button></div>
        <template v-for="(c,i) in report.coverage" :key="i"><p class="gap" v-if="c.board">{{c.board}} · 按 {{c.effective}} 固定成分回顾，行情覆盖 {{c.instruments}} / {{c.expected}} 只。不能视为各历史日实际名单。</p></template>
        <h3>{{report.question}}</h3><p>{{finding.conclusion}}</p>
        <details v-if="report.coverage?.length"><summary>原始资料覆盖 · {{report.coverage.length}} 份</summary>
         <div class="use" v-for="(c,i) in report.coverage" :key="i">
          <strong>{{c.dataset==='limit_events'?'涨跌停及炸板事件':(c.kind==='stock'?'个股':c.kind==='board'?'板块':'指数')+(c.dataset==='daily_bars'?'日线':'半小时线')}}</strong> · {{c.first?`${c.first} 至 ${c.last}`:'未记录交易窗口'}}
          <p>{{c.instruments}} 个标的 · {{c.rows}} 条记录<span v-if="c.missing_rows"> · 缺 {{c.missing_rows}} 条</span><span v-if="c.missing_prev_close"> · {{c.missing_prev_close}} 条无可比前收</span></p>
         </div><small>输入覆盖不等于最终计算样本。多份资料可能重叠，不能直接相加。</small>
        </details>
        <div v-if="finding.citations?.length" class="use"><div class="line"><strong>结论数值 · {{finding.citations.length}} 项</strong><button class="btn end" :disabled="verifying" @click="verify">{{verifying?'正在复算…':'复算引用数值'}}</button></div><p v-if="verification" role="status">{{verification}}</p><small>仅核对结论引用与原计算结果，不代表推断成立。复算不调用模型。</small></div>
        <button v-if="report.can_follow&&!parent" class="btn" :disabled="posting||!view.enabled||!view.shadow_modes?.[run.mode]" @click="follow">用同一批资料追问</button>
       <p class="gap"><b>判断边界</b>　{{finding.gaps}}</p>
       <details v-if="finding.case_uses?.length" open><summary>历史案例如何影响判断</summary><div v-for="u in finding.case_uses" :key="u.claim_id" class="use"><strong>{{decisions[u.decision]}} · #{{u.claim_id.split(':')[1]}} · {{u.claim_id.split(':')[2]}}</strong><p>{{u.impact}}</p><small>{{u.reason}}</small>
         <div class="line"><small :class="{gap:!links.some(x=>x.claim_id===u.claim_id&&x.state==='current')}">{{loading?'核对引用中…':linkState(links.find(x=>x.claim_id===u.claim_id&&x.decision===u.decision))}}</small><RouterLink :to="{query:{tab:'outcomes',claim:u.claim_id}}">查看原判断 #{{u.claim_id.split(':')[1]}}</RouterLink></div>
       </div></details>
       <details><summary>样本与反例</summary><p>{{finding.population}}</p><p>{{finding.counterexample}}</p></details>
       <details :open="!!finding.forecast"><summary>什么会推翻判断</summary><p>{{finding.invalidation}}</p></details>
      </template>
     </template>
    </article>
   </div>
  </template>
  <section v-if="checking&&outcomes" class="card">
   <div class="line"><h2>按适用日核验</h2><label class="field"><select v-model="day" aria-label="适用日期"><option v-for="d in days" :key="d">{{d}}</option></select></label><small class="end">核验截至 {{quoteTime(outcomes.checked_at||'')}}</small></div>
    <p v-if="outcomes.issue||outcomes.requested>outcomes.done" class="gap">仍有事件待处理，当前结果可能更新。</p>
    <details v-else-if="quality&&changes.length" :key="day" class="use"><summary>盘前调整效果 · {{changes.length}} 个指数</summary>
     <p v-for="x in changes" :key="x.code"><strong>{{names[x.code]||x.code}}</strong> · 盘后 {{x.parent_run_id?'#'+x.parent_run_id:'未记录'}} → 盘前 #{{x.run_id}}<br>{{changeSummary(x)}}</p>
     <small>概率误差按收涨概率的 Brier 分数计算，越小越好。全期正式判断已核 {{quality.scored}} 条，仅覆盖 {{quality.distinct_scored_dates}} 个交易日；待核 {{quality.pending}} 条，不可核 {{quality.unverified}} 条。</small>
    </details>
    <p v-else-if="!quality&&!loading" class="gap">调整对照暂不可用，仍可查看各次核验。</p>
    <RouterLink v-if="source" :to="{query:{tab:'outcomes'}}">返回全部判断</RouterLink>
    <p v-else class="muted">最近 100 条判断 · 同一交易日不同版本并非独立样本。未触发、待核验和不可核不计命中。</p>
   <p v-if="!judgments.length">暂无已登记判断。</p>
    <div class="checks"><details v-for="j in judgments" :key="j.claim_id" :open="!!source">
    <summary><span>{{names[j.claim.code]||j.claim.code}} · #{{j.run_id}} <small>{{j.domain==='market'?'正式':j.domain==='entry_range'?'入池观察':j.domain==='disclosure_shadow'?(j.claim_id.startsWith('watch-')?'自选披露':'价值披露'):'影子'}}</small></span><span class="pill" :class="{ok:j.revisions[0]?.status==='supported',bad:j.revisions[0]?.status==='refuted',warn:j.revisions[0]?.status==='mixed'}">{{j.domain==='disclosure_shadow'&&j.revisions[0]?.status==='supported'?'已见首发':verdict(j.revisions[0]?.status)}}</span></summary>
     <div class="body"><small>原判断 · {{quoteTime(j.claim.published_at)}}</small><p>{{claimTitle(j)}}</p>
      <ForecastCases v-if="j.domain==='market'" :claim="j.claim_id" />
     <div v-for="v in j.revisions" :key="v.revision" class="use"><small>第 {{v.revision}} 版 · {{quoteTime(v.observed_at)}} · {{verdict(v.status)}}</small>
      <template v-if="j.domain==='disclosure_shadow'"><p>{{filingResult(v.result.reason)}}</p><p v-for="(event,i) in v.result.events" :key="i">{{event.disclosure_day}} · {{event.kind==='report'?'定期报告':'更正'}} · {{event.text_indexed?'有正文索引':'无正文索引'}}</p></template>
      <template v-else-if="j.domain==='entry_range'"><p v-if="openingNote(v.result)">{{openingNote(v.result)}}</p><p>{{entryResult(v.result.reason)}}<span v-if="v.result.low!=null&&v.result.high!=null"> · {{v.result.low.toFixed(2)}}–{{v.result.high.toFixed(2)}} 元</span></p></template>
      <p v-else-if="j.domain==='intraday_shadow'&&v.status==='compared'">实际收盘 {{pct(v.result.actual_pct)}} · 绝对误差 {{v.result.original_error_pp?.toFixed(3)}} → {{v.result.revised_error_pp?.toFixed(3)}} 个百分点。仅作同截止对照。</p>
      <p v-else-if="v.result.actual_pct!=null">实际收盘 <b :class="v.result.actual_pct>0?'hs-up':v.result.actual_pct<0?'hs-down':''">{{pct(v.result.actual_pct)}}</b> · 方向{{v.result.direction_hit?'符合':'不符'}} · 区间{{v.result.interval_hit?'覆盖':'未覆盖'}}</p>
      <p v-else-if="v.result.benchmark_return!=null">基准 {{pct(v.result.benchmark_return)}} · 个股 {{pct(v.result.stock_return)}}</p>
      <p v-else>{{v.status==='pending'?'等待适用日收盘':'缺少可比行情或完整记录'}}</p>
     </div></div>
   </details></div>
  </section>
 </div>
</template>

<style scoped>
.research{font-variant-numeric:tabular-nums;overflow-wrap:anywhere;line-height:1.65;font-size:14px}
h1,h2,h3{margin:0;line-height:1.45}h1{font-size:21px}h2{font-size:16px}h3{font-size:16px;margin-top:16px}p{margin:9px 0;white-space:pre-wrap}small,.muted{font-size:12px;color:var(--hs-text-secondary)}
.line,.switch,summary{display:flex;align-items:center;gap:10px;flex-wrap:wrap}header{margin-bottom:16px}.end{margin-left:auto}.switch{gap:4px}.switch [aria-pressed=true],.history [aria-current=true]{background:var(--hs-accent-soft);color:var(--hs-accent-text);border-color:var(--hs-accent-border)}
textarea{display:block;box-sizing:border-box;resize:vertical;width:100%;font:inherit;border-radius:7px;background:var(--hs-bg-inset);color:var(--hs-text-primary);border:1px solid var(--hs-border-strong);margin:12px 0;padding:10px 12px}
.layout,.checks{display:grid;grid-template-columns:216px minmax(0,1fr);gap:16px;align-items:start}.checks{grid-template-columns:repeat(2,minmax(0,1fr));gap:10px}.history{max-height:640px;overflow:auto}.history h2{margin-bottom:10px}.history button{display:grid;text-align:left;border:1px solid transparent;gap:3px;border-radius:7px;width:100%;padding:10px;color:inherit;background:none;font:inherit;cursor:pointer}.history button:hover{background:var(--hs-bg-surface-hover)}
.gap{color:var(--hs-status-warn)}details{border-top:1px solid var(--hs-border-subtle);margin-top:12px}summary{cursor:pointer;min-height:44px;font-weight:600;gap:6px}summary::before{content:'›';color:var(--hs-accent-text);font-size:20px}details[open]>summary::before{transform:rotate(90deg)}.use{background:var(--hs-bg-inset);padding:12px;border-radius:7px;margin:6px 0}.checks details{border:1px solid var(--hs-border-subtle);border-radius:7px;padding:4px 12px;margin:0}.checks summary .pill{margin-left:auto}.loading{min-height:140px;background:var(--hs-bg-inset)}
:focus-visible{outline:2px solid var(--hs-accent);outline-offset:2px}
@media(max-width:767px){.layout,.checks{grid-template-columns:minmax(0,1fr);gap:10px}.history{max-height:177px}.layout .card{margin-bottom:0}.btn,.field select{min-height:44px}.btn{padding:0 10px}.line{gap:7px}.checks details{padding:4px 8px}header .end{margin-left:0}header .switch{order:3;width:100%}header h1{margin-right:auto}}
</style>
