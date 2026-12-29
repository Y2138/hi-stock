<script setup lang="ts">
// 轻量 SVG 折线图：只画线、坐标轴与网格，不引入图表库。
// 供主题研究的归一化走势图和进场推荐度折线复用；颜色全部走 --hs-* 令牌，主题切换时自动换色。
import { computed } from "vue";
import { axisTicks, buildPolyline, singlePoints, stepX } from "../utils/topic-chart.js";

export interface LineSeries {
  key: string;
  label: string;
  /** 与 dates 等长的值；null 表示该日缺数，折线在此断开。 */
  values: Array<number | null>;
  /** 折线样式类（series-a…），由调用方按调色板分配。 */
  toneClass?: string;
  /** 是否为强调线（推荐度主题最高分）：加粗并画末点。 */
  emphasis?: boolean;
}

const props = withDefaults(defineProps<{
  series: LineSeries[];
  dates: string[];
  /** 纵轴固定域；省略时按数据自适应。 */
  fixedRange?: { min: number; max: number };
  /** 纵轴刻度格式（如百分比）。 */
  formatTick?: (value: number) => string;
  height?: number;
  /** 图表无障碍标题。 */
  label?: string;
}>(), {
  height: 180,
  label: "折线图",
});

const WIDTH = 640;
const PAD = { top: 14, right: 12, bottom: 22, left: 42 };

const range = computed(() => {
  if (props.fixedRange) return props.fixedRange;
  const values = props.series.flatMap((item) => item.values).filter((v): v is number => typeof v === "number");
  if (values.length === 0) return { min: 0, max: 1 };
  let min = Math.min(...values);
  let max = Math.max(...values);
  if (min === max) {
    min -= 1;
    max += 1;
  }
  const pad = (max - min) * 0.06;
  return { min: Math.round((min - pad) * 100) / 100, max: Math.round((max + pad) * 100) / 100 };
});

const box = computed(() => ({
  width: WIDTH,
  height: props.height,
  padTop: PAD.top,
  padRight: PAD.right,
  padBottom: PAD.bottom,
  padLeft: PAD.left,
}));

const ticks = computed(() => {
  const rangeValue = range.value;
  // 固定 0–100 分用五档；自适应域用四档
  return axisTicks(rangeValue, props.fixedRange ? 4 : 3);
});

const tickFormatter = computed(() => props.formatTick ?? ((value: number) => value.toFixed(2)));

const lines = computed(() => props.series.map((item) => {
  const points = item.values.map((value, index) => (
    typeof value === "number" ? { x: stepX(index, props.dates.length), y: value } : null
  ));
  const segments = buildPolyline(points, box.value, range.value);
  const dots = singlePoints(points, box.value, range.value);
  return {
    key: item.key,
    label: item.label,
    toneClass: item.toneClass ?? "series-a",
    emphasis: Boolean(item.emphasis),
    segments,
    dots,
    last: dots[dots.length - 1] ?? null,
  };
}));

/** 横轴只取首、中、尾三处日期，避免手机上挤成一团。 */
const xLabels = computed(() => {
  const total = props.dates.length;
  if (total === 0) return [];
  const picks = total <= 2 ? [0, total - 1] : [0, Math.floor((total - 1) / 2), total - 1];
  return [...new Set(picks)].map((index) => ({
    index,
    text: shortDate(props.dates[index]!),
    x: PAD.left + stepX(index, total) * (WIDTH - PAD.left - PAD.right),
  }));
});

function shortDate(value: string): string {
  const match = /^\d{4}-(\d{2})-(\d{2})/.exec(value);
  return match ? `${match[1]}-${match[2]}` : value;
}

const plotBottom = computed(() => props.height - PAD.bottom);
const plotTop = computed(() => PAD.top);
</script>

<template>
  <div class="topic-chart">
    <svg :viewBox="`0 0 ${WIDTH} ${height}`" :aria-label="label" role="img" preserveAspectRatio="xMidYMid meet" :style="{ height: `${height}px` }">
      <!-- 网格与纵轴刻度 -->
      <g class="chart-grid">
        <template v-for="tick in ticks" :key="tick">
          <line
            :x1="PAD.left"
            :x2="WIDTH - PAD.right"
            :y1="plotBottom - ((tick - range.min) / (range.max - range.min || 1)) * (plotBottom - plotTop)"
            :y2="plotBottom - ((tick - range.min) / (range.max - range.min || 1)) * (plotBottom - plotTop)"
          />
          <text
            class="chart-tick"
            :x="PAD.left - 6"
            :y="plotBottom - ((tick - range.min) / (range.max - range.min || 1)) * (plotBottom - plotTop) + 3"
            text-anchor="end"
          >{{ tickFormatter(tick) }}</text>
        </template>
        <line class="chart-axis" :x1="PAD.left" :x2="WIDTH - PAD.right" :y1="plotBottom" :y2="plotBottom" />
      </g>
      <!-- 折线：缺数处断开，不跨断点连线 -->
      <g v-for="line in lines" :key="line.key" :class="['chart-line', line.toneClass, { 'is-emphasis': line.emphasis }]">
        <polyline v-for="(segment, index) in line.segments" :key="index" :points="segment" />
        <circle v-for="(dot, index) in line.dots" :key="`dot-${index}`" :cx="dot.x" :cy="dot.y" r="2.6" />
      </g>
      <!-- 横轴日期 -->
      <g class="chart-x">
        <text v-for="label in xLabels" :key="label.index" :x="label.x" :y="height - 6" :text-anchor="label.index === 0 ? 'start' : label.index === dates.length - 1 ? 'end' : 'middle'">{{ label.text }}</text>
      </g>
    </svg>
  </div>
</template>

<style scoped>
.topic-chart { width: 100%; min-width: 0; }
svg { display: block; width: 100%; overflow: visible; }
.chart-grid line { stroke: var(--hs-chart-grid); stroke-width: 1; vector-effect: non-scaling-stroke; }
.chart-grid .chart-axis { stroke: var(--hs-border-subtle); }
.chart-tick {
  fill: var(--hs-text-muted);
  font-size: 10.5px;
  font-variant-numeric: tabular-nums;
}
.chart-x text {
  fill: var(--hs-text-muted);
  font-size: 10.5px;
  font-variant-numeric: tabular-nums;
}
.chart-line polyline {
  fill: none;
  stroke-width: 1.6;
  vector-effect: non-scaling-stroke;
  stroke-linejoin: round;
  stroke-linecap: round;
}
.chart-line circle { stroke: none; }
.chart-line.is-emphasis polyline { stroke-width: 2.4; }
.chart-line.is-emphasis circle { r: 3.2; }

/* 调色板：主信号色、涨跌双色与三种文字层级灰，六条线互不撞色且不抢主体 */
.chart-line.series-a polyline { stroke: var(--hs-accent); }
.chart-line.series-a circle { fill: var(--hs-accent); }
.chart-line.series-b polyline { stroke: var(--hs-market-up); }
.chart-line.series-b circle { fill: var(--hs-market-up); }
.chart-line.series-c polyline { stroke: var(--hs-market-down); }
.chart-line.series-c circle { fill: var(--hs-market-down); }
.chart-line.series-d polyline { stroke: var(--hs-accent-text); }
.chart-line.series-d circle { fill: var(--hs-accent-text); }
.chart-line.series-e polyline { stroke: var(--hs-text-secondary); }
.chart-line.series-e circle { fill: var(--hs-text-secondary); }
.chart-line.series-f polyline { stroke: var(--hs-text-muted); }
.chart-line.series-f circle { fill: var(--hs-text-muted); }
</style>