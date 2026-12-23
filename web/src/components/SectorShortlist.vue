<script lang="ts">
export interface SectorReview {
  status: 'complete' | 'failed' | 'pending';
  items: {code:string; rank:number; reason:string; risk:string; condition:string; plan?:{entry_score:number}}[];
  shortfall: string;
  error?: string;
  agent_id?: string;
  version_no?: number;
}
</script>

<script setup lang="ts">
import { computed } from 'vue';
import { rankedReview } from '../utils/home-stocks';
import { summarizeSector, type SectorSource } from '../utils/sector-overview';
import { namedText } from '../utils/instrument-names';
import { openMarketDrawer } from '../utils/market-drawer';

const props = defineProps<{review:SectorReview; branches:SectorSource[]; applies:string; run:string}>();
const stocks = computed(() => new Map(summarizeSector(props.branches).stocks.map(s => [s.code,s])));
const selected = computed(() => rankedReview(props.review).filter(item => stocks.value.has(item.code)));
const others = computed(() => (props.review.items ?? []).filter(item => item.rank === 0 && stocks.value.has(item.code)));
function showMarket(code:string) {
  openMarketDrawer({code, name:stocks.value.get(code)?.name || code, kind:'stock'});
}
</script>

<template>
  <section class="shortlist" aria-label="主 Agent 精选" :key="run">
    <header>
      <h2>主 Agent 精选</h2>
      <span class="num" v-if="applies">适用 {{ applies }}</span>
      <span class="meta">批次 #{{ run }}<template v-if="review.agent_id"> · Agent #{{ review.agent_id }}</template><template v-if="review.version_no"> v{{ review.version_no }}</template></span>
    </header>
    <p v-if="review.status === 'pending'" role="status">等待各派提交及主 Agent 复核，精选名单尚未发布。</p>
    <p v-else-if="review.status === 'failed'" role="alert">主 Agent 复核失败，暂无精选结果。{{ review.error }}</p>
    <template v-else-if="review.status === 'complete'">
      <p class="count num">逐股复核 {{review.items.length}} 只 · 精选 {{selected.length}} 只</p>
      <div v-if="selected.length" class="choices">
        <article v-for="item in selected" :key="item.code">
          <button type="button" :aria-label="`查看${stocks.get(item.code)?.name}行情`" @click="showMarket(item.code)">
            <span class="rank num">{{ item.rank }}</span>
            <strong>{{ stocks.get(item.code)?.name }}</strong><small class="num">{{ item.code }} ↗</small>
          </button>
          <p>{{ namedText(item.reason || '未记录关注依据') }}</p>
          <p class="rule"><b>介入</b><span>{{ namedText(item.condition || '未记录介入条件') }}</span></p>
          <p class="rule risk"><b>风险</b><span>{{ namedText(item.risk || '未记录风险') }}</span></p>
        </article>
      </div>
      <p v-else-if="!rankedReview(review).length">本次已复核，暂无入选标的。</p>
      <p v-if="selected.length < rankedReview(review).length" role="alert">部分精选标的缺少已完成的派别来源，暂不展示。</p>
      <p v-if="review.shortfall" class="explanation">{{ namedText(review.shortfall) }}</p>
      <details v-if="others.length">
        <summary>未入选 · {{ others.length }} 只逐股复核</summary>
        <article v-for="item in others" :key="item.code">
          <button type="button" @click="showMarket(item.code)"><strong>{{ stocks.get(item.code)?.name }}</strong><small class="num">{{ item.code }} ↗</small></button>
          <p>{{ namedText(item.reason || '未记录未选原因') }}</p>
          <p v-if="item.condition">关注条件 · {{ namedText(item.condition) }}</p>
          <p v-if="item.risk">风险 · {{ namedText(item.risk) }}</p>
        </article>
      </details>
    </template>
  </section>
</template>

<style scoped>
.shortlist{margin:14px 0 18px;color:var(--hs-text-secondary);font-size:13px;line-height:1.6;overflow-wrap:anywhere}
header,button{display:flex;align-items:center;flex-wrap:wrap;gap:4px 8px}
header,small{font-size:12px}.meta{margin-left:auto}h2{margin:0;font-size:17px}h2,strong{color:var(--hs-text-primary)}
.choices{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,265px),1fr));gap:10px;margin-top:10px}
.choices article{padding:12px 14px;border-radius:var(--hs-radius-panel);background:var(--hs-bg-inset);border:1px solid var(--hs-border-subtle)}
.choices article:first-child{border-color:var(--hs-accent-border);background:var(--hs-accent-soft)}
button{cursor:pointer;color:inherit;background:none;border:none;padding:0;font:inherit;text-align:left}button:hover strong,summary,.rule b{color:var(--hs-accent-text)}
.rank{font-weight:700;background:var(--hs-accent);color:var(--hs-on-accent);border-radius:5px;min-width:22px;text-align:center}strong{font-size:16px}
p{margin:7px 0 0}.rule{display:grid;grid-template-columns:32px 1fr;gap:4px}.risk b,[role=alert]{color:var(--hs-status-danger)}.explanation{color:var(--hs-status-warn)}
summary{cursor:pointer;padding:9px 0}details article{border-top:1px solid var(--hs-border-subtle);padding:10px 0}
@media(max-width:767px){.choices{grid-template-columns:minmax(0,1fr)}.meta{margin-left:0}button,summary{min-height:44px}.choices article{padding:8px 12px 12px}}
</style>
