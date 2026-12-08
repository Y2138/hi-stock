<script setup lang="ts">
// 行情图表：日 K + 成交量 + 本地已存 MA / MACD。
// 只画接口返回的值，缺指标就留空并在抽屉里说明，不做任何补算。
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import * as echarts from "echarts/core";
import { BarChart, CandlestickChart, LineChart } from "echarts/charts";
import { DataZoomComponent, GridComponent, TooltipComponent } from "echarts/components";
import { CanvasRenderer } from "echarts/renderers";

echarts.use([CandlestickChart, BarChart, LineChart, GridComponent, TooltipComponent, DataZoomComponent, CanvasRenderer]);

export interface ChartBar {
  date: string;
  open: number;
  high: number;
  low: number;
  close: number;
  volume: number | null;
  ma5: number | null;
  ma10: number | null;
  ma20: number | null;
  ma60: number | null;
  dif: number | null;
  dea: number | null;
  macd_hist: number | null;
}

const props = withDefaults(
  defineProps<{
    bars: ChartBar[];
    maVisible?: Record<string, boolean>;
    showMacd?: boolean;
    priceUnit?: string;
    volumeUnit?: string;
    height?: number;
  }>(),
  {
    maVisible: () => ({ ma5: true, ma10: false, ma20: true, ma60: false }),
    showMacd: false,
    priceUnit: "\u5143",
    volumeUnit: "\u80a1",
    height: 380,
  },
);

const MA_DEFS = [
  { key: "ma5", name: "MA5" },
  { key: "ma10", name: "MA10" },
  { key: "ma20", name: "MA20" },
  { key: "ma60", name: "MA60" },
] as const;
const MA_COLORS = ["#c99436", "#7d9bc1", "#b0729a", "#8a8577"];

const el = ref<HTMLDivElement | null>(null);
let chart: echarts.ECharts | null = null;
let observer: ResizeObserver | null = null;

const hasVolume = computed(() => props.bars.some((bar) => bar.volume !== null));
const hasMacd = computed(() =>
  props.showMacd && props.bars.some((bar) => bar.dif !== null || bar.dea !== null || bar.macd_hist !== null),
);

function round(value: number): number {
  return Number(value.toFixed(3));
}

function money(value: number, unit: string): string {
  const large = Math.abs(value) >= 10_000;
  const scaled = large ? value / 10_000 : value;
  return `${scaled.toLocaleString("zh-CN", { maximumFractionDigits: large ? 2 : 2 })}${large ? "万" : ""}${unit}`;
}

function tooltipHtml(index: number): string {
  const bar = props.bars[index];
  if (!bar) return "";
  const previous = props.bars[index - 1];
  const change = previous && previous.close > 0 ? (bar.close / previous.close - 1) * 100 : null;
  const rows: Array<[string, string]> = [
    ["开盘", money(bar.open, props.priceUnit)],
    ["收盘", money(bar.close, props.priceUnit)],
    ["最高", money(bar.high, props.priceUnit)],
    ["最低", money(bar.low, props.priceUnit)],
    ["涨跌幅", change === null ? "—" : `${change >= 0 ? "+" : ""}${change.toFixed(2)}%`],
  ];
  if (bar.volume !== null) rows.push(["成交量", money(bar.volume, props.volumeUnit)]);
  for (const def of MA_DEFS) {
    const value = bar[def.key];
    if (props.maVisible[def.key] && value !== null) rows.push([def.name, money(value, props.priceUnit)]);
  }
  if (props.showMacd) {
    rows.push(["MACD", bar.macd_hist === null ? "—" : bar.macd_hist.toFixed(3)]);
    rows.push(["DIF", bar.dif === null ? "—" : bar.dif.toFixed(3)]);
    rows.push(["DEA", bar.dea === null ? "—" : bar.dea.toFixed(3)]);
  }
  return `<strong>${bar.date}</strong><div style="display:grid;grid-template-columns:auto auto;gap:3px 14px;margin-top:6px">${rows
    .map(([label, value]) => `<span>${label}</span><span style="text-align:right;font-family:monospace">${value}</span>`)
    .join("")}</div>`;
}

