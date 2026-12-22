<script setup lang="ts">
import { computed } from 'vue';
import { planExpired, type EntryPlan } from '../api/entry-check';
import { quoteTime } from '../api/manual-research';
const props = defineProps<{ rows:EntryPlan[]; replay?:boolean; now:Date }>();
const items = computed(() => props.rows.map(r => ({...r, expired:planExpired(r, props.now)})));
</script>

<template>
  <p class="hs-note">{{ replay ? '原号回看 · ' : '' }}仅供观察，非买点。过期计划仅供回看，不自动移除关注来源。</p>
  <article v-for="r in items" :key="r.entry_id">
    <div class="plan-line">
      <strong>{{ r.name || '名称待核' }} <span class="hs-code">{{ r.code }}</span></strong>
      <span>{{ r.label || '来源' }} · #{{ r.entry_id }}</span>
      <span class="pill" :class="{warn:r.expired || r.decision !== 'ready'}">{{ r.expired ? '已过期 · ' : '' }}{{ r.decision === 'ready' ? '观察计划' : r.decision === 'verify' ? '资料待核' : '未完成' }}</span>
      <strong>适用交易日 {{ r.for_date || '待核' }}</strong>
      <RouterLink v-if="!replay && r.run_id" :to="{name:'entry',query:{run_id:r.run_id}}">回看 #{{ r.run_id }}</RouterLink>
    </div>
    <p v-if="r.focus"><strong>观察重点：</strong>{{ r.focus }}</p>
    <p>观察条件：{{ r.condition || '待核' }}</p>
    <p>取消观察：{{ r.invalidation || '待核' }}</p>
    <p class="hs-body-text">依据：{{ r.reason || '未记录' }}</p>
    <p v-if="r.gaps?.length" class="hs-danger">缺口：{{ r.gaps.join('；') }}</p>
    <p class="hs-note">计划日 {{ r.day || '—' }} · {{ r.price > 0 ? r.price : '—' }} · 行情截至 {{ quoteTime(r.quote_at) }} · {{ r.source_ref || '未记录来源' }}</p>
  </article>
  <p v-if="!rows.length" class="hs-note">暂无观察计划。</p>
</template>

<style scoped>
article { border-top:1px solid var(--hs-border-subtle); padding:10px 0 }
.plan-line { display:flex; flex-wrap:wrap; align-items:center; gap:6px 16px }
@media(max-width:767px) {
  .plan-line { display:grid; justify-items:start; grid-template-columns:minmax(0,1fr) }
  a { display:flex; align-items:center; min-height:44px }
}
</style>
