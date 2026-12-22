<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { apiClient, type ApiResult } from '../api/client';
import { quoteOf, rangeDates, type FuturesBar, type QuoteSummary } from '../api/futures';
import { linkedDay, NEWS_BIAS } from '../utils/briefing';
import { beijingTime, num } from '../utils/format';
import { TOPIC_VERDICT_ORDER, verdictLabel, type TopicListRow } from '../utils/topic-chart';

const props = defineProps<{ day: string; historical: boolean; refreshKey: number }>();
interface Story {
  id: string; title: string; summary: string; source_name: string; published_at: string | null;
  expires_at: string | null; direction: string; impact_note: string; impact_level: string; codes: string[];
}
interface News {
  target_date: string; captured_at: string; status: string; stale: boolean; items: Story[];
}
interface Topics { date: string; topics: TopicListRow[] }
const metals = [
  ['CUZL.SHF', '沪铜'], ['ALZL.SHF', '沪铝'], ['AUZL.SHF', '沪金'], ['LCZL.GFE', '碳酸锂'],
] as const;
const news = ref<ApiResult<News | null>>();
const topics = ref<ApiResult<Topics>>();
const quotes = ref<Record<string, QuoteSummary | null>>({});
const prices = computed(() => metals.map(([code, label]) => {
  const quote = quotes.value[code];
  const bar = quote?.latest;
  return { code, label, bar, pct: quote?.changePct, source: bar?.channel === 'hithink_futures' ? '同花顺' : bar?.channel || '来源未记',
    empty: quote === null ? '行情读取失败' : quote ? '近一个月无收盘价' : '读取中…' };
}));
const retry = ref(0);
const asOf = ref(0);
watch(() => [props.day, props.historical, props.refreshKey, retry.value], (_, __, cleanup) => {
  let active = true;
  cleanup(() => { active = false; });
  news.value = undefined;
  topics.value = undefined;
  quotes.value = {};
  const day = linkedDay(props.day);
  if (!day) return;
  asOf.value = Math.min(Date.now(), Date.parse(`${day}T23:59:59.999+08:00`));
  void apiClient.get<News | null>(`/api/market-news?date=${day}`).then(r => { if (active) news.value = r; });
  void apiClient.get<Topics>(`/api/workbench/topics?date=${day}`).then(r => { if (active) topics.value = r; });
  const { start } = rangeDates('1M', day);
  for (const [code] of metals) {
    void apiClient.get<{bars: FuturesBar[]}>(`/api/market/bars?code=${code}&freq=futures_day&stored_only=1&start=${start}&end=${day}`).then(r => {
      if (!active) return;
      quotes.value[code] = r.ok ? quoteOf((r.data?.bars ?? []).filter(b => b.bar_date <= day)) : null;
    });
  }
}, { immediate: true });

const snapshot = computed(() => news.value?.ok && news.value.data?.target_date === props.day ? news.value.data : null);
const weight: Record<string, number> = { high: 3, medium: 2, low: 1 };
const stories = computed(() => (snapshot.value?.items ?? [])
  .filter(s => s.published_at && Date.parse(s.published_at) <= Math.min(asOf.value, Date.parse(snapshot.value!.captured_at)) && s.source_name)
  .map(s => ({ ...s, expired: !!s.expires_at && Date.parse(s.expires_at) <= asOf.value }))
  .sort((a, b) => Number(a.expired) - Number(b.expired) || (weight[b.impact_level] ?? 0) - (weight[a.impact_level] ?? 0)
    || Date.parse(b.published_at!) - Date.parse(a.published_at!)).slice(0, 3));
const rows = computed(() => topics.value?.ok && topics.value.data?.date === props.day ? topics.value.data.topics ?? [] : []);
const published = computed(() => rows.value.filter(t => t.latest_date === props.day && t.verdict_count > 0));
const failed = computed(() => news.value?.ok === false || topics.value?.ok === false || Object.values(quotes.value).includes(null));
function verdicts(t: TopicListRow) {
  return TOPIC_VERDICT_ORDER.filter(v => t.verdict_counts?.[v]).map(v => `${verdictLabel(v)} ${t.verdict_counts[v]}`).join(' · ');
}
</script>

