<script setup lang="ts">
// 实时任务：盘中大盘 / 板块分析与两池复核（task_group === 'realtime'）。
// 这类任务没有 cron 排程，只按需手动触发；详情与执行记录抽屉与定时任务页一致。
import { computed, onMounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";
import TaskDetailPanel, { type TaskJob } from "../components/TaskDetailPanel.vue";
import TaskRunsPanel from "../components/TaskRunsPanel.vue";
import SideDrawer from "../components/SideDrawer.vue";
import UiInput from "../components/forms/UiInput.vue";
import {
  clockText, executorText, executorTone, isLive, isRealtimeTask, runStatusText, runStatusTone, triggerText,
} from "../utils/task-status";
import "../styles/agent-ui.css";

interface AgentOption { id: string; name: string; status: string }
interface InstanceRuntime { can_write?: boolean; write_capabilities?: string[] }
type Panel = "detail" | "runs";

const route = useRoute();
const instance = ref<InstanceInfo | null>(null);
const jobs = ref<TaskJob[]>([]);
const loading = ref(true);
const error = ref<string | null>(null);
const query = ref("");
const panel = ref<Panel | null>(null);
const detail = ref<TaskJob | null>(null);
const agents = ref<AgentOption[]>([]);
const notice = ref<string | null>(null);
const runsFeedback = ref("");
/** 正在触发中的任务 code：按钮禁用并显示出进行文案，重复点击不重复提交。 */
const triggering = ref<string | null>(null);
let returnFocus: HTMLElement | null = null;

const today = new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
const canWrite = computed(() => (instance.value as unknown as InstanceRuntime | null)?.can_write === true);
const writeCapabilities = computed(() => (instance.value as unknown as InstanceRuntime | null)?.write_capabilities ?? []);
const agentNames = computed(() => Object.fromEntries(agents.value.map((agent) => [agent.id, agent.name])));
const jobNames = computed(() => Object.fromEntries(jobs.value.map((job) => [job.code, job.name])));
const realtimeJobs = computed(() => jobs.value.filter((job) => isRealtimeTask(job)));
const visible = computed(() => {
  const text = query.value.trim().toLowerCase();
  return realtimeJobs.value.filter((job) => !text
    || job.name.toLowerCase().includes(text)
    || job.code.toLowerCase().includes(text));
});
const canRun = (job: TaskJob) => canWrite.value && job.registered && job.executor === "ready"
  && writeCapabilities.value.includes(job.run_capability);
/** 在途任务：状态胶囊内显示 6px 呼吸点，交易员一眼看出哪条正在跑。 */
const liveCount = computed(() => realtimeJobs.value.filter((job) => isLive(job.latest_run?.status)).length);

async function load(): Promise<void> {
  loading.value = true;
  error.value = null;
  const [list, inst, agentList] = await Promise.all([
    apiClient.get<TaskJob[]>("/api/jobs"),
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
    apiClient.get<AgentOption[]>("/api/agents"),
  ]);
  loading.value = false;
  instance.value = inst.ok ? inst.data : null;
  if (agentList.ok) agents.value = agentList.data.filter((agent) => !(agent as unknown as { is_main?: boolean }).is_main);
  if (list.ok) {
    jobs.value = list.data;
    if (detail.value) detail.value = jobs.value.find((item) => item.code === detail.value?.code) ?? detail.value;
  } else error.value = `${list.message}（${list.code}）`;
}

function selectJob(job: TaskJob, anchor?: Event): void {
  const target = anchor?.currentTarget;
  if (target instanceof HTMLElement) returnFocus = target;
  detail.value = job;
  runsFeedback.value = "";
}

function openDetail(job: TaskJob, anchor?: Event): void {
  const row = (anchor?.currentTarget as HTMLElement | null)?.closest("tr")?.querySelector<HTMLButtonElement>(".task-name");
  selectJob(job, anchor ?? undefined);
  if (row) returnFocus = row;
  panel.value = "detail";
}

function openRecords(job: TaskJob, anchor?: Event, feedback = ""): void {
  selectJob(job, anchor);
  runsFeedback.value = feedback;
  panel.value = "runs";
}

function closePanel(): void {
  panel.value = null;
  if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
  else document.querySelector<HTMLButtonElement>(`[data-job-row="${detail.value?.code}"] .task-name`)?.focus({ preventScroll: true });
}

/** 手动触发：目标日为今天，提交后直接打开该任务的执行记录并定位到受理的运行。 */
async function trigger(job: TaskJob): Promise<void> {
  if (!canRun(job) || triggering.value) return;
  triggering.value = job.code;
  notice.value = null;
  const result = await apiClient.post<{ id: string; target_date: string; status: string; reused: boolean }>(
    `/api/jobs/${encodeURIComponent(job.code)}/trigger`,
    { target_date: today },
  );
  triggering.value = null;
  if (!result.ok) {
    notice.value = `「${job.name}」提交失败：${result.message}`;
    return;
  }
  const { id, target_date, reused } = result.data;
  notice.value = `${reused ? "已定位在途运行" : "已提交运行"} #${id} · ${target_date} · ${job.name}`;
  await load();
  const fresh = jobs.value.find((item) => item.code === job.code) ?? job;
  openRecords(fresh, undefined, `目标日 ${target_date}`);
}

function openRouteTask(): void {
  const code = typeof route.query.code === "string" ? route.query.code : null;
  const job = code ? jobs.value.find((item) => item.code === code) : null;
  if (!job || !isRealtimeTask(job)) return;
  if (typeof route.query.run === "string" && /^\d+$/u.test(route.query.run)) openRecords(job, undefined, "");
  else openDetail(job);
}

onMounted(async () => {
  await load();
  openRouteTask();
});
watch(() => route.query.code, openRouteTask);
</script>

<template>
  <div class="tasks">
    <section class="card">
      <div class="card-head">
        <h1 class="page-title">实时任务</h1>
        <span class="pill" :class="canWrite ? 'ok' : 'warn'">{{ canWrite ? "可写入" : "只读" }}</span>
        <div class="head-actions">
          <router-link class="btn ghost" to="/tasks">定时任务</router-link>
          <router-link class="btn ghost" to="/task-runs">全部执行记录</router-link>
          <button class="btn ghost" type="button" :disabled="loading" @click="load">刷新</button>
        </div>
      </div>
      <p class="muted small">
        盘中大盘分析、盘中板块分析、关注池复核与自选研究复核不设定时排程，只在需要时手动触发；
        与定时任务共用同一套 Agent 管线，按盘中口径取数。
        <span v-if="!canWrite">当前实例{{ instance?.write_reason ?? "不可写" }}，只能查看定义与运行记录。</span>
      </p>
      <p v-if="notice" class="capability-note" role="status"><span class="pill ok">受理</span>{{ notice }}</p>
      <p v-if="error" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ error }}</p>
    </section>

    <section class="card">
      <div class="toolbar">
        <UiInput v-model="query" class="control search" type="search" placeholder="搜索任务名称或编码" aria-label="搜索实时任务" />
        <span class="muted small num">{{ visible.length }} / {{ realtimeJobs.length }} 项</span>
        <span v-if="liveCount" class="pill info num live-summary" data-testid="realtime-live-summary">
          <i class="hs-pulse-dot" aria-hidden="true"></i>{{ liveCount }} 项执行中
        </span>
      </div>

      <div v-if="loading && !jobs.length" class="skeleton-rows" role="status" aria-label="正在读取实时任务" data-testid="realtime-skeleton">
        <div v-for="row in 4" :key="row" class="skeleton-row">
          <span class="hs-skeleton sk-name"></span>
          <span class="hs-skeleton sk-meta"></span>
          <span class="hs-skeleton sk-pill"></span>
          <span class="hs-skeleton sk-btn"></span>
        </div>
      </div>
      <p v-else-if="error && !jobs.length" class="muted">未能读取任务列表。 <button class="btn small" @click="load">重试读取</button></p>
      <p v-else-if="!realtimeJobs.length" class="muted">暂无实时任务定义。 <button class="btn small" @click="load">重新读取</button></p>
      <p v-else-if="!visible.length" class="muted">没有匹配的任务。 <button class="btn small" @click="query = ''">清除筛选</button></p>
      <div v-else class="table-scroll" role="region" aria-label="实时任务列表" tabindex="0"><table class="roster">
        <thead><tr><th>任务</th><th>触发方式</th><th>最近运行</th><th>执行器</th><th>操作</th></tr></thead>
        <tbody>
          <tr v-for="job in visible" :key="job.code" :data-job-row="job.code" :data-live="isLive(job.latest_run?.status) ? 'true' : undefined">
            <td>
              <button class="link task-name" type="button" aria-haspopup="dialog" :aria-expanded="panel === 'detail' && detail?.code === job.code" @click="openDetail(job, $event)">{{ job.name }}</button>
              <div class="muted small">盘中 · 手动触发</div>
            </td>
            <td>手动触发（无定时排程）</td>
            <td class="record-cell">
              <div class="record-status">
                <span v-if="job.latest_run" class="pill" :class="runStatusTone(job.latest_run.status)">
                  <i v-if="isLive(job.latest_run.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ runStatusText(job.latest_run.status) }}
                </span>
                <span v-else class="pill">暂无记录</span>
                <button class="link record-link" type="button" aria-haspopup="dialog" :aria-label="`${job.name}执行记录`" :aria-expanded="panel === 'runs' && detail?.code === job.code" @click="openRecords(job, $event)">执行记录</button>
              </div>
              <div v-if="job.latest_run" class="muted small num">
                #{{ job.latest_run.id }} · {{ job.latest_run.target_date ?? "—" }} · {{ triggerText(job.latest_run) }} ·
                {{ clockText(job.latest_run.started_at ?? job.latest_run.scheduled_for) }}
              </div>
            </td>
            <td>
              <span class="pill" :class="executorTone(job)">{{ job.registered ? executorText(job) : "定义未登记" }}</span>
            </td>
            <td>
              <button class="btn primary small" type="button" :disabled="!canRun(job) || triggering === job.code" @click="trigger(job)">
                {{ triggering === job.code ? "提交中…" : "手动触发" }}
              </button>
            </td>
          </tr>
        </tbody>
      </table></div>
    </section>

    <SideDrawer v-if="panel === 'detail' && detail" :title="detail.name" :subtitle="detail.code" @close="closePanel">
      <template #meta>
        <span class="pill" :class="runStatusTone(detail.latest_run?.status ?? '')">
          <i v-if="isLive(detail.latest_run?.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ detail.latest_run ? runStatusText(detail.latest_run.status) : "暂无记录" }}
        </span>
      </template>
      <TaskDetailPanel :key="detail.code" :job="detail" :today="today" :can-write="canWrite" :write-capabilities="writeCapabilities"
                       :job-names="jobNames" realtime @records="(job) => openRecords(job)" @submitted="(message) => { notice = message; void load(); }" />
    </SideDrawer>

    <SideDrawer v-if="panel === 'runs' && detail" :title="`执行记录 · ${detail.name}`" :subtitle="detail.code" @close="closePanel">
      <TaskRunsPanel :key="`runs-${detail.code}`" :job="detail" :today="today" :agent-names="agentNames" :feedback="runsFeedback" />
      <template #footer>
        <span class="muted small">实时任务与定时任务共用同一运行表，编号连续；按实际开始时间倒序。</span>
      </template>
    </SideDrawer>
  </div>
