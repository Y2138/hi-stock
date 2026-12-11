<script setup lang="ts">
// 单个任务的执行记录抽屉：按时间倒序列出该任务运行，选中后看目标日、过程与日志。
// 记录来源按任务类型自动切换（后端 GET /api/jobs/{code}/runs 按 job_type 查 data_job_run 或 job_run），
// 所以定时数据任务、Agent 任务与实时任务共用这一个抽屉。
import { ref } from "vue";
import { apiClient } from "../api/client";
import RunTimeline from "./RunTimeline.vue";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import { STATUS_LABELS } from "../utils/analysis-format";
import { clockText, isLive, runStatusText, runStatusTone, triggerText } from "../utils/task-status";
import type { TaskJob } from "./TaskDetailPanel.vue";

interface JobRunRow {
  id: string;
  target_date: string | null;
  status: string;
  attempt_count: number;
  scheduled_for: string | null;
  started_at: string | null;
  finished_at: string | null;
  created_at: string;
  trigger_kind?: string;
  next_retry_at?: string | null;
  backfill_of: string | null;
  can_backfill?: boolean;
  log: string | { text?: string } | null;
  data_gaps?: unknown;
  job?: { code?: string; job_type?: string };
}

const props = defineProps<{
  job: TaskJob;
  today: string;
  agentNames: Record<string, string>;
  feedback?: string;
}>();
const emit = defineEmits<{ close: [] }>();

const runDate = ref("");
const runs = ref<JobRunRow[]>([]);
const runsLoading = ref(false);
const runsError = ref("");
const selectedRun = ref("");
const runDetail = ref<JobRunRow | null>(null);
const runLoading = ref(false);
const runError = ref("");
let listRequest = 0;
let runRequest = 0;

function gapsOf(run: JobRunRow | null): string[] {
  return Array.isArray(run?.data_gaps) ? run.data_gaps.map((gap) => typeof gap === "string" ? gap : JSON.stringify(gap)) : [];
}
function logOf(run: JobRunRow | null): string {
  if (!run) return "";
  return typeof run.log === "string" ? run.log : run.log?.text ?? "";
}
/** 状态文案以控制面统一口径为准，analysis-format 只作为兜底。 */
const statusText = (status: string) => runStatusText(status) || STATUS_LABELS[status] || status;
const when = (run: JobRunRow) => run.started_at ?? run.scheduled_for ?? run.created_at;

async function loadRuns(): Promise<void> {
  const seq = ++listRequest;
  runsError.value = "";
  runsLoading.value = true;
  const query = new URLSearchParams({ limit: runDate.value ? "100" : "50" });
  if (runDate.value) query.set("date", runDate.value);
  const result = await apiClient.get<JobRunRow[]>(`/api/jobs/${encodeURIComponent(props.job.code)}/runs?${query}`);
  if (seq !== listRequest) return;
  runsLoading.value = false;
  if (result.ok) runs.value = result.data;
  else runsError.value = result.message;
}

async function openRun(runId: string): Promise<void> {
  const seq = ++runRequest;
  selectedRun.value = runId;
  runDetail.value = null;
  runLoading.value = true;
  runError.value = "";
  const detailBase = props.job.job_type === "datasource" ? "/api/data-job-runs" : "/api/job-runs";
  const result = await apiClient.get<JobRunRow>(`${detailBase}/${encodeURIComponent(runId)}`);
  if (seq !== runRequest) return;
  runLoading.value = false;
  if (result.ok && (!result.data.job?.code || result.data.job.code === props.job.code)) runDetail.value = result.data;
  else runError.value = result.ok ? "此运行不属于当前任务。" : result.message;
}

function filterRuns(date: string): void {
  runDate.value = date;
  ++runRequest;
  selectedRun.value = "";
  runDetail.value = null;
  runLoading.value = false;
  runError.value = "";
  void loadRuns();
}

function refresh(): void {
  void loadRuns();
  if (selectedRun.value) void openRun(selectedRun.value);
}

void loadRuns();
</script>

