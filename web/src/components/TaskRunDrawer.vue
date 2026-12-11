<script setup lang="ts">
// 单任务执行详情抽屉（DESIGN.md §4.8 三层降噪）：全站任何运行号入口都在这里看同一份详情。
// 只读：只读 /api/job-runs/{id} 或 /api/data-job-runs/{id}，不写库、不改变历史运行记录。
// 三层结构：① 执行摘要 KPI + 时间轴 → ② 数据缺项 + 执行时间线与 Token → ③ 运行日志（默认折叠）。
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import { apiClient } from '../api/client';
import RunTimeline from './RunTimeline.vue';
import SideDrawer from './SideDrawer.vue';
import { parseGapItem } from '../utils/analysis-format';
import { clockText, isLive, runStatusText, runStatusTone, triggerText } from '../utils/task-status';
import { closeTaskRunDrawer, formatDuration, logStats, logTextOf, runIdText } from '../utils/task-run-drawer';
import type { TaskRunDrawerTarget } from '../utils/task-run-drawer';

/** 两个运行接口返回的字段并集：Agent 运行多给 next_retry_at / backfill_of / dispatch_* / job_type。 */
interface RunDetail {
  id: string;
  status: string;
  target_date?: string | null;
  trigger_kind?: string | null;
  attempt_count?: number | null;
  scheduled_for?: string | null;
  started_at?: string | null;
  finished_at?: string | null;
  created_at?: string | null;
  data_gaps?: unknown;
  log?: string | { text?: string } | null;
  next_retry_at?: string | null;
  backfill_of?: string | number | null;
  task_name?: string;
  task_code?: string;
  job_code?: string;
  job?: { code?: string; name?: string; job_type?: string };
}

const props = defineProps<{ target: TaskRunDrawerTarget }>();
const router = useRouter();

const runId = computed(() => String(props.target.runId));
const kind = computed<'agent' | 'data' | null>(() => props.target.kind ?? null);

const detail = ref<RunDetail | null>(null);
const error = ref('');
const loading = ref(true);
const copied = ref(false);
/** 请求序号：连续切换运行号时，只有最后一次回包能落到界面。 */
let request = 0;

const live = computed(() => isLive(detail.value?.status));
const title = computed(() => {
  const jobName = detail.value?.job?.name || detail.value?.task_name;
  if (jobName) return `${jobName} · ${runIdText(runId.value)}`;
  return props.target.title || `运行 ${runIdText(runId.value)}`;
});
const subtitle = computed(() => detail.value?.job?.code || detail.value?.job_code || detail.value?.task_code || props.target.subtitle || '');
const statusLabel = computed(() => (detail.value ? runStatusText(detail.value.status) : loading.value ? '读取中' : '读取失败'));
const statusTone = computed(() => (detail.value ? runStatusTone(detail.value.status) : loading.value ? 'info' : 'bad'));

const gaps = computed(() => {
  const raw = detail.value?.data_gaps;
  if (!Array.isArray(raw)) return [];
  return raw.map((gap) => parseGapItem(typeof gap === 'string' ? gap : JSON.stringify(gap)).summary).filter(Boolean);
});
const log = computed(() => logTextOf(detail.value?.log));
const logInfo = computed(() => logStats(log.value));

const trigger = computed(() => {
  const row = detail.value;
  if (!row) return '—';
  return triggerText({ backfill_of: row.backfill_of != null ? String(row.backfill_of) : null, trigger_kind: row.trigger_kind ?? null });
});
const attemptCount = computed(() => {
  const value = detail.value?.attempt_count;
  return typeof value === 'number' ? `${value} 次` : '—';
});
const duration = computed(() => formatDuration(detail.value?.started_at, detail.value?.finished_at, { live: live.value }));

/** 计划执行 → 实际开始 → 执行结束：一行三格，等宽数字对齐，不占大块垂直空间。 */
const timeline = computed(() => [
  { label: '计划执行', value: clockText(detail.value?.scheduled_for) },
  { label: '实际开始', value: clockText(detail.value?.started_at) },
  { label: '执行结束', value: clockText(detail.value?.finished_at) },
]);