</template>

<style scoped>
.card-head { display:flex;align-items:center;gap:10px;flex-wrap:wrap;margin-bottom:6px }
.head-actions { margin-left:auto }
.muted { color:var(--hs-text-secondary);font-size:12px }
.small { font-size:12px }
.toolbar { display:flex;gap:10px;align-items:center;flex-wrap:wrap;margin-bottom:12px }
.search { min-width:0;flex:1 1 220px;max-width:360px }
.roster { width:100%;border-collapse:collapse }
.roster th,.roster td { text-align:left;padding:10px 8px;border-bottom:1px solid var(--hs-border-subtle);font-size:13px;vertical-align:top }
/* 行悬停与键盘焦点：border-color / 底色统一走动效令牌，不额外加阴影（§6.3） */
.roster tbody tr { cursor:pointer;transition:background-color var(--hs-dur-fast) var(--hs-ease-out) }
.roster tbody tr:hover td,.roster tbody tr:focus-within td { background:var(--hs-bg-surface-hover) }
.roster tbody tr:hover td:first-child { box-shadow:inset 2px 0 0 var(--hs-border-strong) }
.roster tbody tr[data-live='true']:hover td:first-child { box-shadow:inset 2px 0 0 var(--hs-accent) }
.link { border:0;background:none;padding:0;font:inherit;color:var(--hs-accent-text);cursor:pointer;text-align:left }
.task-name { font-weight:600 }
.link:hover { text-decoration:underline }
.record-status { display:flex;align-items:center;gap:8px;white-space:nowrap }
.record-link { flex:none;font-size:12px;min-height:34px }
.capability-note { font-size:12px;display:flex;gap:6px;align-items:center;flex-wrap:wrap }
.live-summary { gap:6px }
/* 骨架行：与真实行同高，首屏不跳版（DESIGN.md §6.2 加载态） */
.skeleton-rows { display:grid;gap:0;border-top:1px solid var(--hs-border-subtle) }
.skeleton-row {
  display:grid;grid-template-columns:minmax(0,1.6fr) minmax(0,1.2fr) 96px 88px;gap:12px;align-items:center;
  padding:12px 8px;border-bottom:1px solid var(--hs-border-subtle);
}
.sk-name { height:14px;width:72% }
.sk-meta { height:12px;width:56% }
.sk-pill { height:20px;border-radius:999px }
.sk-btn { height:28px;border-radius:var(--hs-radius-inset) }
@media (max-width:767px) {
  .search { max-width:none }
  .roster :is(th,td):is(:nth-child(2),:nth-child(4)) { display:none }
  .roster th,.roster td { padding:7px 5px }
  .roster .link,.roster .btn { min-height:44px }
  .skeleton-row { grid-template-columns:minmax(0,1fr) 84px 84px;gap:8px }
  .sk-meta { display:none }
}
</style>