function render(): void {
  if (!chart) return;
  const bars = props.bars;
  if (bars.length === 0) {
    chart.clear();
    return;
  }
  const vol = hasVolume.value;
  const macd = hasMacd.value;
  const aux = Number(vol) + Number(macd);
  const dates = bars.map((bar) => bar.date);
  const priceBottom = aux === 2 ? "56%" : aux === 1 ? "38%" : "12%";

  const maSeries = MA_DEFS.filter((def) => props.maVisible[def.key]).map((def, index) => ({
    name: def.name,
    type: "line" as const,
    data: bars.map((bar) => (bar[def.key] === null ? null : round(bar[def.key] as number))),
    smooth: true,
    showSymbol: false,
    lineStyle: { width: 1.2, color: MA_COLORS[index % MA_COLORS.length] },
    xAxisIndex: 0,
    yAxisIndex: 0,
  }));

  chart.setOption(
    {
      animation: false,
      grid: [
        { left: 66, right: 16, top: 20, bottom: priceBottom },
        ...(vol ? [{ left: 66, right: 16, top: aux === 2 ? "57%" : "64%", bottom: aux === 2 ? "25%" : "16%" }] : []),
        ...(macd ? [{ left: 66, right: 16, top: "78%", bottom: "10%" }] : []),
      ],
      axisPointer: { link: [{ xAxisIndex: "all" }] },
      tooltip: {
        trigger: "axis",
        axisPointer: { type: "cross" },
        backgroundColor: "#fffdf8",
        borderColor: "#e6ddcc",
        textStyle: { color: "#3a332a", fontSize: 12 },
        formatter: (params: unknown) => {
          const first = Array.isArray(params) ? (params[0] as { dataIndex?: number }) : undefined;
          return tooltipHtml(first?.dataIndex ?? -1);
        },
      },
      xAxis: [
        { type: "category", data: dates, gridIndex: 0, axisLabel: { show: aux === 0, fontSize: 11 }, axisLine: { lineStyle: { color: "#e6ddcc" } } },
        ...(vol ? [{ type: "category" as const, data: dates, gridIndex: 1, axisLabel: { fontSize: 10 }, axisLine: { lineStyle: { color: "#e6ddcc" } } }] : []),
        ...(macd ? [{ type: "category" as const, data: dates, gridIndex: vol ? 2 : 1, axisLabel: { fontSize: 10 }, axisLine: { lineStyle: { color: "#e6ddcc" } } }] : []),
      ],
      yAxis: [
        { scale: true, gridIndex: 0, splitLine: { lineStyle: { color: "#efe7d8", type: "dashed" } }, axisLabel: { fontSize: 11 } },
        ...(vol ? [{ scale: true, gridIndex: 1, splitLine: { show: false }, axisLabel: { fontSize: 10 } }] : []),
        ...(macd ? [{ scale: true, gridIndex: vol ? 2 : 1, splitLine: { show: false }, axisLabel: { fontSize: 10 } }] : []),
      ],
      dataZoom: [
        { type: "inside", xAxisIndex: Array.from({ length: 1 + aux }, (_, index) => index) },
        { type: "slider", height: 14, bottom: 4, xAxisIndex: Array.from({ length: 1 + aux }, (_, index) => index) },
      ],
      series: [
        {
          name: "日K",
          type: "candlestick",
          data: bars.map((bar) => [round(bar.open), round(bar.close), round(bar.low), round(bar.high)]),
          itemStyle: { color: "#c4443a", color0: "#3f7f5f", borderColor: "#c4443a", borderColor0: "#3f7f5f" },
          xAxisIndex: 0,
          yAxisIndex: 0,
        },
        ...maSeries,
        ...(vol
          ? [{
              name: "成交量",
              type: "bar" as const,
              data: bars.map((bar) => ({
                value: bar.volume,
                itemStyle: { color: bar.close >= bar.open ? "#c4443a" : "#3f7f5f", opacity: 0.5 },
              })),
              xAxisIndex: 1,
              yAxisIndex: 1,
            }]
          : []),
        ...(macd
          ? [
              {
                name: "MACD",
                type: "bar" as const,
                data: bars.map((bar) => ({
                  value: bar.macd_hist,
                  itemStyle: { color: (bar.macd_hist ?? 0) >= 0 ? "#c4443a" : "#3f7f5f", opacity: 0.6 },
                })),
                xAxisIndex: vol ? 2 : 1,
                yAxisIndex: vol ? 2 : 1,
              },
              {
                name: "DIF",
                type: "line" as const,
                data: bars.map((bar) => bar.dif),
                showSymbol: false,
                lineStyle: { width: 1.1, color: "#c99436" },
                xAxisIndex: vol ? 2 : 1,
                yAxisIndex: vol ? 2 : 1,
              },
              {
                name: "DEA",
                type: "line" as const,
                data: bars.map((bar) => bar.dea),
                showSymbol: false,
                lineStyle: { width: 1.1, color: "#7d9bc1" },
                xAxisIndex: vol ? 2 : 1,
                yAxisIndex: vol ? 2 : 1,
              },
            ]
          : []),
      ],
    },
    { notMerge: true },
  );
}

onMounted(() => {
  if (!el.value) return;
  chart = echarts.init(el.value);
  render();
  observer = new ResizeObserver(() => chart?.resize());
  observer.observe(el.value);
});

watch(
  [() => props.bars, () => props.maVisible, () => props.showMacd, hasVolume, hasMacd],
  render,
  { deep: true },
);

onBeforeUnmount(() => {
  observer?.disconnect();
  chart?.dispose();
  chart = null;
});
</script>

<template>
  <div ref="el" class="market-chart" :style="{ height: `${height}px` }"></div>
</template>

<style scoped>
.market-chart { width:100% }
</style>
