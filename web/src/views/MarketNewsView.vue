<script setup lang="ts">
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import { NEWS_BIAS as BIAS_LABEL, linkedDay } from '../utils/briefing';
import { useRoute } from 'vue-router';
import UiInput from "../components/forms/UiInput.vue";
import UiSelect from "../components/forms/UiSelect.vue";
import ManualResearchPanel from '../components/ManualResearchPanel.vue';
// 手动事件研究与下方已落库的盘前消息分开，历史筛选不改变手动研究日期。
import { computed, nextTick, onMounted, ref, watch } from "vue";
import { today } from "@internationalized/date";
import { instrumentName, namedText, resolveNames } from "../utils/instrument-names";
import { openMarketDrawer } from "../utils/market-drawer";
import { apiClient } from "../api/client";

interface NewsItem {
  id: string; title: string; summary: string; category: string; scope: string;
  direction: "positive" | "neutral" | "negative" | "mixed" | "unknown";
  impact_level: string; relation_type: string; source_level: string;
  source_name: string; source_url: string; published_at: string | null; fetched_at: string;
  facts: string; impact_note: string; expires_at: string | null; codes: string[];
}
interface NewsSnapshot {
  id: string; target_date: string; captured_at: string; status: string;
  market_bias: string; summary: string; checked_codes: string[]; gaps: string[];
  items: NewsItem[]; stale: boolean;
}
interface SnapshotDate { target_date: string; items: number; captured_at: string }

const data = ref<NewsSnapshot | null>(null);
const dates = ref<SnapshotDate[]>([]);
const loading = ref(true);
const error = ref<string | null>(null);
const selectedDate = ref(linkedDay(useRoute().query.date));
const keyword = ref("");
const sourceFilter = ref("");
const scopeFilter = ref("");
const scopeLabels: Record<string,string> = {market:"市场",sector:"板块",board:"板块",stock:"个股",instrument:"标的",macro:"宏观"};
const codeFilter = ref("");
const directionFilter = ref("");

const directions = ['positive', 'neutral', 'negative', 'mixed', 'unknown'] as const;
type Direction = typeof directions[number];
const symbols: Record<Direction,string> = { positive:'↗', neutral:'→', negative:'↘', mixed:'⇄', unknown:'?' };
function directionOf(key: string): Direction {
  if (key === 'mixed_positive') return 'positive';
  if (key === 'mixed_negative') return 'negative';
  return directions.find(d => d === key) ?? 'unknown';
}
const biasTone = computed(() => directionOf(data.value?.market_bias ?? 'unknown'));
// The headline is the frozen snapshot assessment, not a vote among filtered headlines.
const distribution = computed(() => {
  const counts: Record<Direction,number> = {positive:0,neutral:0,negative:0,mixed:0,unknown:0};
  for (const item of data.value?.items ?? []) counts[directionOf(item.direction)]++;
  return directions.map(key => ({key, count:counts[key]})).filter(d => d.count || ['positive','neutral','negative'].includes(d.key));
});
function pickDirection(key: Direction) { directionFilter.value = directionFilter.value === key ? '' : key; mobileDetail.value = false; }
const LEVEL_LABEL: Record<string, string> = { high: "高影响", medium: "中影响", low: "低影响" };

const items = computed(() => {
  const text = keyword.value.trim();
  return (data.value?.items ?? []).filter((item) => {
    if (scopeFilter.value && item.scope !== scopeFilter.value) return false;
    if (sourceFilter.value && item.source_name !== sourceFilter.value) return false;
    if (codeFilter.value && !item.codes.includes(codeFilter.value)) return false;
    if (directionFilter.value && item.direction !== directionFilter.value) return false;
    if (!text) return true;
    return [item.title, item.facts, item.impact_note, item.source_name, ...item.codes, ...item.codes.map(c => instrumentName(c))].join(" ").includes(text);
  });
});
/** 来源与标的只列本快照实际出现过的值，避免选了也筛不出来。 */
const sources = computed(() => [...new Set((data.value?.items ?? []).map((item) => item.source_name))].sort());
const scopes = computed(() => [...new Set(data.value?.items.map(i => i.scope) || [])]);
const codes = computed(() => [...new Set((data.value?.items ?? []).flatMap((item) => item.codes))].sort());
const filtersActive = computed(() => !!(keyword.value.trim() || scopeFilter.value || sourceFilter.value || codeFilter.value || directionFilter.value));

function fmt(value: string | null): string {
  if (!value) return "待核";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit",
  }).format(date);
}

