<script setup lang="ts">
// 定时任务：只展示定时 Agent、数据与运维任务；实时任务在 /realtime-tasks 单独一页。
// GET /api/jobs 全量取回后在此按 task_group 过滤（realtime 与纯数据拉取组不进入本页），
// 再按「Agent / 数据 / 运维」分段筛选，保证与实时任务页互不重复。
import { computed, onMounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";
import TaskDetailPanel, { type TaskJob } from "../components/TaskDetailPanel.vue";
import TaskRunsPanel from "../components/TaskRunsPanel.vue";
import SideDrawer from "../components/SideDrawer.vue";
import UiCheckbox from "../components/forms/UiCheckbox.vue";
import UiInput from "../components/forms/UiInput.vue";
import UiSelect from "../components/forms/UiSelect.vue";
import UiTimePicker from "../components/forms/UiTimePicker.vue";
import {
  canBindAgent, clockText, executorText, executorTone, isLive, isScheduledTask, runStatusText, runStatusTone, taskGroupOf, VALUE_RESEARCH,
} from "../utils/task-status";
import "../styles/agent-ui.css";

interface AgentOption { id: string; name: string; status: string; current?: { version_no: number; model_key: string | null } | null }
interface InstanceRuntime { scheduler?: { running: boolean; reason: string }; can_write?: boolean; write_capabilities?: string[] }

type Panel = "detail" | "runs" | "config";
type Segment = "agent" | "data" | "ops";

const route = useRoute();
const instance = ref<InstanceInfo | null>(null);
const jobs = ref<TaskJob[]>([]);
const loading = ref(true);
const error = ref<string | null>(null);

const query = ref("");
const segment = ref<Segment>("agent");

const panel = ref<Panel | null>(null);
const detail = ref<TaskJob | null>(null);
const notice = ref<string | null>(null);
const runsFeedback = ref("");
const agents = ref<AgentOption[]>([]);
const agentsError = ref("");
const agentsLoading = ref(false);
interface AgentBinding {
  agent_ids: string[]; main_agent_id: string | null; owner_resolved?: boolean;
  owner_rule?: string; manage_path?: string; warnings?: string[];
  eligible_agent_ids?: string[]; updated_at?: string;
}
const agentBinding = ref<AgentBinding | null>(null);
const valueJob = computed(() => detail.value?.code === VALUE_RESEARCH);
const candidates = computed(() => {
  const binding = agentBinding.value;
  if (!binding) return [];
  return agents.value.filter(a => canBindAgent(a, binding.eligible_agent_ids));
});
const agentBusy = ref(false);
const agentError = ref<string | null>(null);
const configUpdatedAt = ref("");
const configBusy = ref(false);
const configError = ref<string | null>(null);
const registerBusy = ref(false);
let returnFocus: HTMLElement | null = null;

const today = new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
const canWrite = computed(() => (instance.value as unknown as InstanceRuntime | null)?.can_write === true);
const writeCapabilities = computed(() => (instance.value as unknown as InstanceRuntime | null)?.write_capabilities ?? []);
const canConfigure = computed(() => canWrite.value && writeCapabilities.value.includes("settings"));
const agentNames = computed(() => Object.fromEntries(agents.value.map((agent) => [agent.id, agent.name])));
const jobNames = computed(() => Object.fromEntries(jobs.value.map((job) => [job.code, job.name])));

/** 调度状态取实例真实运行态，不按运行模式推断。 */
const schedulerState = computed(() => {
  const runtime = (instance.value as unknown as InstanceRuntime | null)?.scheduler;
  if (!runtime) return "调度状态未知（实例信息未取到）";
  return runtime.running ? `调度运行中 · ${runtime.reason}` : `调度已关闭 · ${runtime.reason}`;
});

/** 本页任务：展示定时 Agent、数据与运维任务，剔除实时任务。 */
const scheduledJobs = computed(() => jobs.value.filter(isScheduledTask));
const segmentOf = (job: TaskJob): Segment => job.job_type === "datasource" ? "data" : taskGroupOf(job) === "ops" ? "ops" : "agent";
const SEGMENTS: Array<{ key: Segment; label: string }> = [
  { key: "agent", label: "Agent 任务" }, { key: "data", label: "数据任务" }, { key: "ops", label: "运维任务" },
];

const segmentJobs = computed(() => scheduledJobs.value.filter((job) => segmentOf(job) === segment.value));
const visible = computed(() => {
  const text = query.value.trim().toLowerCase();
  return segmentJobs.value.filter((job) => {
    if (!text) return true;
    return job.name.toLowerCase().includes(text)
      || job.code.toLowerCase().includes(text)
      || (job.schedule_text ?? job.cron).toLowerCase().includes(text);
  });
});

const statusText = runStatusText;
const statusTone = runStatusTone;
/** 在途任务数（本页全部定时任务）：只在工具栏出现一个汇总胶囊，不新增按钮。 */
const liveCount = computed(() => scheduledJobs.value.filter((job) => isLive(job.latest_run?.status)).length);

type FreqMode = "daily" | "weekdays" | "weekly" | "custom";
const WEEKDAYS = [
  { value: "1", label: "周一" }, { value: "2", label: "周二" }, { value: "3", label: "周三" },
  { value: "4", label: "周四" }, { value: "5", label: "周五" }, { value: "6", label: "周六" },
  { value: "0", label: "周日" },
];
const config = ref({ freqMode: "custom" as FreqMode, weekday: "5", time: "17:00", cron: "", trading_day_only: true, enabled: false });
const advancedCron = ref(false);
const CRON_PRESETS = [
  { label: "开市日 07:10", cron: "10 7 * * 1-5" },
  { label: "开市日 17:10", cron: "10 17 * * 1-5" },
  { label: "开市日 17:15", cron: "15 17 * * 1-5" },
  { label: "开市日 17:35", cron: "35 17 * * 1-5" },
  { label: "开市日 18:00", cron: "0 18 * * 1-5" },
  { label: "每周一 07:30", cron: "30 7 * * 1" },
  { label: "每周五 17:10", cron: "10 17 * * 5" },
  { label: "每周六 05:30", cron: "30 5 * * 6" },
];

async function loadAgents(): Promise<void> {
  agentsLoading.value = true;
  const result = await apiClient.get<AgentOption[]>("/api/agents");
  agentsLoading.value = false;
  agentsError.value = result.ok ? "" : result.message;
  if (result.ok) agents.value = result.data.filter((agent) => !(agent as unknown as { is_main?: boolean }).is_main);
}

async function loadBinding(code: string): Promise<void> {
  agentError.value = null;
  const result = await apiClient.get<AgentBinding>(`/api/jobs/${encodeURIComponent(code)}/agents`);
  if (detail.value?.code !== code || panel.value !== "config") return;
  if (!result.ok) agentError.value = result.message;
  else if (result.data.updated_at && result.data.updated_at !== configUpdatedAt.value) agentError.value = "任务已更新，请刷新任务列表后重新配置。";
  else if ((valueJob.value || (code === 'workbench_sector_analysis' && scheduledJobs.value.some(j => j.code === VALUE_RESEARCH)))
    && !Array.isArray(result.data.eligible_agent_ids)) agentError.value = "未取得可选流派，请重新读取。";
  else agentBinding.value = result.data;
}

async function saveAgents(): Promise<void> {
  if (!detail.value || !agentBinding.value || agentBusy.value || configBusy.value) return;
  const job = detail.value;
  agentBusy.value = true;
  agentError.value = null;
  const result = await apiClient.patch<AgentBinding>(`/api/jobs/${encodeURIComponent(job.code)}/agents`, {
    agent_ids: agentBinding.value.agent_ids,
    base_updated_at: configUpdatedAt.value,
  });
  agentBusy.value = false;
  if (detail.value !== job || panel.value !== 'config') return;
  if (!result.ok) { agentError.value = `${result.message}（${result.code}）`; return; }
  notice.value = `已保存「${job.name}」的 Agent 绑定`;
  if (result.data.updated_at) {
    agentBinding.value = result.data;
    configUpdatedAt.value = result.data.updated_at;
    job.updated_at = result.data.updated_at;
  }
  await load();
}

function toggleAgent(id: string): void {
  if (!agentBinding.value) return;
  notice.value = null;
  const list = agentBinding.value.agent_ids;
  agentBinding.value.agent_ids = list.includes(id) ? list.filter((item) => item !== id) : [...list, id];
}

async function registerTasks(): Promise<void> {
  registerBusy.value = true;
  notice.value = null;
  const result = await apiClient.post<{ created: string[]; existing: string[] }>("/api/tasks/register", {});
  registerBusy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  notice.value = `已登记 ${result.data.created.length} 项，已存在 ${result.data.existing.length} 项`;
  await load();
}

async function load(): Promise<void> {
  loading.value = true;
  error.value = null;
  void loadAgents();
  const [list, inst] = await Promise.all([
    apiClient.get<TaskJob[]>("/api/jobs"),
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
  ]);
  loading.value = false;
  instance.value = inst.ok ? inst.data : null;
  if (list.ok) {
    jobs.value = list.data;
    if (detail.value) detail.value = jobs.value.find((item) => item.code === detail.value?.code) ?? detail.value;
  } else error.value = `${list.message}（${list.code}）`;
}

/** 把 cron 解析成常用控件能表达的形式；解析不了就落到「自定义」。 */
function parseCron(cron: string): { mode: FreqMode; weekday: string; time: string } {
  const parts = cron.trim().split(/\s+/u);
  if (parts.length !== 5) return { mode: "custom", weekday: "5", time: "17:00" };
  const [minute, hour, dom, month, dow] = parts as [string, string, string, string, string];
  if (!/^\d{1,2}$/u.test(minute) || !/^\d{1,2}$/u.test(hour)) return { mode: "custom", weekday: "5", time: "17:00" };
  const time = `${hour.padStart(2, "0")}:${minute.padStart(2, "0")}`;
  if (dom !== "*" || month !== "*") return { mode: "custom", weekday: "5", time };
  if (dow === "*") return { mode: "daily", weekday: "5", time };
  if (dow === "1-5") return { mode: "weekdays", weekday: "5", time };
  if (/^[0-6]$/u.test(dow)) return { mode: "weekly", weekday: dow, time };
  return { mode: "custom", weekday: "5", time };
}

/** 控件 → cron；自定义模式直接用用户填的表达式。 */
function composedCron(): string {
  if (config.value.freqMode === "custom") return config.value.cron.trim();
  const [hour, minute] = config.value.time.split(":");
  const dow = config.value.freqMode === "daily" ? "*"
    : config.value.freqMode === "weekdays" ? "1-5"
      : config.value.weekday;
  return `${Number(minute)} ${Number(hour)} * * ${dow}`;
}

function openConfig(job: TaskJob): void {
  notice.value = null;
  const parsed = parseCron(job.cron);
  config.value = { freqMode: parsed.mode, weekday: parsed.weekday, time: parsed.time, cron: job.cron, trading_day_only: job.trading_day_only, enabled: job.enabled };
  advancedCron.value = parsed.mode === "custom";
  configUpdatedAt.value = job.updated_at ?? "";
  configError.value = null;
  agentBinding.value = null;
  agentError.value = null;
  panel.value = "config";
  if (segmentOf(job) === "agent") void loadBinding(job.code);
}

async function saveConfig(): Promise<void> {
  if (!detail.value) return;
  configBusy.value = true;
  configError.value = null;
  const result = await apiClient.patch(`/api/jobs/${encodeURIComponent(detail.value.code)}/schedule`, {
    cron: valueJob.value ? detail.value.cron : composedCron(),
    trading_day_only: config.value.trading_day_only,
    enabled: config.value.enabled,
    base_updated_at: configUpdatedAt.value,
  });
  configBusy.value = false;
  if (!result.ok) {
    configError.value = result.code === "CONFLICT"
      ? "这条任务已被别处改过，请刷新后重试（不会覆盖别人的修改）"
      : `${result.message}（${result.code}）`;
    return;
  }
  notice.value = `已保存「${detail.value.name}」的排程与启停`;
  panel.value = "detail";
  await load();
}

function selectJob(job: TaskJob, anchor?: Event): void {
  const target = anchor?.currentTarget;
  if (target instanceof HTMLTableRowElement) returnFocus = target.querySelector<HTMLButtonElement>(".task-name");
  else if (target instanceof HTMLElement) returnFocus = target;
  else if (panel.value === null || detail.value?.code !== job.code) returnFocus = null;
  detail.value = job;
  runsFeedback.value = "";
}

function restoreFocus(): void {
  if (panel.value !== null) return;
  (returnFocus?.isConnected ? returnFocus : document.querySelector<HTMLButtonElement>(
    `[data-job-row="${detail.value?.code}"] .task-name`,
  ))?.focus({ preventScroll: true });
}

function openDetail(job: TaskJob, anchor?: Event): void {
  selectJob(job, anchor);
  panel.value = "detail";
}

function openRecords(job: TaskJob, anchor?: Event, feedback = ""): void {
  selectJob(job, anchor);
  runsFeedback.value = feedback;
  panel.value = "runs";
}

function closePanel(): void {
  panel.value = null;
  restoreFocus();
}

function onSubmitted(message: string): void {
  notice.value = message;
  void load();
}

function openRouteTask(): void {
  const code = typeof route.query.code === "string" ? route.query.code : null;
  const job = code ? scheduledJobs.value.find((item) => item.code === code) : null;
  if (!job) return;
  segment.value = segmentOf(job);
  if (typeof route.query.run === "string" && /^\d+$/u.test(route.query.run)) openRecords(job, undefined, "");
  else if (route.query.config === '1' && canConfigure.value && job.registered) {
    selectJob(job);
    openConfig(job);
  }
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
        <h1 class="page-title">定时任务</h1>
        <span class="pill" :class="canWrite ? 'ok' : 'warn'">{{ canWrite ? "可写入" : "只读" }}</span>
        <span class="muted small">{{ schedulerState }}</span>
        <div class="head-actions">
          <router-link class="btn ghost" to="/task-runs">全部执行记录</router-link>
          <button v-if="canWrite" class="btn ghost" type="button" :disabled="registerBusy" @click="registerTasks">登记任务定义</button>
          <button class="btn ghost" type="button" :disabled="loading" @click="load">刷新</button>
        </div>
      </div>
      <p class="muted small">
        定时 Agent 任务、数据拉取与运维任务按北京时间和业务日历执行；盘中触发的实时任务见
        <router-link to="/realtime-tasks">实时任务</router-link>。
        <span v-if="!canWrite">当前实例{{ instance?.write_reason ?? "不可写" }}，只能查看定义与运行记录。</span>
      </p>
      <p v-if="notice" class="capability-note" role="status"><span class="pill ok">结果</span>{{ notice }}</p>
      <p v-if="error" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ error }}</p>
    </section>

    <section class="card">
      <div class="toolbar">
        <UiInput v-model="query" class="control search" type="search" placeholder="搜索任务名称或执行时机" aria-label="搜索任务" />
        <div class="segmented" role="group" aria-label="按任务类型筛选">
          <button v-for="item in SEGMENTS" :key="item.key" type="button" class="seg" :class="{ on: segment === item.key }"
                  :aria-pressed="segment === item.key" @click="segment = item.key">{{ item.label }}</button>
        </div>
        <span class="muted small num">{{ visible.length }} / {{ segmentJobs.length }} 项</span>
        <span v-if="liveCount" class="pill info num live-summary" data-testid="tasks-live-summary">
          <i class="hs-pulse-dot" aria-hidden="true"></i>{{ liveCount }} 项执行中
        </span>
      </div>

      <div v-if="loading && !jobs.length" class="skeleton-rows" role="status" aria-label="正在读取任务" data-testid="tasks-skeleton">
        <div v-for="row in 5" :key="row" class="skeleton-row">
          <span class="hs-skeleton sk-name"></span>
          <span class="hs-skeleton sk-meta"></span>
          <span class="hs-skeleton sk-meta"></span>
          <span class="hs-skeleton sk-pill"></span>
        </div>
      </div>
      <p v-else-if="error && !jobs.length" class="muted">未能读取任务列表。 <button class="btn small" @click="load">重试读取</button></p>
      <p v-else-if="!scheduledJobs.length" class="muted">暂无定时任务定义。</p>
      <p v-else-if="!segmentJobs.length" class="muted">此分类暂无任务。</p>
      <p v-else-if="!visible.length" class="muted">没有匹配的任务。 <button class="btn small" @click="query = ''">清除筛选</button></p>
      <div v-else class="table-scroll" role="region" aria-label="定时任务列表" tabindex="0"><table class="roster">
        <thead><tr><th>任务</th><th>执行时机</th><th>下次计划</th><th>最近运行</th><th>状态</th></tr></thead>
        <tbody>
          <tr v-for="job in visible" :key="job.code" :data-job-row="job.code" :data-live="isLive(job.latest_run?.status) ? 'true' : undefined" @click="openDetail(job, $event)">
            <td>
              <button class="link task-name" type="button" aria-haspopup="dialog" :aria-expanded="panel === 'detail' && detail?.code === job.code" @click.stop="openDetail(job, $event)">{{ job.name }}</button>
              <div class="muted small">{{ segment === "agent" ? "Agent 任务" : segment === "data" ? "数据任务" : "运维任务" }}</div>
            </td>
            <td>{{ job.schedule_text ?? job.cron }}</td>
            <td>
              <span class="num">{{ job.enabled ? clockText(job.next_run) : "未启用" }}</span>
              <div v-if="job.enabled && job.plan_is_estimate" class="muted small">预计：上游未就绪</div>
              <div v-else-if="job.deadline" class="muted small">硬截止 {{ job.deadline }}</div>
              <div v-else-if="job.expected_by" class="muted small">期望 {{ job.expected_by }} 前完成</div>
            </td>
            <td class="record-cell">
              <div class="record-status">
                <span v-if="job.latest_run" class="pill" :class="statusTone(job.latest_run.status)">
                  <i v-if="isLive(job.latest_run.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ statusText(job.latest_run.status) }}
                </span>
                <span v-else class="pill">暂无记录</span>
                <button class="link record-link" type="button" aria-haspopup="dialog" :aria-label="`${job.name}执行记录`" :aria-expanded="panel === 'runs' && detail?.code === job.code" @click.stop="openRecords(job, $event)">执行记录</button>
              </div>
              <div v-if="job.latest_run" class="muted small num">{{ job.latest_run.target_date ?? "—" }} · {{ clockText(job.latest_run.started_at ?? job.latest_run.scheduled_for) }}</div>
            </td>
            <td>
              <span class="pill" :class="job.enabled ? 'ok' : 'warn'">{{ job.enabled ? "启用" : "停用" }}</span>
              <div v-if="!job.registered" class="muted small">定义未登记</div>
              <div v-else class="muted small"><span class="pill" :class="executorTone(job)">{{ executorText(job) }}</span></div>
              <div v-if="(job.requires ?? []).length" class="muted small">需要能力：{{ (job.requires ?? []).join("、") }}</div>
            </td>
          </tr>
        </tbody>
      </table></div>
    </section>

    <SideDrawer v-if="panel === 'detail' && detail" :title="detail.name" :subtitle="detail.code" @close="closePanel">
      <template #meta>
        <span class="pill" :class="statusTone(detail.latest_run?.status ?? '')">
          <i v-if="isLive(detail.latest_run?.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ detail.latest_run ? statusText(detail.latest_run.status) : "暂无记录" }}
        </span>
        <button v-if="canConfigure && detail.registered" type="button" class="btn small" @click="openConfig(detail)">配置排程</button>
      </template>
      <TaskDetailPanel :key="detail.code" :job="detail" :today="today" :can-write="canWrite" :write-capabilities="writeCapabilities"
                       :job-names="jobNames" @records="(job) => openRecords(job)" @submitted="onSubmitted" />
    </SideDrawer>

    <SideDrawer v-if="panel === 'runs' && detail" :title="`执行记录 · ${detail.name}`" :subtitle="detail.code" @close="closePanel">
      <TaskRunsPanel :key="`runs-${detail.code}`" :job="detail" :today="today" :agent-names="agentNames" :feedback="runsFeedback" />
      <template #footer>
        <span class="muted small">记录按实际开始时间倒序；编号随 Agent 运行与数据拉取记录各自独立。</span>
      </template>
    </SideDrawer>

    <SideDrawer v-if="panel === 'config' && detail" :title="`配置排程 · ${detail.name}`" :subtitle="detail.code" @close="closePanel">
      <div class="config-body">
        <p v-if="valueJob" class="muted small">开市日 11:40（北京时间）按流派计划执行正式研究，时间固定。手动试跑不替代正式研究。</p>
        <template v-else>
        <div class="field"><span>执行时间（北京时间）</span>
          <div class="time-row">
            <UiSelect v-model="config.freqMode" class="control day-select" aria-label="执行日"
              :options="[{ value: 'daily', label: '每天' }, { value: 'weekdays', label: '工作日' }, { value: 'weekly', label: '每周指定日' }, { value: 'custom', label: '自定义（高级）' }]" />
            <UiSelect v-if="config.freqMode === 'weekly'" v-model="config.weekday" class="control day-select" aria-label="星期" :options="WEEKDAYS" />
            <UiTimePicker v-model="config.time" aria-label="执行时刻" />
          </div>
        </div>
        <p class="muted small">保存后的含义：{{ detail.schedule_text ?? detail.cron }}（以保存后为准）</p>
        <label class="check-line"><UiCheckbox v-model="advancedCron" />高级：直接编辑 cron</label>
        <UiInput v-if="advancedCron" v-model="config.cron" class="control" placeholder="15 17 * * 1-5" />
        <div v-if="advancedCron" class="cron-presets">
          <button v-for="preset in CRON_PRESETS" :key="preset.cron" class="btn ghost small" type="button" @click="config.cron = preset.cron">{{ preset.label }}</button>
        </div>
        </template>
        <div v-if="detail.job_type === 'analysis'" class="field">
          <span>{{ valueJob ? '参与价值研究的流派' : '执行 Agent' }}</span>
          <div v-if="detail.category === 'market'" class="agent-fixed">
            <span class="pill ok">固定系统主 Agent</span>
            <span>{{ agents.find((a) => a.id === agentBinding?.main_agent_id)?.name ?? "尚未指定主 Agent" }}</span>
            <span class="muted small">大盘只允许系统主 Agent（身份在 Agent 管理里设定）</span>
          </div>
          <div v-else-if="agentBinding?.owner_resolved" class="agent-fixed">
            <span class="pill warn">按来源/标的归属解析</span>
            <span>{{ agentBinding.owner_rule }}</span>
            <router-link class="btn ghost small" :to="agentBinding.manage_path ?? '/'">去管理</router-link>
          </div>
          <div v-else-if="!agentBinding">
            <button v-if="agentError" class="btn small" @click="loadBinding(detail.code)">重新读取绑定</button>
            <span v-else role="status">正在读取绑定…</span>
          </div>
          <p v-else-if="agentsLoading" role="status">正在读取可选 Agent…</p>
          <p v-else-if="agentsError" role="alert">{{ agentsError }} <button class="btn small" @click="loadAgents">重新读取 Agent</button></p>
          <div v-else class="agent-picker">
            <label v-for="agent in candidates" :key="agent.id" class="check-line">
              <UiCheckbox :disabled="agentBusy || configBusy" :model-value="agentBinding.agent_ids.includes(agent.id)" @update:model-value="toggleAgent(agent.id)" />
              {{ agent.name }}
              <span class="muted small">{{ agent.current?.model_key ?? "未绑模型" }} · v{{ agent.current?.version_no ?? "—" }}</span>
            </label>
            <p v-if="!candidates.length" class="muted small">暂无可选的已启用 Agent。</p>
            <p v-if="valueJob" class="muted small">至少选择一派。保存绑定后，新的定时研究和手动试跑使用所选流派，不改变历史记录。</p>
            <p v-else class="muted small">可多选：每个 Agent 独立出结论与入池结果，保存只影响之后的运行。</p>
          </div>
          <p v-for="warning in agentBinding?.warnings ?? []" :key="warning" class="capability-note"><span class="pill warn">待补授</span>{{ warning }}</p>
          <p v-if="agentError" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ agentError }}</p>
          <button v-if="detail.category !== 'market' && agentBinding && !agentBinding.owner_resolved" class="btn ghost small" type="button" :disabled="agentBusy || configBusy || agentsLoading || !!agentsError || !candidates.length || (valueJob && !agentBinding.agent_ids.length)" @click="saveAgents">{{ agentBusy ? '保存中…' : '保存绑定' }}</button>
          <p v-if="notice" role="status">{{ notice }}</p>
        </div>

        <label class="check-line" :class="{ locked: detail.trading_day_only }">
          <UiCheckbox v-model="config.trading_day_only" :disabled="detail.trading_day_only" />
          只在开市日执行
          <span v-if="detail.trading_day_only" class="muted small">（业务固定：按开市日日历跑，不能改成休市日执行）</span>
        </label>
        <label class="check-line">
          <UiCheckbox v-model="config.enabled" />
          启用（启用后由调度器在时点领取；实例调度关闭时不会真的跑）
        </label>
        <p v-if="configError" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ configError }}</p>
      </div>
      <template #footer>
        <button class="btn primary" type="button" :disabled="agentBusy || configBusy || !canConfigure" @click="saveConfig">{{ valueJob ? '保存启停' : '保存' }}</button>
        <button class="btn ghost" type="button" @click="panel = 'detail'">取消</button>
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
.segmented { display:inline-flex;flex-wrap:wrap;border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-panel) }
.seg { border:0;background:transparent;padding:6px 12px;font:inherit;font-size:13px;cursor:pointer;color:var(--hs-text-secondary);transition:background-color var(--hs-dur-fast) var(--hs-ease-out),color var(--hs-dur-fast) var(--hs-ease-out) }
.seg:hover { color:var(--hs-text-primary) }
.seg.on { background:var(--hs-bg-inset);color:var(--hs-text-primary);font-weight:600 }
.roster { width:100%;border-collapse:collapse }
.roster th,.roster td { text-align:left;padding:10px 8px;border-bottom:1px solid var(--hs-border-subtle);font-size:13px;vertical-align:top }
/* 行悬停 / 键盘焦点：底色与左侧指示条统一走 --hs-dur-fast，不加阴影（DESIGN.md §6.3） */
.roster tbody tr { cursor:pointer;transition:background-color var(--hs-dur-fast) var(--hs-ease-out) }
.roster tbody tr:hover td,.roster tbody tr:focus-within td { background:var(--hs-bg-surface-hover) }
.roster tbody tr:hover td:first-child { box-shadow:inset 2px 0 0 var(--hs-border-strong) }
.roster tbody tr[data-live='true']:hover td:first-child { box-shadow:inset 2px 0 0 var(--hs-accent) }
.link { border:0;background:none;padding:0;font:inherit;color:var(--hs-accent-text);cursor:pointer;text-align:left }
.task-name { font-weight:600 }
.record-status { display:flex;align-items:center;gap:8px;white-space:nowrap }
.record-link { flex:none;font-size:12px;min-height:34px }
.link:hover { text-decoration:underline }
.check-line { display:flex;align-items:center;gap:8px;font-size:13px;flex-wrap:wrap }
.check-line.locked { color:var(--hs-text-secondary) }
.config-body { display:grid;gap:10px;font-size:13px }
.time-row { display:flex;gap:8px;flex-wrap:wrap }
.day-select { max-width:160px }
.agent-fixed { display:flex;gap:8px;align-items:center;flex-wrap:wrap }
.agent-picker { display:flex;flex-direction:column;gap:4px;margin:6px 0 }
.cron-presets { display:flex;gap:8px;flex-wrap:wrap }
.capability-note { font-size:12px;display:flex;gap:6px;align-items:center;flex-wrap:wrap }
.live-summary { gap:6px }
/* 骨架行：与真实行同高，首屏不跳版（DESIGN.md §6.2 加载态） */
.skeleton-rows { display:grid;border-top:1px solid var(--hs-border-subtle) }
.skeleton-row {
  display:grid;grid-template-columns:minmax(0,1.6fr) minmax(0,1.2fr) minmax(0,1.1fr) 120px;gap:12px;align-items:center;
  padding:12px 8px;border-bottom:1px solid var(--hs-border-subtle);
}
.sk-name { height:14px;width:72% }
.sk-meta { height:12px;width:58% }
.sk-pill { height:20px;border-radius:999px;width:104px }
@media (max-width:767px) {
  .search { max-width:none }
  .roster :is(th,td):is(:nth-child(3),:nth-child(5)) { display:none }
  .roster th,.roster td { padding:7px 5px }
  .roster .link,.seg { min-height:44px }
  .skeleton-row { grid-template-columns:minmax(0,1fr) 96px;gap:8px }
  .skeleton-row .sk-meta + .sk-meta { display:none }
}
</style>
