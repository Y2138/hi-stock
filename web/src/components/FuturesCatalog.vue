<script setup lang="ts">
// 期货品种与合约目录：按品种分组，区分现行主连、已知历史主连与真实合约（加权这类非交割序列如实标注），
// 并标出最近一批同步的水位。
// 只展示目录接口一次取回的数据：不为目录逐品种再发请求，也不显示没有来源的涨跌。
import { computed, ref } from "vue";
import UiInput from "./forms/UiInput.vue";
import UiSelect from "./forms/UiSelect.vue";
import {
  CATEGORY_ORDER, coverageStatus, isIndexSeries, seriesLabel, seriesOf,
  type FuturesProduct,
} from "../api/futures";

const props = defineProps<{ products: FuturesProduct[]; selectedCode: string; batchDate: string | null }>();
const emit = defineEmits<{ select: [code: string] }>();

const search = ref("");
const category = ref("全部");
const kind = ref("main");

const KIND_OPTIONS = [
  { value: "main", label: "主连（现行与历史）" },
  { value: "all", label: "全部合约" },
  { value: "listed", label: "仅真实合约" },
];

const categories = computed(() => {
  const present = new Set(props.products.map((item) => item.category));
  return CATEGORY_ORDER.filter((name) => name === "全部" || present.has(name));
});

const groups = computed(() => {
  const keyword = search.value.trim().toLowerCase();
  return props.products
    .filter((item) => category.value === "全部" || item.category === category.value)
    .map((item) => ({
      ...item,
      contracts: item.contracts.filter((row) => {
        const series = seriesOf(row);
        if (kind.value === "main" && series === "listed") return false;
        // 「仅真实合约」不含加权这类非交割序列
        if (kind.value === "listed" && (series !== "listed" || isIndexSeries(row))) return false;
        // 关键词同时匹配品种与合约：搜品种名时保留它名下的全部合约
        return !keyword || [item.code, item.name, row.code, row.name]
          .some((text) => text.toLowerCase().includes(keyword));
      }),
    }))
    .filter((item) => item.contracts.length > 0);
});

/** 这一批没有该品种的水位记录时说「本批无水位」，不说「未接入」。 */
function waterLevel(item: FuturesProduct): { text: string; tone: "ok" | "warn" | "bad" | "" } {
  const daily = item.coverage.daily;
  if (!daily) return { text: "本批无水位", tone: "" };
  const status = coverageStatus(daily.status);
  return { text: `${status.label}${daily.latest_date ? ` · 最新 ${daily.latest_date}` : ""}`, tone: status.tone };
}
</script>

<template>
  <aside class="ft-catalog" aria-label="品种与合约目录" data-testid="futures-catalog">
    <div class="ft-tools">
      <UiInput v-model="search" type="search" placeholder="品种、合约代码或名称" aria-label="搜索品种或合约" />
      <UiSelect v-model="kind" :options="KIND_OPTIONS" aria-label="合约类型" />
    </div>
    <div class="ft-chips" role="group" aria-label="品类">
      <button v-for="name in categories" :key="name" type="button" class="ft-chip"
              :class="{ active: category === name }" :aria-pressed="category === name"
              @click="category = name">{{ name }}</button>
    </div>
    <p class="muted small num ft-batch">
      {{ batchDate ? `最近同步批次目标日 ${batchDate}` : "暂无同步批次记录" }}
      · 目录是通用采集配置（{{ products.length }} 个品种），不代表全市场覆盖或当天同步成功
    </p>
    <ul class="ft-products">
      <li v-for="item in groups" :key="item.code" class="ft-product" :data-product="item.code">
        <div class="ft-product-head">
          <span class="ft-product-name">{{ item.name }}</span>
          <code class="ft-code">{{ item.code }}</code>
          <span class="muted small">{{ item.exchange || "交易所未记录" }}</span>
          <span class="pill ft-water" :class="waterLevel(item).tone">{{ waterLevel(item).text }}</span>
        </div>
        <ul class="ft-contracts">
          <li v-for="row in item.contracts" :key="row.code">
            <button type="button" class="ft-contract" :class="{ active: row.code === selectedCode }"
                    :aria-pressed="row.code === selectedCode" :data-series="seriesOf(row)"
                    :data-testid="`futures-contract-${row.code}`" @click="emit('select', row.code)">
              <span class="ft-contract-line">
                <span class="ft-contract-name">{{ row.name || row.code }}</span>
                <code class="ft-code">{{ row.code }}</code>
              </span>
              <span class="ft-contract-line">
                <span class="ft-kind" :class="{ 'ft-kind-index': isIndexSeries(row) }" :data-series="seriesOf(row)">
                  {{ seriesLabel(row) }}
                </span>
                <span class="muted small num ft-latest">{{ row.latest_date ? `日线至 ${row.latest_date}` : "无日线" }}</span>
              </span>
            </button>
          </li>
        </ul>
      </li>
    </ul>
    <p v-if="!groups.length" class="muted ft-none">没有符合筛选条件的品种或合约。</p>
  </aside>