/** 数据拉取运行没有 step-event 时间线；其余已开始的运行都看得到 Token 与执行过程。 */
const showTimeline = computed(() => {
  const row = detail.value;
  if (!row || !row.started_at) return false;
  if (kind.value === 'data' || row.job?.job_type === 'datasource') return false;
  return true;
});

function isNotFound(message: string, code: string): boolean {
  return code === 'NOT_FOUND' || /不存在/.test(message);
}

async function read(): Promise<void> {
  const seq = ++request;
  const id = encodeURIComponent(runId.value);
  loading.value = true;
  error.value = '';
  copied.value = false;
  // 没指明类型：先按 Agent 运行读，读不到再按数据拉取运行读（两张表各自编号，不跨表比较）
  const attempts: Array<'agent' | 'data'> = kind.value ? [kind.value] : ['agent', 'data'];
  let failure = '';
  for (const which of attempts) {
    const base = which === 'data' ? '/api/data-job-runs' : '/api/job-runs';
    const result = await apiClient.get<RunDetail>(`${base}/${id}`);
    if (seq !== request) return;
    if (result.ok) {
      detail.value = result.data;
      loading.value = false;
      return;
    }
    failure = `${result.message}（${result.code}）`;
    if (!isNotFound(result.message, result.code)) break;
  }
  detail.value = null;
  loading.value = false;
  error.value = failure || '运行详情读取失败';
}

async function copyLog(): Promise<void> {
  copied.value = false;
  try {
    await navigator.clipboard.writeText(log.value);
    copied.value = true;
  } catch {
    copied.value = false;
  }
}

function openAllRuns(): void {
  closeTaskRunDrawer();
  void router.push('/task-runs');
}

onMounted(() => void read());
</script>

<template>
  <SideDrawer elevated :title="title" :subtitle="subtitle" @close="closeTaskRunDrawer">
    <template #meta>
      <span class="pill" :class="statusTone" data-testid="run-status">
        <i v-if="live" class="hs-pulse-dot" aria-hidden="true"></i>{{ statusLabel }}
      </span>
      <button type="button" class="btn ghost small" :disabled="loading" aria-label="刷新运行详情" @click="read">刷新</button>
    </template>

    <div class="trd">
      <!-- 加载态：与真实内容同高的骨架块，抽屉不跳版（§6.2） -->
      <div v-if="loading" class="trd-skeleton" role="status" aria-label="正在读取运行详情" data-testid="run-drawer-skeleton">
        <div class="kpi-grid">
          <span v-for="n in 4" :key="n" class="hs-skeleton sk-kpi"></span>
        </div>
        <span class="hs-skeleton sk-line"></span>
        <span class="hs-skeleton sk-line short"></span>
      </div>

      <!-- 错误与恢复：只在抽屉内提示，不影响背后的列表（§6.2） -->
      <div v-else-if="error" class="trd-error" role="alert">
        <p class="trd-error-head">{{ runIdText(runId) }} 的运行详情读取失败</p>
        <p class="trd-error-body">{{ error }}</p>
        <button type="button" class="btn small" @click="read">重试读取</button>
      </div>

      <template v-else-if="detail">
        <!-- 第一层：执行摘要（KPI 条 + 时间轴 + 轻量提示行） -->
        <section class="trd-summary" aria-label="执行摘要">
          <div class="kpi-grid">
            <div class="kpi">
              <small>目标日期</small>
              <strong class="num">{{ detail.target_date || '—' }}</strong>
            </div>
            <div class="kpi">
              <small>触发方式</small>
              <strong>{{ trigger }}</strong>
            </div>
            <div class="kpi">
              <small>总耗时</small>
              <strong class="num" :class="{ 'is-live': live }">{{ duration }}</strong>
            </div>
            <div class="kpi">
              <small>尝试次数</small>
              <strong class="num">{{ attemptCount }}</strong>
            </div>
          </div>
          <ol class="rail" aria-label="执行时间轴">
            <li v-for="stop in timeline" :key="stop.label">
              <small>{{ stop.label }}</small>
              <span class="num">{{ stop.value }}</span>
            </li>
          </ol>
          <p v-if="detail.backfill_of != null || detail.next_retry_at" class="trd-notes">
            <span v-if="detail.backfill_of != null" class="trd-note">
              <span class="tag">补跑</span>本次为补跑，原运行 <span class="num">{{ runIdText(detail.backfill_of) }}</span>
            </span>
            <span v-if="detail.next_retry_at" class="trd-note">
              <span class="tag">重试</span>下次尝试 <span class="num">{{ clockText(detail.next_retry_at) }}</span>
            </span>
          </p>
        </section>

        <!-- 第二层：数据缺项 + 执行时间线与 Token -->
        <details v-if="gaps.length" class="trd-gaps" open>
          <summary>
            <span class="gaps-title">数据缺项</span>
            <span class="badge warn num">{{ gaps.length }} 项</span>
          </summary>
          <ul>
            <li v-for="(gap, index) in gaps" :key="index">{{ gap }}</li>
          </ul>
          <p class="trd-note">缺项影响本次判断的完整度，不影响已产出的其余结论。</p>
        </details>

        <RunTimeline
          v-if="showTimeline"
          :key="runId"
          :run-id="runId"
          :agent-names="target.agentNames ?? {}"
        />

        <!-- 第三层：运行日志（默认折叠） -->
        <details class="trd-log">
          <summary>
            <span class="log-title">运行日志</span>
            <span v-if="logInfo.summary" class="trd-note num">{{ logInfo.summary }}</span>
          </summary>
          <div class="log-head">
            <button type="button" class="btn small ghost" :disabled="!log" @click="copyLog">
              {{ copied ? '已复制' : '复制日志' }}
            </button>
            <span v-if="copied" class="trd-note" role="status">已复制到剪贴板</span>
          </div>
          <pre v-if="log" class="log-pre">{{ log }}</pre>
          <p v-else class="trd-note">本次运行没有日志。</p>
        </details>
      </template>
    </div>

    <template #footer>
      <div class="trd-foot">
        <span class="trd-note num">运行 {{ runIdText(runId) }}<template v-if="detail"> · {{ statusLabel }}</template></span>
        <button type="button" class="btn small trd-foot-action" @click="openAllRuns">打开全部执行记录 →</button>
      </div>
    </template>
  </SideDrawer>