function resetFilters(): void {
  keyword.value = "";
  scopeFilter.value = "";
  sourceFilter.value = "";
  codeFilter.value = "";
  directionFilter.value = "";
}

async function loadDates(): Promise<void> {
  const result = await apiClient.get<SnapshotDate[]>("/api/market-news/dates");
  if (result.ok) dates.value = result.data;
}

let request = 0;
const activeId = ref(''), mobileDetail = ref(false);
const active = computed(() => items.value.find(i => i.id === activeId.value) ?? items.value[0]);
async function reload() {
  const seq = ++request; loading.value = true; error.value = null; data.value = null; mobileDetail.value = false;
  const day = selectedDate.value;
  const result = await apiClient.get<NewsSnapshot | null>(`/api/market-news${day ? `?date=${day}` : ''}`);
  if (seq !== request) return;
  if (result.ok) { data.value = result.data; void resolveNames(result.data); }
  else error.value = result.message;
  activeId.value = ''; loading.value = false;
}
function selectDay(day: string) { if (day === selectedDate.value) void reload(); else selectedDate.value = day; }
function show(item: NewsItem) { activeId.value = item.id; mobileDetail.value = true; if (matchMedia('(max-width:700px)').matches) void nextTick(() => document.getElementById('news-title')?.focus()); }
function back() { mobileDetail.value = false; void nextTick(() => document.getElementById(`news-${active.value?.id}`)?.focus()); }
watch(selectedDate, () => { resetFilters(); void reload(); });
onMounted(() => { void loadDates(); void reload(); });
</script>
<template>
  <div class="news">
    <header class="card-head"><h1 class="page-title">市场消息</h1>
      <div class="head-actions">
        <div class="snapshot-date">
          <UiDatePicker :model-value="selectedDate || data?.target_date || ''" aria-label="按日期查询" @update:model-value="selectDay" />
          <span v-if="data" role="status" class="pill" :class="data.stale ? 'warn' : 'ok'">{{ data.target_date === today('Asia/Shanghai').toString() ? '当日快照' : '历史快照' }} · {{ data.stale ? '已过期' : '有效' }}</span>
        </div>
        <UiSelect v-if="dates.length" aria-label="历史快照" :model-value="selectedDate || data?.target_date || ''" :options="dates.map(d => ({value:d.target_date,label:`${d.target_date} · ${d.items} 条`}))" @update:model-value="selectDay" />
        <button type="button" class="btn" @click="selectDay('')">最新快照</button>
      </div>
    </header>
    <ManualResearchPanel kind="events" subject="all" label="市场事件研究" />
    <p v-if="loading" role="status">正在读取消息快照…</p>
    <section v-else-if="error" class="card" role="alert"><h2>消息读取失败</h2><p>{{ error }}</p><button class="btn" @click="reload">重试</button></section>
    <section v-else-if="!data" class="card"><h2>{{ selectedDate || '当前' }} 暂无消息快照</h2><p>可切换到已有快照的日期，或查看盘前采集记录。</p><button class="btn" @click="selectDay('')">查看最新快照</button></section>
    <template v-else>
      <section class="card briefing" :data-tone="biasTone">
        <div class="bias-overview">
          <div class="bias-verdict"><span class="bias-emblem" aria-hidden="true">{{ symbols[biasTone] }}</span><div><small>消息面综合判断 · {{ data.target_date }}</small><h2>{{ BIAS_LABEL[data.market_bias] || '方向待核' }}</h2></div></div>
          <div class="composition"><div class="composition-caption"><strong>消息构成</strong><small>共 {{ data.items.length }} 条 · {{ data.status === 'partial' ? '部分覆盖' : data.status === 'success' ? '采集完成' : data.status }}</small></div>
            <div v-if="data.items.length" class="composition-bar" aria-hidden="true"><span v-for="d in distribution.filter(x => x.count)" :key="d.key" :data-tone="d.key" :style="{ flexGrow:d.count }" /></div>
            <div class="composition-legend" role="group" aria-label="按消息方向筛选"><button v-for="d in distribution" :key="d.key" type="button" :data-tone="d.key" :aria-pressed="directionFilter === d.key" :disabled="!d.count" :aria-label="`${BIAS_LABEL[d.key]} ${d.count} 条`" @click="pickDirection(d.key)"><i aria-hidden="true">{{ symbols[d.key] }}</i>{{ BIAS_LABEL[d.key] }} <b>{{ d.count }}</b></button></div>
          </div>
        </div>
        <details v-if="data.summary" class="bias-rationale"><summary>查看综合判断依据</summary><p>{{ namedText(data.summary) }}</p></details><details v-if="data.gaps.length || data.checked_codes.length"><summary>覆盖范围与缺项</summary><p>已检查 {{ data.checked_codes.map(c => instrumentName(c)).join('、') || '暂无标的' }}</p><p v-for="gap in data.gaps" :key="gap">{{ namedText(gap) }}</p></details></section>
      <div class="news-filters"><UiInput v-model="keyword" type="search" aria-label="搜索消息" placeholder="搜索标题、事实、来源或标的" />
        <UiSelect v-model="scopeFilter" aria-label="消息范围" :options="[{value:'',label:'全部范围'}, ...scopes.map(value => ({value,label:scopeLabels[value] || value}))]" />
        <UiSelect v-model="sourceFilter" aria-label="来源" :options="[{value:'',label:'全部来源'}, ...sources.map(value => ({value,label:value}))]" />
        <UiSelect v-if="codes.length" v-model="codeFilter" aria-label="关联标的" :options="[{value:'',label:'全部标的'}, ...codes.map(value => ({value,label:`${instrumentName(value)} · ${value}`}))]" />
        <button v-if="filtersActive" class="btn" @click="resetFilters">清除筛选</button></div>
      <div v-if="items.length && active" class="news-workspace" :class="{'detail-open':mobileDetail}">
        <section class="card news-list"><h2>消息列表 <small>{{ items.length }} 条</small></h2>
          <button v-for="item in items" :id="`news-${item.id}`" :key="item.id" type="button" class="news-row" :data-tone="directionOf(item.direction)" :aria-pressed="item.id === active.id" @click="show(item)"><span class="row-direction"><i aria-hidden="true">{{ symbols[directionOf(item.direction)] }}</i>{{ BIAS_LABEL[item.direction] || '待核' }}</span><strong>{{ namedText(item.title) }}</strong><small>{{ LEVEL_LABEL[item.impact_level] || item.impact_level }} · {{ item.source_name }}</small></button>
        </section>
        <article class="card news-detail"><button class="btn mobile-back" @click="back">返回列表</button><h2 id="news-title" tabindex="-1">{{ namedText(active.title) }}</h2>
          <small>{{ active.source_name }} · 发布于 {{ fmt(active.published_at) }}</small>
          <h3>主要事实</h3><p>{{ namedText(active.facts || active.summary) }}</p><h3>可能影响</h3><p>{{ namedText(active.impact_note || '本条消息未记录影响判断。') }}</p>
          <div class="form-actions"><button v-for="code in active.codes" :key="code" class="btn small" @click="openMarketDrawer({code,name:instrumentName(code),kind:'auto'})">{{ instrumentName(code) }} <small>{{ code }}</small></button></div>
          <p><a v-if="/^https?:\/\//i.test(active.source_url)" :href="active.source_url" target="_blank" rel="noopener noreferrer">查看原文 ↗</a></p><small>获取于 {{ fmt(active.fetched_at) }} · 有效至 {{ fmt(active.expires_at) }}</small>
        </article>
      </div>
      <p v-else class="card">{{ data.items.length ? '当前筛选下没有消息。' : '这份快照未收录消息。' }}</p>
    </template>
    <footer><router-link to="/tasks?code=market_news_preopen">查看盘前消息采集记录 →</router-link></footer>
  </div>
