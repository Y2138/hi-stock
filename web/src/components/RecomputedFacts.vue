<script setup lang="ts">
import type { CaseImpact } from '../utils/market-report';
defineProps<{ label: string; items?: string[]; impact?: CaseImpact | null }>();
</script>

<template>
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
