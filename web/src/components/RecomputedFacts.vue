<script setup lang="ts">
import type { CaseImpact, StudyNote } from '../utils/market-report';
defineProps<{ label: string; items?: string[]; impact?: CaseImpact | null; study?: StudyNote | null }>();
</script>

<template>
  <details v-if="study" class="recomputed">
    <summary>{{ label }} · 研究假设：{{ study.decision }}</summary>
    <p><strong>取舍理由</strong> · {{ study.reason }}</p>
    <p>原假设 · {{ study.hypothesis }}</p>
    <p>反例或局限 · {{ study.counter }}</p>
    <div class="num">{{ study.window.basis }} · {{ study.window.first }} 至 {{ study.window.last }}</div>
    <div class="num">输入 {{ study.window.rows }} 条 / 请求 {{ study.window.requested }} 条<span v-if="study.window.rows < study.window.requested"> · 样本不足</span></div>
    <p v-if="study.window.continuity === 'gap'">样本有断档，不能把断档前后两条记录当作相邻交易日。</p>
    <p v-else-if="study.window.continuity === 'unknown'">交易日连续性未核实。</p>
    <small>输入条数不等于符合假设的次数。取舍是 Agent 的判断，不是验证结果。</small>
  </details>
  <div v-if="impact?.run_id && impact.revision && impact.reason" class="recomputed">
    <strong>{{ label }} · 历史判断取舍：{{ impact.decision }}</strong>
    <p>{{ impact.reason }}</p>
    <small class="num">原运行 #{{ impact.run_id }} · 适用 {{ impact.for_date }} · 核验第 {{ impact.revision }} 版</small>
  </div>
  <details v-if="items?.length" class="recomputed">
    <summary>{{ label }} · 数值复算 {{ items.length }} 条</summary>
    <ul class="num"><li v-for="item in items" :key="item">{{ item }}</li></ul>
    <small>仅复核引用的计算结果，不代表判断已经得到验证。</small>
  </details>
</template>

<style scoped>
.recomputed { margin-block: 8px; color: var(--hs-text-secondary); font-size: 13px; overflow-wrap: anywhere; }
.recomputed p { margin: 4px 0; line-height: 1.65; color: var(--hs-text-primary); }
summary { cursor: pointer; padding-block: 6px; color: var(--hs-accent); }
ul { margin: 4px 0; padding-left: 20px; color: var(--hs-text-primary); line-height: 1.7; font-variant-numeric: tabular-nums; }
@media(max-width: 767px) { summary { padding-block: 13px; } }
</style>