</template>

<style scoped>
/* 颜色只走 --hs-*：KPI 和缺项都已用内嵌槽底色代替阴影，明暗两套主题同一份样式 */
.trd { display: grid; gap: 12px; min-width: 0; overflow-wrap: anywhere; }
.trd p, .trd ol, .trd pre { margin: 0; }

/* —— 第一层：执行摘要 —— */
.trd-summary { display: grid; gap: 10px; }
.kpi-grid {
  display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 8px;
}
.kpi {
  display: grid; gap: 5px; min-width: 0; padding: 9px 11px;
  background: var(--hs-bg-inset); border: 1px solid var(--hs-border-subtle); border-radius: var(--hs-radius-panel);
}
.kpi small { font-size: 11px; letter-spacing: 0.04em; color: var(--hs-text-muted); }
.kpi strong {
  font-size: 15px; font-weight: 600; line-height: 1.25; color: var(--hs-text-primary);
  font-variant-numeric: tabular-nums; overflow-wrap: anywhere;
}
.kpi strong.is-live { color: var(--hs-accent-text); }
/* 时间轴元信息条：计划 → 开始 → 结束，三等分 + 细线分隔，等宽数字不抖动 */
.rail {
  display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 0;
  list-style: none; padding: 8px 0; border-top: 1px solid var(--hs-border-subtle);
  border-bottom: 1px solid var(--hs-border-subtle);
}
.rail li { display: grid; gap: 4px; min-width: 0; padding: 0 12px; border-inline-start: 1px solid var(--hs-border-subtle); }
.rail li:first-child { border-inline-start: 0; padding-inline-start: 0; }
.rail small { font-size: 11px; color: var(--hs-text-muted); }
.rail .num { font-size: 12.5px; color: var(--hs-text-secondary); font-variant-numeric: tabular-nums; white-space: nowrap; }