</template>

<style scoped>
.ft-catalog {
  display: flex; flex-direction: column; gap: 10px; padding: 14px;
  background: var(--hs-bg-surface); border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel); box-shadow: var(--hs-shadow); min-width: 0;
}
.ft-tools { display: flex; flex-direction: column; gap: 8px }
.ft-tools :deep(input.control) { min-width: 0; width: 100% }
.ft-chips { display: flex; flex-wrap: wrap; gap: 6px }
.ft-chip {
  min-height: 28px; padding: 3px 10px; border-radius: 999px; font-size: 12px; cursor: pointer;
  border: 1px solid var(--hs-border-strong); background: var(--hs-bg-inset); color: var(--hs-text-secondary);
  transition: background-color 160ms ease, border-color 160ms ease;
}
.ft-chip:hover { background: var(--hs-bg-surface-hover) }
.ft-chip.active { background: var(--hs-accent-soft); border-color: var(--hs-accent-border); color: var(--hs-accent-text); font-weight: 600 }
.ft-batch { margin: 0 }
.ft-products { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 12px }
.ft-product { display: flex; flex-direction: column; gap: 4px }
.ft-product-head {
  display: flex; align-items: center; flex-wrap: wrap; gap: 6px; padding: 4px 2px 6px;
  border-bottom: 1px solid var(--hs-border-subtle);
}
.ft-product-name { font-size: 14px; font-weight: 600; color: var(--hs-text-primary) }
.ft-code { font-size: 12px; color: var(--hs-text-muted); font-variant-numeric: tabular-nums }
.ft-water { margin-left: auto }
.ft-contracts { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 2px }
.ft-contract {
  display: flex; flex-direction: column; gap: 2px; width: 100%; text-align: left; cursor: pointer;
  padding: 7px 10px; border-radius: var(--hs-radius-inset); color: inherit;
  border: 1px solid transparent; background: transparent;
  transition:background-color 160ms ease, border-color 160ms ease;
}
.ft-contract:hover { background: var(--hs-bg-surface-hover) }
.ft-contract.active { background: var(--hs-bg-surface-hover); border-color: var(--hs-accent-border); box-shadow: inset 2px 0 0 var(--hs-accent) }
.ft-contract:focus-visible, .ft-chip:focus-visible { outline: 2px solid var(--hs-accent); outline-offset: 2px }
.ft-contract-line { display: flex; align-items: baseline; justify-content: space-between; gap: 8px }
.ft-contract-name { font-size: 13px; color: var(--hs-text-primary) }
.ft-kind { font-size: 11px; font-weight: 600; letter-spacing: 0.04em; color: var(--hs-text-muted) }
.ft-kind[data-series="main_continuous"] { color: var(--hs-accent-text) }
.ft-kind[data-series="legacy_continuous"] { color: var(--hs-text-muted); text-decoration: underline dotted }
.ft-kind-index { color: var(--hs-text-muted); font-weight: 500; letter-spacing: 0 }
.ft-latest { font-size: 11px }
.ft-none { margin: 6px 2px; font-size: 13px }
@media (max-width: 767px) {
  .ft-chip, .ft-contract { min-height: 44px }
}
@media (prefers-reduced-motion: reduce) {
  .ft-chip, .ft-contract { transition: none }
}
</style>
