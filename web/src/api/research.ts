import { apiClient } from './client';

export const modes = {market_shadow:'大盘研判',trend_shadow:'趋势波段',chip_shadow:'筹码短线',relay_shadow:'情绪接力'} as const;
export type Mode = keyof typeof modes;
export interface Run { id:number; mode:Mode; status:string; day:string; at:string }
interface Finding {
  citations?: {value:number}[];
  revision?:{code:string;choice:'maintain'|'adjust';point_pct:number;reason:string};
  conclusion:string; population:string; counterexample:string; invalidation:string; gaps:string;
  case_uses?: {claim_id:string; decision:'adopt'|'reject'|'defer'; reason:string; impact:string}[];
  forecast?: {code:string; benchmark:string; direction:string; threshold:number};
}
export interface Coverage {kind:string;dataset:string;instruments:number;rows:number;missing_rows:number;missing_prev_close:number;first?:string;last?:string;board?:string;effective?:string;expected?:number}
export interface Desk {
  enabled:boolean; shadow_modes:Record<Mode,boolean>; runs:Run[]; selected?:Run; issue?:string;
  report?: {coverage?:Coverage[];question:string; finding:Finding|null; for_date:string; window_end:string; steps:number;can_follow:boolean;origin?:{run_id:number;cutoff:string;input_count:number};reassessment?:{source:number;prior:number;historical:boolean;anchor:string;prior_anchor:string;cutoff:string;baseline:Record<string,number>}};
}
interface Revision {
  revision:number; status:string; observed_at:string;
  result:{opening?:string;open?:number|null;single_price?:string;original_error_pp?:number;revised_error_pp?:number;low?:number|null;high?:number|null;actual_pct?:number|null; stock_return?:number|null; benchmark_return?:number|null; direction_hit?:boolean|null; interval_hit?:boolean|null; reason:string; events?:{disclosure_day:string;kind:string;text_indexed:boolean}[]};
}
export interface Judgment {
  claim_id:string; run_id:number; domain:string;
  claim:{code:string; kind?:string; published_at:string; for_date:string;source_run?:number;original_pct?:number;revised_pct?:number; report_period?:string; point_pct?:number; low_pct?:number; high_pct?:number; benchmark?:string; direction?:string; threshold?:number;low?:number;high?:number};
  revisions:Revision[];
}
export interface Outcomes {items:Judgment[]; requested:number; done:number; issue:string|null; checked_at:string|null}
export interface Trial {
  history:{revision:number;changed_at:string;validation:Trial['validation']}[];
  scope:string; origin_run?:number; source:string;
  plan:{lesson_id:string;locked_at:string;start:string;holdout_start:string;end:string};
  rule?:{field:'probability'|'point'|'width';min:number;max:number;delta_pp:number;rationale:string;boundary:string;refutation:string};
  validation:{state:string;reason:string;independent:number;counterexamples:number;pending:number;lower_95:number|null;
    windows:{clusters:number;brier_improvement:number;baseline_errors:number;shadow_errors:number}[]};
}
export function trialState(t:Trial['validation']){
  if(t.reason==='user_withdrawn')return '用户已撤回此版本，保留历史，不再继续配对';
  const reasons:Record<string,string>={unconfirmed_protocol:'原提案未确认统一验证协议，不纳入配对',source_revised:'来源已修订或无法核实',incomplete_windows:'验证窗口未结束或仍有待核事件',insufficient_clusters:'独立样本不足',missing_window:'缺少完整验证窗口',window_not_improved:'两窗未同时改善',risk_increased:'方向误判率上升',uncertain_improvement:'改善幅度仍不确定',both_windows_worse:'两窗表现均弱于原判断',paired_holdout_passed:'已通过统计验证，未应用到正式预测'};
  return reasons[t.reason]||'资料冲突或待复核';
}
export interface ForecastChange {
  day:string;code:string;run_id:number;parent_run_id:number;state:string;
  error_gain_pp:number|null;brier_gain:number|null;width_change_pp:number|null;prior_covered:boolean|null;covered:boolean|null;
}
export interface Quality {changes:ForecastChange[];distinct_scored_dates:number;scored:number;pending:number;unverified:number}
export function changeSummary(x:ForecastChange){
  if(x.state==='pending')return '两版均待收盘核验';
  if(x.state==='version_changed')return '角色或模型版本不同，不评价调整效果';
  if(x.state!=='compared'||x.error_gain_pp==null||x.brier_gain==null||x.width_change_pp==null||x.covered==null||x.prior_covered==null)return '缺少可比原版或同一份收盘事实';
  const delta=(gain:number,n:number)=>{const v=Number(gain.toFixed(n));return v===0?'持平':`${v>0?'减少':'增加'} ${Math.abs(v).toFixed(n)}`};
  const pp=(v:number)=>delta(v,3)+(Number(v.toFixed(3))?' 个百分点':'');
  return `绝对误差${pp(x.error_gain_pp)} · 概率误差${delta(x.brier_gain,4)} · 区间宽度${pp(-x.width_change_pp)} · ${x.prior_covered?'覆盖':'未覆盖'} → ${x.covered?'覆盖':'未覆盖'}`;
}
export interface OriginalCases {
  anchor:string;cutoff:string;anchor_probability_pct:number;
  cases:{claim_id:string;for_date:string;point_pct:number;probability_pct:number;same_version:boolean;status:string;outcome?:{actual_pct?:number|null}}[];
}
export interface CaseLink {
  run_id:number;claim_id:string;decision:'adopt'|'reject'|'defer';revision:number;latest_revision:number;state:string;cutoff:string;
}
export const decisions={adopt:'采用',reject:'拒绝',defer:'暂缓'};
export function linkState(x?:CaseLink){
  if(!x)return '无法核实引用版本';
  if(x.state==='current'&&x.revision===x.latest_revision)return `引用第 ${x.revision} 版，仍为当前版本`;
  if(x.state==='revised'&&x.latest_revision>x.revision)return `引用第 ${x.revision} 版，现已修订至第 ${x.latest_revision} 版，请重新核对`;
  return `引用第 ${x.revision} 版，来源暂不可核`;
}
export const desk = {
  links:(target:number|string)=>apiClient.get<CaseLink[]>('/api/ops/research/case-links?'+(typeof target==='number'?`run_id=${target}`:`claim_id=${encodeURIComponent(target)}`)),
  cases:(claim:string)=>apiClient.get<OriginalCases>(`/api/ops/research/cases/${encodeURIComponent(claim)}?original=1`),
  quality:()=>apiClient.get<Quality>('/api/ops/research/quality'),
  comparisons:()=>apiClient.get<{items:IntradayPair[]}>('/api/ops/research/comparisons'),
  withdraw:(id:string,revision:number)=>apiClient.post(`/api/ops/research/trials/${encodeURIComponent(id)}/withdraw`,{revision,confirm:true}),
  verify:(id:number)=>apiClient.post<{cells:number;recomputed:number;run_id:number}>(`/api/ops/research/shadow/${id}/verify`,{}),
  reassess:(id:string)=>apiClient.post<{run_id:string;reused:boolean}>('/api/workbench/analysis/market/trigger',{mode:'intraday_shadow',source_run:Number(id)}),
  trials:()=>apiClient.get<Trial[]>('/api/ops/research/trials'),
  read:(id?:string)=>apiClient.get<Desk>('/api/ops/research/desk'+(id?'?run_id='+encodeURIComponent(id):'')),
  outcomes:(run?:string)=>apiClient.get<Outcomes>('/api/ops/research/outcomes?limit=100'+(run?'&run_id='+encodeURIComponent(run):'')),
  start:(mode:Mode,question:string,parent?:number)=>apiClient.post<{run_id:string; reused:boolean}>(`/api/workbench/analysis/${mode==='market_shadow'?'market':'sector'}/trigger`,{mode,question:question.trim(),...(parent?{source_run:parent}:{})}),
};
export function pct(n?:number|null) {
  if(n==null || !Number.isFinite(n)) return '—';
  return (n>0?'▲ +':n<0?'▼ −':'')+Math.abs(n).toFixed(2)+'%';
}
export interface IntradayPair {
  run_id:number; status:string; historical:boolean; first_for_day:boolean; eligible:boolean;
  original_pct:number|null; revised_pct:number|null; actual_pct:number|null;
  original_error_pp:number|null; revised_error_pp:number|null;
}
export function pairLabel(x:IntradayPair){
  if(x.historical)return '历史回看，不计入实跑样本';
  if(!x.first_for_day)return '非当日首次，不计入样本';
  if(x.status==='pending')return '收盘后核对，当前不计成绩';
  return x.eligible?'当日首次实跑，仅作同截止对照':'缺可比资料，不计入样本';
}
export function verdict(state?:string){
  if(state==='compared')return '已对照';
  if(state==='observed')return '区间重叠';
  const labels:Record<string,string>={pending:'待核验',unknown:'不可核',not_triggered:'未触发',refuted:'被反驳',supported:'符合判断',mixed:'部分符合'};
  return labels[state||'']||'等待对账';
}
export function claimTitle(j:Judgment){
  const c=j.claim;
  if(j.domain==='intraday_shadow')return `盘中原判断 #${c.source_run} ${pct(c.original_pct)} → 影子重判 ${pct(c.revised_pct)}，不计正式评分。`;
  if(j.domain==='entry_range')return `原观察区 ${c.low?.toFixed(2)}–${c.high?.toFixed(2)} 元 · 仅核对价格范围，不代表信号确认、成交或收益。`;
  if(j.domain==='disclosure_shadow')return `观察 ${c.report_period} 定期报告是否在 ${c.for_date}（含）前首次披露；只核对公告目录，不验证经营结论。`;
  if(j.domain==='trend_shadow')return `${c.benchmark} 涨幅超过 ${c.threshold}% 时，预计${c.direction==='underperform'?'跑输':'跑赢'}该指数`;
  return `${c.kind==='preopen'?'盘前':'盘后'} · 预计 ${pct(c.point_pct)}，区间 ${pct(c.low_pct)} 至 ${pct(c.high_pct)}`;
}
export function openingNote(v:Revision['result']){
  const positions:Record<string,string>={inside:'位于观察区内',above:'高于观察区',below:'低于观察区',cross_above:'从前收下方向上跳过整个观察区',cross_below:'从前收上方向下跳过整个观察区'};
  if(!v.opening||!positions[v.opening]||v.open==null)return '';
  const limit=v.single_price==='up'?'一字涨停':v.single_price==='down'?'一字跌停':v.single_price?'全天单价，涨跌停状态不可核':'';
  return `开盘 ${v.open.toFixed(2)} 元 · ${positions[v.opening]}${limit?' · '+limit:''}`;
}
export function entryResult(reason:string){
  const labels:Record<string,string>={awaiting_close:'等待适用日收盘',calendar_unverified:'缺少可核的相邻交易日历',no_valid_bar:'缺少可比日线或成交量',adjustment_unverified:'无法确认与原报价同一复权基准',above_zone:'全天高于观察区',below_zone:'全天低于观察区',overlap:'日内高低范围与观察区重叠'};
  return labels[reason]||'当前不可核';
}
export function filingResult(reason:string){
  const messages:Record<string,string>={report_listed:'已核对首发目录',awaiting_deadline:'等待报告目录',correction_without_original:'仅见更正，未取得首发目录',conflicting_directory:'目录记录存在冲突',not_provably_after_registration:'无法证明在登记后披露',only_later_report_visible:'仅见观察期限后的报告'};
  return messages[reason]||'目录证据不足，不能确定是否已披露';
}