</template>
<style scoped>
@media(max-width:700px) {
  .bias-overview { grid-template-columns:minmax(0,1fr) }
  .bias-emblem { width:40px;height:40px;font-size:25px }
  .composition-legend button { min-height:36px }
  .news-workspace { grid-template-columns:minmax(0,1fr) }
  .news-list { max-height:none }
  .news-detail,.detail-open .news-list { display:none }
  .news-detail,.detail-open .news-list { display:none }
  .detail-open .news-detail,.mobile-back { display:block }
  .detail-open .news-detail,.mobile-back { display:block }
  .mobile-back { margin-bottom:12px }
  .news-filters .ui-trigger { max-width:100% }
  .news .head-actions { margin-left:0 }
}
[data-tone=positive] { --tone:var(--hs-market-up);--wash:var(--hs-market-up-fill) }
[data-tone=negative] { --tone:var(--hs-market-down);--wash:var(--hs-market-down-fill) }
[data-tone=neutral] { --tone:var(--hs-text-secondary);--wash:var(--hs-bg-inset) }
[data-tone=mixed] { --tone:var(--hs-status-warn);--wash:var(--hs-warn-soft) }
[data-tone=unknown] { --tone:var(--hs-text-muted);--wash:var(--hs-bg-inset) }
.news .briefing { border-inline-start:4px solid var(--tone);background:linear-gradient(110deg,var(--wash),var(--panel) 58%) }
.bias-overview { display:grid;grid-template-columns:minmax(240px,.8fr) minmax(0,1.3fr);gap:12px 26px;align-items:center }
.bias-verdict,.composition-caption,.composition-legend,.composition-legend button { display:flex;align-items:center }
.bias-verdict,.composition-caption,.composition-legend,.composition-legend button { display:flex;align-items:center }
.bias-verdict,.composition-caption,.composition-legend,.composition-legend button { display:flex;align-items:center }
.bias-verdict,.composition-caption,.composition-legend,.composition-legend button { display:flex;align-items:center }
.bias-verdict { gap:12px }
.bias-emblem { width:48px;height:48px;display:grid;place-items:center;flex:none;border:1px solid var(--tone);border-radius:12px;color:var(--tone);background:var(--panel);font:600 30px/1 system-ui }
.news .bias-verdict h2 { font-size:clamp(21px,2vw,26px);line-height:1.3;margin-top:3px }
.composition { min-width:0 }
.composition-caption { justify-content:space-between;gap:8px;font-size:13px }
.composition-bar { display:flex;height:9px;margin:6px 0 8px;border-radius:6px;overflow:hidden;gap:2px }
.composition-bar span { flex-basis:0;background:var(--tone) }
.composition-bar [data-tone=mixed] { background:repeating-linear-gradient(135deg,var(--tone) 0 3px,var(--hs-border-strong) 3px 6px) }
.composition-bar [data-tone=unknown] { background:repeating-linear-gradient(90deg,var(--tone) 0 2px,var(--hs-border-subtle) 2px 5px) }
.composition-legend { flex-wrap:wrap;gap:8px }
.composition-legend button { gap:4px;min-height:28px;padding:2px 6px;border:1px solid var(--line);border-radius:6px;background:var(--panel);color:var(--ink);font:inherit;font-size:12px;cursor:pointer }
.composition-legend button[aria-pressed=true] { border-color:var(--tone);box-shadow:inset 0 -2px var(--tone);background:var(--wash) }
.composition-legend button:disabled { color:var(--ink-2);cursor:default }
.composition-legend i,.row-direction i { font:700 15px/1 system-ui;color:var(--tone) }
.composition-legend i,.row-direction i { font:700 15px/1 system-ui;color:var(--tone) }
.briefing details { margin-top:8px }
.news .news-row { grid-template-columns:54px minmax(0,1fr);gap:3px 10px;align-items:start }
.row-direction { grid-row:span 2;display:grid;justify-items:center;gap:3px;background:var(--wash);border-radius:6px;color:var(--tone);font-size:11px;line-height:1.2;padding:6px 2px }
.news .news-row[aria-pressed=true] { border-color:var(--tone);background:linear-gradient(to right,var(--wash),var(--panel)) }
.snapshot-date { display:flex;align-items:center;flex-wrap:wrap;gap:8px }
.news .card-head { margin-bottom:12px }
.news h2 { font-size:16px;margin:0 }
.news h3 { font-size:14px;margin:14px 0 4px }
.news p { margin:6px 0 }
.news small,.news summary,.news footer { color:var(--ink-2);font-size:12px }
.news small,.news summary,.news footer { color:var(--ink-2);font-size:12px }
.news small,.news summary,.news footer { color:var(--ink-2);font-size:12px }
.news summary { cursor:pointer }
.news-workspace { display:grid;grid-template-columns:minmax(0,.85fr) minmax(0,1.25fr);gap:12px;align-items:start }
.news-filters { display:flex;flex-wrap:wrap;gap:8px;margin-bottom:12px }
.news-filters .ui-trigger { max-width:15rem }
.news-filters .ui-trigger span:first-child { overflow:hidden;text-overflow:ellipsis;white-space:nowrap }
.news-list { max-height:62vh;overflow:auto }
.news-row { cursor:pointer;text-align:left;display:grid;gap:3px;width:100%;font:inherit;color:inherit;border:1px solid transparent;border-bottom-color:var(--line);border-radius:6px;background:var(--hs-bg-surface);padding:8px }
.news-row[aria-pressed=true] { background:#f8f3e9;border-color:#c6ab84 }
.news-list h2 { margin-bottom:6px }
.news-detail small { overflow-wrap:anywhere }
.mobile-back { display:none }
.news footer { margin:10px 0 }
</style>