.trd-notes { display: flex; flex-wrap: wrap; gap: 6px 14px; font-size: 12px; color: var(--hs-text-secondary); }
.trd-note { font-size: 12px; color: var(--hs-text-muted); }
.trd-note.num { font-variant-numeric: tabular-nums; }
.trd-note .tag {
  display: inline-block; margin-inline-end: 4px; padding: 0 5px; border-radius: 4px;
  font-size: 10.5px; letter-spacing: 0.04em; background: var(--hs-accent-soft); color: var(--hs-accent-text);
}

/* —— 第二层：数据缺项 —— */
.trd-gaps {
  border: 1px solid var(--hs-status-warn); border-radius: var(--hs-radius-panel);
  background: var(--hs-warn-soft); padding: 10px 12px;
}
.trd-gaps summary { display: flex; align-items: center; gap: 8px; cursor: pointer; list-style: none; }
.trd-gaps summary::-webkit-details-marker { display: none; }
.trd-gaps summary::before { content: '▸'; font-size: 11px; color: var(--hs-status-warn); transition: transform var(--hs-dur-fast) var(--hs-ease-out); }
.trd-gaps[open] summary::before { transform: rotate(90deg); }
.gaps-title { font-size: 13px; font-weight: 600; color: var(--hs-status-warn); }
.badge {
  padding: 1px 7px; border-radius: 999px; font-size: 11px; font-weight: 600;
  border: 1px solid currentColor; color: var(--hs-status-warn);
}
.trd-gaps ul { margin: 8px 0 0; padding-inline-start: 18px; display: grid; gap: 4px; font-size: 13px; line-height: 1.6; color: var(--hs-text-secondary); }

/* —— 第三层：运行日志 —— */
.trd-log { border: 1px solid var(--hs-border-subtle); border-radius: var(--hs-radius-panel); background: var(--hs-bg-surface); padding: 10px 12px; }
.trd-log summary { display: flex; align-items: baseline; gap: 8px; flex-wrap: wrap; cursor: pointer; list-style: none; }
.trd-log summary::-webkit-details-marker { display: none; }
.trd-log summary::before { content: '▸'; font-size: 11px; color: var(--hs-text-muted); transition: transform var(--hs-dur-fast) var(--hs-ease-out); }
.trd-log[open] summary::before { transform: rotate(90deg); }
.log-title { font-size: 13px; font-weight: 600; color: var(--hs-text-primary); }
.log-head { display: flex; align-items: center; gap: 8px; margin: 10px 0 6px; }
.log-pre {
  max-height: min(38vh, 320px); overflow: auto; overscroll-behavior: contain;
  padding: 10px 12px; border-radius: var(--hs-radius-inset); border: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-inset); color: var(--hs-text-secondary);
  font: 12px/1.6 ui-monospace, 'SF Mono', Menlo, Monaco, Consolas, monospace;
  white-space: pre-wrap; overflow-wrap: anywhere;
}

/* —— 加载与错误 —— */
.trd-skeleton { display: grid; gap: 10px; }
.sk-kpi { height: 56px; border-radius: var(--hs-radius-panel); }
.sk-line { height: 12px; width: 100%; }
.sk-line.short { width: 56%; }
.trd-error {
  display: grid; gap: 6px; justify-items: start; padding: 12px;
  border: 1px solid var(--hs-status-danger); border-radius: var(--hs-radius-panel); background: var(--hs-danger-soft);
}
.trd-error-head { font-size: 13px; font-weight: 600; color: var(--hs-status-danger); }
.trd-error-body { font-size: 12px; color: var(--hs-text-secondary); }

/* —— 底部操作条 —— */
.trd-foot { display: flex; align-items: center; justify-content: space-between; gap: 10px; width: 100%; flex-wrap: wrap; }
.trd-foot-action { margin-inline-start: auto; }

@media (max-width: 767px) {
  /* 手机：KPI 2×2、时间轴三格改两行，不留横向溢出（§5.2） */
  .kpi-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .rail { grid-template-columns: minmax(0, 1fr); gap: 6px; }
  .rail li { border-inline-start: 0; padding: 0; display: flex; align-items: baseline; gap: 10px; }
  .rail small { min-width: 56px; }
  .trd-foot .btn { min-height: 44px; }
  .log-head .btn { min-height: 44px; }
}
</style>