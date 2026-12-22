<script setup lang="ts">
import {computed} from 'vue';
import {signedPct,type Pulse} from '../utils/home-market';
const props=defineProps<{pulse:Pulse;time:string}>();
const total=computed(()=>{const {up,down,flat}=props.pulse;return up!=null&&down!=null&&flat!=null?up+down+flat:0});
const volume=computed(()=>{const p=props.pulse;return p.turnover!=null&&p.previous_turnover&&p.previous_turnover>0?(p.turnover/p.previous_turnover-1)*100:null});
const pace=computed(()=>props.pulse.turnover_pace);
function yi(value:number){return (value/1e8).toLocaleString('zh-CN',{maximumFractionDigits:0})}
function amountChange(value:number){return `${value>0?'放量':value<0?'缩量':'持平'} ${yi(Math.abs(value))} 亿`}
const brokenRate=computed(()=>{const {broken,limit_up}=props.pulse;return broken!=null&&limit_up!=null&&broken+limit_up>0?(100*broken/(broken+limit_up)).toFixed(1)+'%':null});
</script>
<template>
<section class="pulse card num" aria-label="市场全景">
  <div class="stats">
    <div class="breadth"><div class="title">市场广度 <strong v-if="total">{{((pulse.up??0)/total*100).toFixed(1)}}% 上涨</strong></div>
      <div v-if="total" class="distribution" aria-hidden="true"><i :style="{width:(pulse.up??0)/total*100+'%'}"></i><i :style="{width:(pulse.down??0)/total*100+'%'}"></i></div>
      <div class="counts"><span class="up">涨 {{pulse.up??'—'}}</span><span>平 {{pulse.flat??'—'}}</span><span class="down">跌 {{pulse.down??'—'}}</span></div>
    </div>
    <div><div class="title">{{pulse.stock_coverage?'沪深京样本成交额':'A 股成交额 · 沪深京'}}</div><b>{{pulse.turnover==null?'—':yi(pulse.turnover)}}</b> 亿
      <div v-if="pulse.stock_coverage" class="muted">腾讯行情 · 覆盖 {{pulse.stock_coverage.covered}} / {{pulse.stock_coverage.total}} 只</div>
      <div v-if="volume!=null">较上日 {{signedPct(volume)}} · {{amountChange(pulse.turnover!-pulse.previous_turnover!)}}</div>
      <div v-else-if="!pace" class="muted">{{pulse.turnover==null?'全 A 行情待更新':'暂无可核同期成交额'}}</div>
    </div>
    <div><div class="title">涨停 / 跌停{{pulse.limit_basis==='eastmoney_hs'?' · 沪深':''}}</div><b class="up">{{pulse.limit_up??'—'}}</b> / <b class="down">{{pulse.limit_down??'—'}}</b><div>最高连板 {{pulse.streak??'—'}} 板</div></div>
    <div><div class="title">炸板率</div><b>{{brokenRate??'—'}}</b><div>炸板 {{pulse.broken??'—'}} 家</div></div>
  </div>
  <details v-if="pace" class="pace">
    <summary><span>沪深 A 指 · {{pace.time}}　<strong>{{yi(pace.current)}} 亿</strong></span><span>上日同期 {{yi(pace.previous)}} 亿</span><span><strong :class="pace.current>pace.previous?'up':pace.current<pace.previous?'down':''">{{signedPct((pace.current/pace.previous-1)*100)}}</strong>　{{amountChange(pace.current-pace.previous)}}</span><span v-if="pace.estimate">预计全天 {{yi(pace.estimate)}} 亿</span></summary>
    <p>对比 {{pace.previous_day}} {{pace.time}}。腾讯行情上证 A 股指数与深证 A 股指数合计，不含北交所。{{pace.estimate?`按近期 ${pace.samples} 个交易日同期占全天成交额比例的中位数估算，尾盘放量可能造成偏差。`:'开盘满 15 分钟且有至少 3 个完整历史样本后估算全天。'}}</p>
  </details>
  <footer><span>{{pulse.as_of?`行情截至 ${time}`:'行情时点待核'}}</span><details v-if="pulse.gaps?.length"><summary>{{pulse.gaps.length}} 项数据提示</summary><div v-for="g in pulse.gaps" :key="g">{{g}}</div></details></footer>
</section>
</template>
<style scoped>
.pulse{padding:14px 16px 9px;font-size:13px}.stats{display:grid;grid-template-columns:2fr 1.3fr 1fr .95fr;gap:16px}.stats>div+div{border-left:1px solid var(--hs-border-subtle);padding-left:18px}.title,.counts,footer{display:flex;justify-content:space-between;align-items:baseline;gap:4px;flex-wrap:wrap}.title,footer{color:var(--hs-text-secondary)}.title strong{color:var(--hs-text-primary)}b{font-size:22px;line-height:1.65}.up{color:var(--hs-market-up)}.down{color:var(--hs-market-down)}.distribution{display:flex;justify-content:space-between;height:9px;background:var(--hs-border-subtle);border-radius:4px;overflow:hidden;margin:14px 0 11px}.distribution i{background:var(--hs-market-up)}.distribution i+i{background:var(--hs-market-down)}.counts{font-weight:600}footer{margin-top:10px;font-size:12px}summary{cursor:pointer;color:var(--hs-status-warn)}@media(max-width:800px){.stats{grid-template-columns:1fr 1fr;gap:12px}.stats .breadth{grid-column:1/-1}.stats>div+div{padding:0;border:0}.stats>div:nth-child(2){grid-column:1/-1;display:flex;gap:6px;flex-wrap:wrap;align-items:baseline}.stats>div:nth-child(2) div:last-child{margin-left:auto}b{font-size:18px}}
.pace{border-top:1px solid var(--hs-border-subtle);padding-top:9px;margin-top:10px}.pace summary{color:var(--hs-text-primary);line-height:1.8}.pace summary span{display:inline-block;margin-right:18px}.pace p{color:var(--hs-text-secondary);margin:6px 0 0;line-height:1.6}
</style>