<template>
  <div class="drawer-body">
    <section class="drawer-section records-list">
      <div class="drawer-actions">
        <UiDatePicker :model-value="runDate" :max="today" aria-label="按目标日筛选执行记录" @update:model-value="filterRuns" />
        <button v-if="runDate" type="button" class="btn" @click="filterRuns('')">近期记录</button>
        <button type="button" class="btn" @click="refresh">刷新记录</button>
      </div>
      <p v-if="feedback" class="capability-note" role="status"><span class="pill ok">已受理</span>{{ feedback }}</p>
      <ol v-if="runsLoading" class="run-list skeleton-list" role="status" aria-label="正在读取运行记录" data-testid="runs-panel-skeleton">
        <li v-for="row in 4" :key="row" class="run-row skeleton-run">
          <span class="hs-skeleton sk-time"></span>
          <span class="hs-skeleton sk-pill"></span>
        </li>
      </ol>
      <p v-else-if="runsError" role="alert">{{ runsError }} <button class="btn small" type="button" @click="loadRuns">重试读取</button></p>
      <p v-else-if="runs.length === 0" class="muted">{{ runDate ? `${runDate} 没有运行记录。` : "暂无运行记录。" }}</p>
      <ol v-else class="run-list" aria-label="按时间倒序的运行记录">
        <li v-for="run in runs" :key="run.id">
          <button type="button" class="run-row" :aria-pressed="selectedRun === run.id" :data-live="isLive(run.status) ? 'true' : undefined" @click="openRun(run.id)">
            <time class="num" :datetime="when(run)">{{ clockText(when(run)) }}</time>
            <span class="pill" :class="runStatusTone(run.status)">
              <i v-if="isLive(run.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ statusText(run.status) }}
            </span>
            <span class="run-meta small"><span class="num">#{{ run.id }}</span> · 目标 <span class="num">{{ run.target_date ?? "—" }}</span> · {{ triggerText(run) }}</span>
          </button>
        </li>
      </ol>
    </section>

    <div v-if="runLoading" class="drawer-section drawer-skeleton" role="status" aria-label="正在读取运行详情">
      <span class="hs-skeleton sk-line"></span>
      <span class="hs-skeleton sk-line"></span>
      <span class="hs-skeleton sk-line short"></span>
    </div>
    <p v-else-if="runError" class="drawer-section" role="alert">{{ runError }} <button type="button" class="btn small" @click="openRun(selectedRun)">重试读取</button></p>
    <section v-else-if="runDetail" class="drawer-section run-detail">
      <div class="section-head">
        <h3>运行 <span class="num">#{{ runDetail.id }}</span></h3>
        <span class="pill" :class="runStatusTone(runDetail.status)">
          <i v-if="isLive(runDetail.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ statusText(runDetail.status) }}
        </span>
        <span class="muted small">{{ triggerText(runDetail) }}</span>
      </div>
      <dl class="run-times num">
        <div><dt>目标日</dt><dd>{{ runDetail.target_date ?? "—" }}</dd></div>
        <div v-if="runDetail.scheduled_for"><dt>计划执行</dt><dd>{{ clockText(runDetail.scheduled_for) }}</dd></div>
        <div><dt>开始</dt><dd>{{ clockText(runDetail.started_at) }}</dd></div>
        <div><dt>结束</dt><dd>{{ clockText(runDetail.finished_at) }}</dd></div>
        <div><dt>尝试次数</dt><dd>{{ runDetail.attempt_count }}</dd></div>
        <div v-if="runDetail.next_retry_at"><dt>下次尝试</dt><dd>{{ clockText(runDetail.next_retry_at) }}</dd></div>
      </dl>
      <details v-if="gapsOf(runDetail).length">
        <summary>数据缺项 · {{ gapsOf(runDetail).length }} 项</summary>
        <ul class="list gap-list"><li v-for="(gap, index) in gapsOf(runDetail)" :key="index">{{ gap }}</li></ul>
      </details>
      <RunTimeline v-if="job.job_type === 'analysis' && runDetail.started_at" :key="runDetail.id" :run-id="runDetail.id" :agent-names="agentNames" />
      <details><summary>运行日志</summary><pre class="log-view">{{ logOf(runDetail) || "本次运行没有日志。" }}</pre></details>
    </section>
  </div>
</template>

<style scoped>
.drawer-body { display:flex;flex-direction:column;gap:12px }
.drawer-section { display:grid;gap:8px;border:1px solid var(--hs-border-subtle);background:var(--hs-bg-inset);border-radius:var(--hs-radius-panel);padding:12px;overflow-wrap:anywhere }
.drawer-section :is(h3,p) { margin:0 }
.drawer-section h3 { font-size:15px }
.drawer-section summary { cursor:pointer;color:var(--hs-accent-text) }
.section-head,.drawer-actions { display:flex;gap:8px;align-items:center;flex-wrap:wrap }
.muted { color:var(--hs-text-secondary);font-size:12px }
.small { font-size:12px }
.run-list { list-style:none;display:grid;gap:4px;margin:0;padding:0;max-height:min(32vh, 270px);overflow-y:auto }
.run-row { width:100%;display:grid;grid-template-columns:minmax(0,1fr) auto;gap:2px 8px;align-items:center;text-align:left;padding:8px 10px;border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-inset);background:var(--hs-bg-surface);color:var(--hs-text-primary);font:inherit;font-size:13px;cursor:pointer;transition:border-color var(--hs-dur-fast) var(--hs-ease-out),background-color var(--hs-dur-fast) var(--hs-ease-out) }
.run-row:hover,.run-row[aria-pressed='true'] { border-color:var(--hs-accent);background:var(--hs-bg-surface-hover) }
/* 在途运行的左缘只加一条强调细线，不叠加发光（§6.3） */
.run-row[data-live='true'] { box-shadow:inset 2px 0 0 var(--hs-accent) }
/* 骨架行：与真实记录同高，抽屉内读取不跳版 */
.skeleton-list { max-height:none }
.skeleton-run { cursor:default;grid-template-columns:minmax(0,1.2fr) auto }
.skeleton-run:hover { border-color:var(--hs-border-subtle);background:var(--hs-bg-surface) }
.sk-time { height:12px;width:60% }
.sk-pill { height:20px;border-radius:999px;width:76px }
.drawer-skeleton { display:grid;gap:8px }
.sk-line { height:12px;width:100% }
.sk-line.short { width:56% }
.run-meta { grid-column:1 / -1;color:var(--hs-text-secondary) }
.run-times { display:flex;gap:8px 18px;flex-wrap:wrap;margin:0 }
.run-times div { min-width:95px }
.run-times dt { font-size:12px;color:var(--hs-text-muted) }
.run-times dd { margin:0;font-size:13px }
.list { list-style:none;margin:0;padding:0;font-size:13px }
.gap-list { margin-top:8px;max-height:180px;overflow:auto }
.log-view { margin:8px 0 0;white-space:pre-wrap;overflow-wrap:anywhere;font-size:12px;line-height:1.6;background:var(--hs-bg-surface);border-radius:var(--hs-radius-inset);padding:10px;max-height:300px;overflow:auto }
.capability-note { font-size:12px;display:flex;gap:6px;align-items:center;flex-wrap:wrap }
</style>