<template>
  <section class="card home-events" aria-label="消息与产业变化">
    <div class="events-head">
      <h2>消息与产业变化</h2>
      <small class="muted num">{{ historical ? '历史回看 · ' : '' }}{{ day }}</small>
      <button v-if="failed" class="btn small" type="button" @click="retry++">重新读取</button>
    </div>
    <div class="events-grid">
      <section>
        <div class="events-head"><h3>重点消息</h3><RouterLink :to="{ path: '/news', query: { date: day } }">全部消息 →</RouterLink></div>
        <p v-if="!news" role="status">正在读取消息…</p>
        <p v-else-if="!news.ok || snapshot?.status === 'failed'" class="hs-danger">消息读取或采集失败</p>
        <p v-else-if="!snapshot">所选日暂无消息记录</p>
        <template v-else>
          <small class="muted">采集于 <span class="num">{{ beijingTime(snapshot.captured_at) }}</span>{{ snapshot.status === 'partial' ? ' · 部分覆盖' : '' }}{{ snapshot.stale && !historical ? ' · 未更新' : '' }}</small>
          <p v-if="!stories.length">暂无可核发布时间和来源的消息</p>
          <article v-for="s in stories" :key="s.id">
            <small class="muted"><span class="num">{{ beijingTime(s.published_at) }}</span> · {{ s.source_name }}
              <span v-if="s.expired"> · 已过期</span><span v-else-if="s.direction !== 'unknown' && NEWS_BIAS[s.direction]"> · {{ NEWS_BIAS[s.direction] }}</span>
            </small>
            <strong>{{ s.summary?.startsWith(s.title) ? s.summary : s.title }}</strong>
            <p v-if="!s.expired && s.impact_note">{{ s.impact_note }}</p>
            <small v-if="s.codes?.length">关联 {{ s.codes.join('、') }}</small>
          </article>
        </template>
      </section>
      <section>
        <div class="events-head"><h3>商品主连</h3><RouterLink to="/futures">期货行情 →</RouterLink></div>
        <small class="muted">已入库收盘价 · 较前一条收盘 · 旧价标交易日</small>
        <div v-for="{ code, label, bar, pct, source, empty } in prices" :key="code" class="metal num">
          <RouterLink :to="{ path: '/futures', query: { code } }">{{ label }}</RouterLink>
          <template v-if="bar">
            <b>{{ num(bar.close) }}</b>
            <span v-if="pct != null" :class="{ 'hs-up': pct > 0, 'hs-down': pct < 0 }">{{ pct > 0 ? '+' : '' }}{{ pct.toFixed(2) }}%</span>
            <span v-else>缺前收</span>
            <small class="muted">{{ bar.bar_date !== day ? '旧 ' : '' }}{{ bar.bar_date.slice(0,4) === day.slice(0,4) ? bar.bar_date.slice(5) : bar.bar_date }} · {{ source }}</small>
          </template>
          <span v-else class="empty">{{ empty }}</span>
        </div>
        <div class="events-head topics"><h3>产业主题 · A 股</h3><RouterLink :to="{ path: '/topics', query: { date: day } }">主题研究 →</RouterLink></div>
        <p v-if="!topics" role="status">正在读取研究…</p>
        <p v-else-if="!topics.ok" class="hs-danger">主题研究读取失败</p>
        <p v-else-if="!published.length">所选日暂无已发布的主题结论</p>
        <div v-else class="topic-list">
          <RouterLink v-for="t in published" :key="t.topic_code" :to="{ path: '/topics', query: { date: day, code: t.topic_code } }">
            <strong>{{ t.name }}</strong> {{ verdicts(t) }}<small v-if="t.run_status === 'partial'"> · 部分</small>
          </RouterLink>
        </div>
        <small v-if="published.length && published.length < rows.length" class="muted">尚有 {{ rows.length - published.length }} 个主题无结论</small>
      </section>
    </div>
  </section>
</template>

<style scoped>
.home-events { overflow-wrap:anywhere; line-height:1.55; font-size:14px }
.events-head { display:flex; gap:8px; align-items:center; flex-wrap:wrap; margin-bottom:6px }
h2, h3, p { margin:0 }
h2 { font-size:16px } h3 { font-size:14px }
.events-head a, button { margin-left:auto }
a { color:var(--hs-accent-text); font-size:13px }
a:hover { text-decoration:underline }
.events-grid { display:grid; grid-template-columns:1.2fr 1fr; gap:20px; margin-top:12px }
section { min-width:0 }
article { padding:9px 0; border-top:1px solid var(--hs-border-subtle); margin-top:6px }
article strong { display:block; margin:3px 0 }
p, .empty { font-size:13px; color:var(--hs-text-secondary) }
.metal { display:grid; grid-template-columns:1fr 1fr 1fr 1.9fr; gap:6px; text-align:right; align-items:center; padding:6px 0; border-bottom:1px solid var(--hs-border-subtle); font-size:13px }
.metal a { text-align:left }
.empty { grid-column:2/-1 }
.topics { margin-top:14px }
.topic-list { display:grid; grid-template-columns:repeat(2,minmax(0,1fr)); gap:6px }
.topic-list strong { color:var(--hs-text-primary) }
@media(max-width:960px) { .events-grid { grid-template-columns:1fr; gap:12px } }
@media(max-width:440px) { .metal { grid-template-columns:1fr 1fr 1fr } .metal small { grid-column:1/-1; text-align:right } }
</style>
