<script setup lang="ts">
import RunTimeline from "../components/RunTimeline.vue";
import UiCheckbox from "../components/forms/UiCheckbox.vue";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import UiInput from "../components/forms/UiInput.vue";
import UiSelect from "../components/forms/UiSelect.vue";
import UiTimePicker from "../components/forms/UiTimePicker.vue";
import { computed, onMounted, ref, watch } from "vue";
import { today } from "@internationalized/date";
import { useRoute } from "vue-router";
import { DialogClose, DialogContent, DialogDescription, DialogOverlay, DialogPortal, DialogRoot, DialogTitle } from "reka-ui";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";
import "../styles/agent-ui.css";

interface JobRunBrief {
  id: string;
  target_date: string | null;
  status: string;
  attempt_count: number;
  scheduled_for: string | null;
  started_at: string | null;
  finished_at: string | null;
  data_gaps?: unknown;
}

interface JobDependency { code: string; mode: "same_day" | "latest" | "previous_official" | "same_target_optional" | "market_facts"; ready: boolean; blocking: boolean; reason: string }
interface AgentOption { id: string; name: string; status: string; current?: { version_no: number; model_key: string | null } | null }
interface Job {
  code: string;
  name: string;
  group: "data" | "agent" | "ops";
  category: "data" | "market" | "sector" | "ops";
  deadline: string | null;
  expected_by: string | null;
  congestion_note: string | null;
  dependency_gaps: string[];
  plan_is_estimate: boolean;
  job_type: string;
  cron: string;
  schedule_text: string | null;
  trading_day_only: boolean;
  enabled: boolean;
  registered: boolean;
  executor: "ready" | "pending";
  historical_run: boolean;
  run_capability: string;
  executor_state?: "not_wired" | "wired" | "wired_unverified";
  requires?: string[];
  legacy_code: string | null;
  legacy_enabled: boolean;
  depends_on: JobDependency[];
  dependencies_ready: boolean;
  purpose: string;
  next_run: string | null;
  upcoming: string[];
  latest_run: JobRunBrief | null;
  updated_at: string | null;
}

interface JobRun extends JobRunBrief {
  created_at: string;
  trigger_kind: string;
  next_retry_at: string | null;
  backfill_of: string | null;
  can_backfill: boolean;
  job?: {code:string};
  log: string;
}

interface PromptRevision { revision_id: string; revision_no: number; content: string }
interface TaskPrompt {
  base: PromptRevision | null;
  instruction: string;
  owner_rule: string | null;
  agents: Array<{ id: string; name: string; status: string; version_no: number | null; role_prompt: string | null;
    workflow: (PromptRevision & { source: 'agent' | 'inherit' }) | null; tools: string[] }>;
}
type Panel = "detail" | "runs" | "config";

const route = useRoute();
const instance = ref<InstanceInfo | null>(null);
const jobs = ref<Job[]>([]);
const loading = ref(true);
const error = ref<string | null>(null);

const query = ref("");
const groupFilter = ref<Job["group"]>("data");

const panel = ref<Panel | null>(null);
const detail = ref<Job | null>(null);
const currentDay = ref(today("Asia/Shanghai").toString());
const manualDay = ref(currentDay.value);
const runDate = ref("");
const runs = ref<JobRun[]>([]);
const runsLoading = ref(false);
const runDetail = ref<JobRun | null>(null);
const selectedRun = ref(''), runLoading = ref(false), runError = ref(''), runsError = ref('');
const prompt = ref<TaskPrompt | null>(null);
const promptLoading = ref(false), promptError = ref("");
const manualBusy = ref(false), manualError = ref(""), manualNotice = ref("");
const pendingBackfill = ref<JobRun | null>(null);
const agentNames = computed(() => Object.fromEntries(agents.value.map(a => [a.id, a.name])));
let request = 0, listRequest = 0, promptRequest = 0;
let returnFocus: HTMLElement | null = null;

const canWrite = computed(() => instance.value?.can_write === true);
const canConfigure = computed(() => canWrite.value && instance.value?.write_capabilities?.includes("settings") === true);
const canRun = computed(() => canWrite.value && detail.value?.registered === true && detail.value.executor === "ready"
  && instance.value?.write_capabilities?.includes(detail.value.run_capability) === true);
/** 调度状态取实例真实运行态，不按运行模式推断。 */
const schedulerState = computed(() => {
  const runtime = (instance.value as unknown as { scheduler?: { running: boolean; reason: string } } | null)?.scheduler;
  if (!runtime) return "调度状态未知（实例信息未取到）";
  return runtime.running ? `调度运行中 · ${runtime.reason}` : `调度已关闭 · ${runtime.reason}`;
});

const GROUP_LABEL: Record<string, string> = { data: "数据任务", agent: "Agent 任务", ops: "运维任务" };
const CATEGORY_LABEL: Record<string, string> = { data: "数据", market: "大盘", sector: "板块", ops: "运维" };

const groupOf = (job: Job): "data" | "agent" | "ops" => job.group;

const groupJobs = computed(() => jobs.value.filter(job => groupOf(job) === groupFilter.value));
const visible = computed(() => groupJobs.value
  .filter((job) => {
    const text = query.value.trim().toLowerCase();
    if (!text) return true;
    return job.name.toLowerCase().includes(text)
      || job.code.toLowerCase().includes(text)
      || (job.schedule_text ?? job.cron).toLowerCase().includes(text);
  }));

const statusText = (status: string): string => {
  if (status === "planned") return "待放行";
  if (status === "acquiring") return "取数中";
  if (status === "committing") return "提交中";
  if (status === "success") return "成功";
  if (status === "partial") return "部分成功";
  if (status === "failed") return "失败";
  if (status === "missed") return "错过窗口";
  if (status === "running") return "运行中";
  if (status === "queued") return "排队中";
  if (status === "cancelled") return "已取消";
  if (status === "waiting") return "等待数据";
  return status;
};
// 执行器状态分开显示：注册≠可运行，成功过才算已验证
const executorText = (job: { executor?: string; executor_state?: string }): string => {
  const state = job.executor_state ?? (job.executor === "pending" ? "not_wired" : "wired");
  if (state === "not_wired") return "执行器未接入";
  if (state === "wired_unverified") return "已接入，待验证";
  return "已接入";
};

const statusTone = (status: string): string => {
  if (status === "success") return "ok";
  if (status === "partial") return "warn";
  if (["planned", "running", "queued", "acquiring", "committing"].includes(status)) return "info";
  if (status === "cancelled") return "";
  return status === "waiting" ? "warn" : "bad";
};

const clock = (iso: string | null): string => {
  if (!iso) return "—";
  return new Date(iso).toLocaleString("zh-CN", { timeZone: "Asia/Shanghai", hour12: false });
};

const DEP_MODE_LABEL: Record<string, string> = {
  same_day: "当日", latest: "有效期内", previous_official: "上一正式产物", same_target_optional: "同日可选", market_facts: "库内行情",
};

function triggerLabel(run: JobRun): string {
  return run.backfill_of ? `补跑 #${run.backfill_of}` : run.trigger_kind === "cron" ? "定时" : "手动";
}

const pendingDay = computed(() => detail.value?.historical_run ? pendingBackfill.value?.target_date : currentDay.value);
const runGaps = computed(() => Array.isArray(runDetail.value?.data_gaps) ? runDetail.value.data_gaps : []);

type FreqMode = "daily" | "weekdays" | "weekly" | "custom";
const WEEKDAYS = [
  { value: "1", label: "周一" }, { value: "2", label: "周二" }, { value: "3", label: "周三" },
  { value: "4", label: "周四" }, { value: "5", label: "周五" }, { value: "6", label: "周六" },
  { value: "0", label: "周日" },
];
const config = ref({
  freqMode: "custom" as FreqMode,
  weekday: "5",
  time: "17:00",
  cron: "",
  trading_day_only: true,
  enabled: false,
});
const advancedCron = ref(false);
const agents = ref<AgentOption[]>([]);
const agentBinding = ref<{
  agent_ids: string[]; main_agent_id: string | null;
  owner_resolved?: boolean; owner_rule?: string; manage_path?: string;
  warnings?: string[];
} | null>(null);
const agentBusy = ref(false);
const agentError = ref<string | null>(null);
const configUpdatedAt = ref("");
const configBusy = ref(false);
const configError = ref<string | null>(null);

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

const registerBusy = ref(false);
const notice = ref<string | null>(null);

async function loadAgents(): Promise<void> {
  const result = await apiClient.get<AgentOption[]>("/api/agents");
  if (result.ok) agents.value = result.data.filter((agent) => !(agent as unknown as { is_main?: boolean }).is_main);
}

async function loadBinding(code: string): Promise<void> {
  const result = await apiClient.get<{
    agent_ids: string[]; main_agent_id: string | null; owner_resolved?: boolean;
    owner_rule?: string; manage_path?: string; warnings?: string[];
  }>(`/api/jobs/${encodeURIComponent(code)}/agents`);
  if (detail.value?.code === code && panel.value === "config") agentBinding.value = result.ok ? result.data : null;
}

async function saveAgents(): Promise<void> {
  if (!detail.value || !agentBinding.value) return;
  agentBusy.value = true;
  agentError.value = null;
  const result = await apiClient.patch(`/api/jobs/${encodeURIComponent(detail.value.code)}/agents`, {
    agent_ids: agentBinding.value.agent_ids,
    base_updated_at: detail.value.updated_at ?? "",
  });
  agentBusy.value = false;
  if (!result.ok) { agentError.value = `${result.message}（${result.code}）`; return; }
  notice.value = `已保存「${detail.value.name}」的 Agent 绑定`;
  await load();
}

function toggleAgent(id: string): void {
  if (!agentBinding.value) return;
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
    apiClient.get<Job[]>("/api/jobs"),
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
  ]);
  loading.value = false;
  instance.value = inst.ok ? inst.data : null;
  if (list.ok) {
    jobs.value = list.data;
    if (detail.value) detail.value = jobs.value.find((item) => item.code === detail.value?.code) ?? detail.value;
  }
  else error.value = `${list.message}（${list.code}）`;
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

function openConfig(job: Job): void {
  const parsed = parseCron(job.cron);
  config.value = {
    freqMode: parsed.mode,
    weekday: parsed.weekday,
    time: parsed.time,
    cron: job.cron,
    trading_day_only: job.trading_day_only,
    enabled: job.enabled,
  };
  advancedCron.value = parsed.mode === "custom";
  configUpdatedAt.value = job.updated_at ?? "";
  configError.value = null;
  agentBinding.value = null;
  agentError.value = null;
  panel.value = "config";
  if (job.group === "agent") void loadBinding(job.code);
}

async function saveConfig(): Promise<void> {
  if (!detail.value) return;
  configBusy.value = true;
  configError.value = null;
  const result = await apiClient.patch(`/api/jobs/${encodeURIComponent(detail.value.code)}/schedule`, {
    cron: composedCron(),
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

function selectJob(job: Job, anchor?: Event): void {
  const target = anchor?.currentTarget;
  if (target instanceof HTMLTableRowElement) returnFocus = target.querySelector<HTMLButtonElement>(".task-name");
  else if (target instanceof HTMLElement) returnFocus = target;
  else if (panel.value === null || detail.value?.code !== job.code) returnFocus = null;
  detail.value = job;
  currentDay.value = today("Asia/Shanghai").toString();
  manualError.value = "";
  manualNotice.value = "";
  pendingBackfill.value = null;
}

function onPanelClose(closing: Panel): void {
  if (panel.value !== closing) return;
  panel.value = closing === "config" ? "detail" : null;
}

function restoreFocus(event: Event): void {
  event.preventDefault();
  if (panel.value === null) (returnFocus?.isConnected ? returnFocus : document.querySelector<HTMLButtonElement>(
    `[data-job-row="${detail.value?.code}"] .task-name`,
  ))?.focus({ preventScroll: true });
}

function focusDrawerTitle(event: Event): void {
  const title = (event.target as HTMLElement | null)?.querySelector<HTMLElement>(".drawer-title");
  if (!title) return;
  event.preventDefault();
  title.focus({ preventScroll: true });
}

async function loadPrompt(): Promise<void> {
  const job = detail.value;
  if (!job?.registered) return;
  const seq = ++promptRequest;
  promptLoading.value = true;
  promptError.value = "";
  const result = await apiClient.get<TaskPrompt | null>(`/api/jobs/${encodeURIComponent(job.code)}/prompt?detail=1`);
  if (seq !== promptRequest || detail.value?.code !== job.code) return;
  promptLoading.value = false;
  if (result.ok) prompt.value = result.data;
  else promptError.value = result.message;
}

function openDetail(job: Job, anchor?: Event): void {
  selectJob(job, anchor);
  manualDay.value = currentDay.value;
  prompt.value = null;
  promptError.value = "";
  promptLoading.value = false;
  panel.value = "detail";
  void loadPrompt();
}

function openRecords(job: Job, runId = "", date = "", anchor?: Event, feedback = ""): void {
  selectJob(job, anchor);
  ++request;
  runDate.value = date;
  selectedRun.value = "";
  runLoading.value = false;
  runError.value = "";
  runDetail.value = null;
  runs.value = [];
  manualNotice.value = feedback;
  panel.value = "runs";
  void loadRuns();
  if (runId) void openRun(runId);
}

async function loadRuns(): Promise<void> {
  const job = detail.value;
  const seq = ++listRequest;
  runsError.value = "";
  if (!job?.registered) { runsLoading.value = false; return; }
  runsLoading.value = true;
  const query = new URLSearchParams({ limit: runDate.value ? "100" : "50" });
  if (runDate.value) query.set("date", runDate.value);
  const result = await apiClient.get<JobRun[]>(`/api/jobs/${encodeURIComponent(job.code)}/runs?${query}`);
  if (seq !== listRequest || panel.value !== "runs" || detail.value?.code !== job.code) return;
  runsLoading.value = false;
  if (result.ok) runs.value = result.data; else runsError.value = result.message;
}

async function openRun(runId: string): Promise<void> {
  const seq = ++request;
  pendingBackfill.value = null;
  selectedRun.value = runId; runDetail.value = null; runLoading.value = true; runError.value = '';
  const result = await apiClient.get<JobRun>(`/api/job-runs/${encodeURIComponent(runId)}`);
  if (seq !== request || panel.value !== "runs") return;
  runLoading.value = false;
  if (result.ok && result.data.job?.code === detail.value?.code) runDetail.value = result.data;
  else runError.value = result.ok ? '此运行不属于当前任务。' : result.message;
}

function filterRuns(date: string): void {
  runDate.value = date;
  ++request;
  selectedRun.value = "";
  runDetail.value = null;
  runLoading.value = false;
  runError.value = "";
  pendingBackfill.value = null;
  void loadRuns();
}

function refreshRecords(): void {
  void loadRuns();
  if (selectedRun.value) void openRun(selectedRun.value);
}

async function submitManual(source?: JobRun): Promise<void> {
  const job = detail.value;
  if (!job || !canRun.value || manualBusy.value) return;
  const target = source ? pendingDay.value : job.historical_run ? manualDay.value : currentDay.value;
  if (!target) return;
  manualBusy.value = true;
  manualError.value = "";
  const result = await apiClient.post<{ id: string; target_date: string; status: string; reused: boolean }>(
    `/api/jobs/${encodeURIComponent(job.code)}/trigger`,
    { target_date: target, ...(source ? { source_run_id: source.id } : {}) },
  );
  manualBusy.value = false;
  if (!result.ok) {
    if (detail.value?.code === job.code && panel.value) manualError.value = result.message;
    else notice.value = `「${job.name}」提交失败：${result.message}`;
    return;
  }
  const { id, target_date, reused } = result.data;
  const feedback = `${reused ? "已定位在途运行" : "已提交运行"} #${id} · ${target_date}`;
  if (detail.value?.code === job.code && panel.value) openRecords(job, id, target_date, undefined, feedback);
  else notice.value = feedback;
  void load();
}

function openRouteTask(): void {
  const code = typeof route.query.code === "string" ? route.query.code : null;
  const job = code ? jobs.value.find((item) => item.code === code) : null;
  if (job) {
    groupFilter.value = groupOf(job);
    const run = route.query.run;
    if (typeof run === "string" && /^\d+$/u.test(run)) openRecords(job, run);
    else openDetail(job);
  }
}

onMounted(async () => {
  await load();
  openRouteTask();
});
watch([() => route.query.code, () => route.query.run], openRouteTask);
</script>

<template>
  <div class="tasks">
    <section class="card">
      <div class="card-head">
        <h1 class="page-title">任务</h1>
        <span class="pill" :class="canWrite ? 'ok' : 'warn'">{{ canWrite ? "可写入" : "只读" }}</span>
        <span class="muted small">{{ schedulerState }}</span>
        <div class="head-actions">
          <router-link class="btn ghost" to="/task-runs">全部执行记录</router-link>
          <button v-if="canWrite" class="btn ghost" type="button" :disabled="registerBusy" @click="registerTasks">登记任务定义</button>
          <button class="btn ghost" type="button" @click="load">刷新</button>
        </div>
      </div>
      <p class="muted small">
        数据拉取、大盘、板块与两池复核都在这里；执行时机按北京时间和业务日历计算。
        <span v-if="!canWrite">当前实例{{ instance?.write_reason ?? "不可写" }}，只能查看定义与运行记录。</span>
      </p>
      <p v-if="notice" class="capability-note" role="status"><span class="pill ok">结果</span>{{ notice }}</p>
      <p v-if="error" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ error }}</p>
    </section>

    <section class="card">
      <div class="toolbar">
        <UiInput v-model="query" class="control search" type="search" placeholder="搜索任务名称或执行时机" aria-label="搜索任务" />
        <div class="segmented" role="group" aria-label="按任务类型筛选">
          <button v-for="item in [{ key: 'data', label: '数据任务' }, { key: 'agent', label: 'Agent 任务' }, { key: 'ops', label: '运维任务' }]"
                  :key="item.key" type="button" class="seg" :class="{ on: groupFilter === item.key }" :aria-pressed="groupFilter === item.key"
                  @click="groupFilter = item.key as Job['group']">{{ item.label }}</button>
        </div>
        <span class="muted small">{{ visible.length }} / {{ groupJobs.length }} 项</span>
      </div>

      <p v-if="loading && !jobs.length" class="muted">正在读取任务…</p>
      <p v-else-if="error && !jobs.length" class="muted">未能读取任务列表。 <button class="btn small" @click="load">重试读取</button></p>
      <p v-else-if="!jobs.length" class="muted">暂无任务定义。</p>
      <p v-else-if="!groupJobs.length" class="muted">此分类暂无任务。</p>
      <p v-else-if="!visible.length" class="muted">没有匹配的任务。 <button class="btn small" @click="query = ''">清除筛选</button></p>
      <div v-else class="table-scroll" role="region" aria-label="任务列表" tabindex="0"><table class="roster">
        <thead><tr><th>任务</th><th>执行时机</th><th>下次计划</th><th>最近运行</th><th>状态</th></tr></thead>
        <tbody>
          <tr v-for="job in visible" :key="job.code" :data-job-row="job.code" @click="openDetail(job, $event)">
            <td>
              <button class="link task-name" type="button" aria-haspopup="dialog" :aria-expanded="panel === 'detail' && detail?.code === job.code" @click.stop="openDetail(job, $event)">{{ job.name }}</button>
              <div class="muted small">{{ job.category === "data" ? GROUP_LABEL[job.group] : CATEGORY_LABEL[job.category] }}</div>
            </td>
            <td>{{ job.schedule_text ?? job.cron }}</td>
            <td>
              {{ job.enabled ? clock(job.next_run) : "未启用" }}
              <div v-if="job.enabled && job.plan_is_estimate" class="muted small">预计：上游未就绪</div>
              <div v-else-if="job.deadline" class="muted small">硬截止 {{ job.deadline }}</div>
              <div v-else-if="job.expected_by" class="muted small">期望 {{ job.expected_by }} 前完成</div>
            </td>
            <td class="record-cell">
              <div class="record-status">
                <span v-if="job.latest_run" class="pill" :class="statusTone(job.latest_run.status)">{{ statusText(job.latest_run.status) }}</span>
                <span v-else class="pill">暂无记录</span>
                <button class="link record-link" type="button" aria-haspopup="dialog" :aria-label="`${job.name}执行记录`" :aria-expanded="panel === 'runs' && detail?.code === job.code" @click.stop="openRecords(job, '', '', $event)">执行记录</button>
              </div>
              <div v-if="job.latest_run" class="muted small num">{{ job.latest_run.target_date ?? "—" }} · {{ clock(job.latest_run.started_at ?? job.latest_run.scheduled_for) }}</div>
            </td>
            <td>
              <span class="pill" :class="job.enabled ? 'ok' : 'warn'">{{ job.enabled ? "启用" : "停用" }}</span>
              <div v-if="!job.registered" class="muted small">定义未登记</div>
              <div v-else class="muted small">{{ executorText(job) }}</div>
              <div v-if="(job.requires ?? []).length" class="muted small">需要能力：{{ (job.requires ?? []).join("、") }}</div>
            </td>
          </tr>
        </tbody>
      </table></div>


    </section>

    <DialogRoot :open="panel === 'detail'" @update:open="(value: boolean) => { if (!value) onPanelClose('detail'); }">
      <DialogPortal>
        <DialogOverlay class="drawer-overlay" />
        <DialogContent class="drawer" @open-auto-focus="focusDrawerTitle" @close-auto-focus="restoreFocus">
          <header class="drawer-head">
            <div>
              <DialogTitle class="drawer-title" tabindex="-1">任务详情</DialogTitle>
              <DialogDescription class="drawer-subtitle">{{ detail?.name }}</DialogDescription>
            </div>
            <DialogClose as-child><button type="button" class="btn ghost" aria-label="关闭任务详情">关闭</button></DialogClose>
          </header>

          <div class="drawer-body">
            <section class="drawer-section">
              <div class="section-head">
                <h3>排程</h3>
                <span class="pill" :class="detail?.enabled ? 'ok' : 'warn'">{{ detail?.enabled ? "启用" : "停用" }}</span>
                <span v-if="detail" class="muted small">{{ detail.registered ? executorText(detail) : '定义未登记' }}</span>
              </div>
              <div class="kv"><span>执行时机</span><strong>{{ detail?.schedule_text ?? detail?.cron }}</strong></div>
              <div class="kv"><span>任务编码</span><code>{{ detail?.code }}</code></div>
              <div class="kv"><span>日历</span><span>{{ detail?.trading_day_only ? "仅开市日执行" : "休市日也可执行" }}</span></div>
              <div v-if="detail?.deadline" class="kv"><span>硬截止</span><span class="num">{{ detail.deadline }}</span></div>
              <div v-if="detail?.expected_by" class="kv"><span>期望完成</span><span class="num">{{ detail.expected_by }}</span></div>
              <div class="kv"><span>近期计划</span>
                <ul class="list num">
                  <li v-for="item in detail?.upcoming ?? []" :key="item">{{ clock(item) }}</li>
                  <li v-if="!detail?.upcoming.length" class="muted">{{ detail?.enabled ? '暂无计划时点' : '任务未启用' }}</li>
                </ul>
              </div>
              <div class="kv"><span>用途</span><span>{{ detail?.purpose }}</span></div>
              <div class="drawer-actions">
                <button v-if="canConfigure && detail?.registered" class="btn" type="button" @click="openConfig(detail)">配置排程</button>
                <button v-if="detail" class="btn" type="button" @click="openRecords(detail)">执行记录</button>
              </div>
            </section>

            <section class="drawer-section">
              <h3>依赖</h3>
              <div class="dep-block">
                <div v-if="(detail?.depends_on ?? []).length === 0" class="muted">无上游依赖</div>
                <div v-for="dep in (detail?.depends_on ?? [])" :key="dep.code" class="dep-row">
                  <span class="pill" :class="dep.ready ? 'ok' : (dep.blocking ? 'bad' : 'warn')">
                    {{ dep.ready ? "就绪" : (dep.blocking ? "待就绪" : "缺项") }}
                  </span>
                  <div><strong>{{ jobs.find(job => job.code === dep.code)?.name ?? dep.code }}</strong>
                    <div class="muted small">{{ DEP_MODE_LABEL[dep.mode] }} · {{ dep.reason }}</div></div>
                </div>
              </div>
              <p v-if="detail?.congestion_note" class="muted small">{{ detail.congestion_note }}</p>
            </section>

            <section class="drawer-section">
              <h3>任务提示词</h3>
              <p v-if="promptLoading" role="status">正在读取提示词…</p>
              <p v-else-if="promptError" role="alert">{{ promptError }} <button type="button" class="btn small" @click="loadPrompt">重试读取</button></p>
              <template v-else-if="prompt">
                <p v-if="detail?.group === 'agent'" class="muted small">当前配置 · 新发起任务按执行身份采用对应流程</p>
                <details v-if="prompt.instruction" open>
                  <summary>取证与交付要求</summary>
                  <pre class="prompt-view">{{ prompt.instruction }}</pre>
                </details>
                <details v-if="prompt.base">
                  <summary>任务默认流程 · 修订 {{ prompt.base.revision_no }}</summary>
                  <pre class="prompt-view">{{ prompt.base.content }}</pre>
                </details>
                <p v-else-if="!prompt.instruction" class="muted">此任务没有配置任务级提示词。</p>
                <p v-if="prompt.owner_rule" class="muted small">{{ prompt.owner_rule }}</p>
                <details v-for="agent in prompt.agents" :key="agent.id" class="prompt-agent">
                  <summary>{{ agent.name }} · {{ agent.workflow?.source === 'agent' ? '专属流程' : '继承任务' }}<template v-if="agent.workflow"> · 修订 {{ agent.workflow.revision_no }}（编号 {{ agent.workflow.revision_id }}）</template></summary>
                  <p class="muted small">身份版本 {{ agent.version_no ?? '未配置' }} · 授权能力 {{ agent.tools.join('、') || '暂无' }}</p>
                  <pre v-if="agent.workflow" class="prompt-view">{{ agent.workflow.content }}</pre>
                  <p v-else class="muted">暂无流程正文</p>
                  <details v-if="agent.role_prompt"><summary>身份提示词</summary><pre class="prompt-view">{{ agent.role_prompt }}</pre></details>
                </details>
              </template>
              <p v-else class="muted">此任务没有配置任务级提示词。</p>
            </section>

            <form class="drawer-section" @submit.prevent="submitManual()">
              <h3>手动执行</h3>
              <div v-if="canRun" class="drawer-actions">
                <span class="muted small">目标日</span>
                <UiDatePicker v-if="detail?.historical_run" v-model="manualDay" :max="currentDay" aria-label="手动执行目标日" />
                <span v-else class="num">{{ currentDay }}</span>
                <button type="submit" class="btn primary" :disabled="manualBusy || !manualDay">{{ manualBusy ? '提交中…' : '提交执行' }}</button>
              </div>
              <p v-else class="muted">{{ detail?.registered ? '当前执行能力不可用。' : '登记任务后可手动执行。' }}</p>
              <p v-if="manualError" class="capability-note" role="alert"><span class="pill bad">提交失败</span>{{ manualError }}</p>
            </form>
          </div>
        </DialogContent>
      </DialogPortal>
    </DialogRoot>

    <DialogRoot :open="panel === 'runs'" @update:open="(value: boolean) => { if (!value) onPanelClose('runs'); }">
      <DialogPortal>
        <DialogOverlay class="drawer-overlay" />
        <DialogContent class="drawer records-drawer" @open-auto-focus="focusDrawerTitle" @close-auto-focus="restoreFocus">
          <header class="drawer-head">
            <div>
              <DialogTitle class="drawer-title" tabindex="-1">执行记录</DialogTitle>
              <DialogDescription class="drawer-subtitle">{{ detail?.name }}</DialogDescription>
            </div>
            <DialogClose as-child><button type="button" class="btn ghost" aria-label="关闭执行记录">关闭</button></DialogClose>
          </header>
          <div class="drawer-body">
            <section class="drawer-section records-list">
              <div class="drawer-actions">
                <UiDatePicker :model-value="runDate" :max="currentDay" aria-label="按目标日筛选执行记录" @update:model-value="filterRuns" />
                <button v-if="runDate" type="button" class="btn" @click="filterRuns('')">近期记录</button>
                <button type="button" class="btn" @click="refreshRecords">刷新记录</button>
              </div>
              <p v-if="manualNotice" class="capability-note" role="status"><span class="pill ok">已受理</span>{{ manualNotice }}</p>
              <p v-if="runsLoading" role="status">正在读取运行记录…</p>
              <p v-else-if="runsError" role="alert">{{ runsError }} <button class="btn small" type="button" @click="loadRuns">重试读取</button></p>
              <p v-else-if="runs.length === 0" class="muted">{{ runDate ? `${runDate} 没有运行记录。` : '暂无运行记录。' }}</p>
              <ol v-else class="run-list" aria-label="按时间倒序的运行记录">
                <li v-for="run in runs" :key="run.id">
                  <button type="button" class="run-row" :aria-pressed="selectedRun === run.id" @click="openRun(run.id)">
                    <time class="num" :datetime="run.started_at ?? run.scheduled_for ?? run.created_at">{{ clock(run.started_at ?? run.scheduled_for ?? run.created_at) }}</time>
                    <span class="pill" :class="statusTone(run.status)">{{ statusText(run.status) }}</span>
                    <span class="run-meta small"><span class="num">#{{ run.id }}</span> · 目标 <span class="num">{{ run.target_date ?? '—' }}</span> · {{ triggerLabel(run) }}</span>
                  </button>
                </li>
              </ol>
            </section>

            <p v-if="runLoading" class="drawer-section" role="status">正在读取运行 #{{ selectedRun }}…</p>
            <p v-else-if="runError" class="drawer-section" role="alert">{{ runError }} <button type="button" class="btn small" @click="openRun(selectedRun)">重试读取</button></p>
            <section v-else-if="runDetail" class="drawer-section run-detail">
              <div class="section-head">
                <h3>运行 <span class="num">#{{ runDetail.id }}</span></h3>
                <span class="pill" :class="statusTone(runDetail.status)">{{ statusText(runDetail.status) }}</span>
                <span class="muted small">{{ triggerLabel(runDetail) }}</span>
              </div>
              <dl class="run-times num">
                <div><dt>目标日</dt><dd>{{ runDetail.target_date ?? '—' }}</dd></div>
                <div v-if="runDetail.scheduled_for"><dt>原计划</dt><dd>{{ clock(runDetail.scheduled_for) }}</dd></div>
                <div><dt>开始</dt><dd>{{ clock(runDetail.started_at) }}</dd></div>
                <div><dt>结束</dt><dd>{{ clock(runDetail.finished_at) }}</dd></div>
                <div><dt>尝试次数</dt><dd>{{ runDetail.attempt_count }}</dd></div>
                <div v-if="runDetail.next_retry_at"><dt>下次尝试</dt><dd>{{ clock(runDetail.next_retry_at) }}</dd></div>
              </dl>
              <details v-if="runGaps.length">
                <summary>数据缺项 · {{ runGaps.length }} 项</summary>
                <ul class="list gap-list"><li v-for="(gap, index) in runGaps" :key="index">{{ typeof gap === 'string' ? gap : JSON.stringify(gap) }}</li></ul>
              </details>
              <RunTimeline v-if="detail?.job_type === 'analysis' && runDetail.started_at" :key="runDetail.id" :run-id="runDetail.id" :agent-names="agentNames" />
              <details><summary>运行日志</summary><pre class="log-view">{{ runDetail.log || '本次运行没有日志。' }}</pre></details>
              <div v-if="runDetail.can_backfill && canRun" class="drawer-actions">
                <template v-if="pendingBackfill">
                  <span class="small">补跑原运行 <span class="num">#{{ pendingBackfill.id }}</span>，目标日 <span class="num">{{ pendingDay }}</span>。</span>
                  <button type="button" class="btn primary" :disabled="manualBusy" @click="submitManual(pendingBackfill)">{{ manualBusy ? '提交中…' : '确认补跑' }}</button>
                  <button type="button" class="btn ghost" :disabled="manualBusy" @click="pendingBackfill = null; manualError = ''">取消</button>
                </template>
                <button v-else type="button" class="btn" :disabled="manualBusy" @click="pendingBackfill = runDetail; manualError = ''">
                  {{ detail?.historical_run || runDetail.target_date === currentDay ? '补跑本次目标日' : '按今天补跑' }}
                </button>
              </div>
              <p v-if="manualError" class="capability-note" role="alert"><span class="pill bad">提交失败</span>{{ manualError }}</p>
            </section>
          </div>
        </DialogContent>
      </DialogPortal>
    </DialogRoot>

    <!-- 配置抽屉：只改执行时点、是否仅开市日、启停 -->
    <DialogRoot :open="panel === 'config'" @update:open="(value: boolean) => { if (!value) onPanelClose('config'); }">
      <DialogPortal>
        <DialogOverlay class="drawer-overlay" />
        <DialogContent class="drawer config-drawer" @open-auto-focus="focusDrawerTitle" @close-auto-focus="restoreFocus">
          <header class="drawer-head">
            <div><DialogTitle class="drawer-title" tabindex="-1">配置排程</DialogTitle><DialogDescription class="drawer-subtitle">{{ detail?.name }}</DialogDescription></div>
            <DialogClose as-child><button type="button" class="btn ghost" aria-label="关闭配置排程">关闭</button></DialogClose>
          </header>
          <div class="drawer-body">
            <div class="field"><span>执行时间（北京时间）</span>
              <div class="time-row">
                <UiSelect v-model="config.freqMode" class="control day-select" aria-label="执行日"
              :options="[{ value: 'daily', label: '每天' }, { value: 'weekdays', label: '工作日' }, { value: 'weekly', label: '每周指定日' }, { value: 'custom', label: '自定义（高级）' }]" />
                <UiSelect v-if="config.freqMode === 'weekly'" v-model="config.weekday" class="control day-select" aria-label="星期"
              :options="WEEKDAYS" />
                <UiTimePicker v-model="config.time"  aria-label="执行时刻" />
              </div>
            </div>
            <p class="muted small">保存后的含义：{{ detail?.schedule_text ?? detail?.cron }}（以保存后为准）</p>
            <label class="check-line">
              <UiCheckbox v-model="advancedCron" />
              高级：直接编辑 cron
            </label>
            <UiInput v-if="advancedCron" v-model="config.cron" class="control" placeholder="15 17 * * 1-5" />
            <div v-if="advancedCron" class="cron-presets">
              <button v-for="preset in CRON_PRESETS" :key="preset.cron" class="btn ghost small" type="button"
                      @click="config.cron = preset.cron">{{ preset.label }}</button>
            </div>
            <div v-if="detail?.group === 'agent'" class="field">
              <span>执行 Agent</span>
              <div v-if="detail?.category === 'market'" class="agent-fixed">
                <span class="pill ok">固定系统主 Agent</span>
                <span>{{ agents.find(a => a.id === agentBinding?.main_agent_id)?.name ?? "尚未指定主 Agent" }}</span>
                <span class="muted small">大盘只允许系统主 Agent（身份在 Agent 管理里设定）</span>
              </div>
              <div v-else-if="agentBinding?.owner_resolved" class="agent-fixed">
                <span class="pill warn">按来源/标的归属解析</span>
                <span>{{ agentBinding.owner_rule }}</span>
                <router-link class="btn ghost small" :to="agentBinding.manage_path ?? '/'">去管理</router-link>
              </div>
              <div v-else class="agent-picker">
                <label v-for="agent in agents.filter(a => a.status === 'enabled')" :key="agent.id" class="check-line">
                  <UiCheckbox :model-value="agentBinding?.agent_ids.includes(agent.id)"
                         @update:model-value="toggleAgent(agent.id)" />
                  {{ agent.name }}
                  <span class="muted small">{{ agent.current?.model_key ?? "未绑模型" }} · v{{ agent.current?.version_no ?? "—" }}</span>
                </label>
                <p v-if="agents.filter(a => a.status === 'enabled').length === 0" class="muted small">没有已启用的 Agent。</p>
                <p class="muted small">可多选：每个 Agent 独立出结论与入池结果，保存只影响之后的运行。</p>
              </div>
              <p v-for="warning in agentBinding?.warnings ?? []" :key="warning" class="capability-note">
                <span class="pill warn">待补授</span>{{ warning }}
              </p>
              <p v-if="agentError" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ agentError }}</p>
              <button v-if="detail?.category !== 'market' && !agentBinding?.owner_resolved" class="btn ghost small"
                      type="button" :disabled="agentBusy" @click="saveAgents">保存绑定</button>
            </div>

            <label class="check-line" :class="{ locked: detail?.trading_day_only }">
              <UiCheckbox v-model="config.trading_day_only" :disabled="detail?.trading_day_only" />
              只在开市日执行
              <span v-if="detail?.trading_day_only" class="muted small">（业务固定：按开市日日历跑，不能改成休市日执行）</span>
            </label>
            <label class="check-line">
              <UiCheckbox v-model="config.enabled" />
              启用（启用后由调度器在时点领取；实例调度关闭时不会真的跑）
            </label>
            <p v-if="configError" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ configError }}</p>
            <div class="drawer-actions">
              <button class="btn primary" type="button" :disabled="configBusy || !canConfigure" @click="saveConfig">保存</button>
              <button class="btn ghost" type="button" @click="onPanelClose('config')">取消</button>
            </div>
          </div>
        </DialogContent>
      </DialogPortal>
    </DialogRoot>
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
.seg { border:0;background:transparent;padding:6px 12px;font:inherit;font-size:13px;cursor:pointer;color:var(--hs-text-secondary) }
.seg.on { background:var(--hs-bg-inset);color:var(--hs-text-primary) }
.roster { width:100%;border-collapse:collapse }
.roster th,.roster td { text-align:left;padding:10px 8px;border-bottom:1px solid var(--hs-border-subtle);font-size:13px;vertical-align:top }
.roster tbody tr { cursor:pointer }
.roster tbody tr:hover td,.roster tbody tr:focus-within td { background:var(--hs-bg-surface-hover) }
.link { border:0;background:none;padding:0;font:inherit;color:var(--hs-accent-text);cursor:pointer;text-align:left }
.task-name { font-weight:600 }
.record-status { display:flex;align-items:center;gap:8px;white-space:nowrap }
.record-link { flex:none;font-size:12px;min-height:34px }
.link:hover { text-decoration:underline }
.drawer-overlay { position:fixed;inset:0;background:color-mix(in srgb, var(--hs-text-muted) 40%, transparent);z-index:40 }
.drawer { position:fixed;inset:0 0 0 auto;width:min(600px, 100vw);background:var(--hs-bg-surface);color:var(--hs-text-primary);z-index:41;display:flex;flex-direction:column;box-shadow:var(--hs-shadow);border-inline-start:1px solid var(--hs-border-strong);outline:none }
.records-drawer { width:min(720px, 100vw) }
.config-drawer { width:min(560px, 100vw) }
.drawer-head { display:flex;align-items:flex-start;justify-content:space-between;gap:12px;padding:16px 20px;border-bottom:1px solid var(--hs-border-subtle) }
.drawer-title { margin:0;font-size:16px;font-weight:700 }
.drawer-subtitle { margin:3px 0 0;color:var(--hs-text-secondary);font-size:13px }
.drawer-body { display:flex;flex-direction:column;gap:12px;padding:16px 20px;overflow-y:auto;min-height:0 }
.drawer-section { display:grid;gap:8px;border:1px solid var(--hs-border-subtle);background:var(--hs-bg-inset);border-radius:var(--hs-radius-panel);padding:12px;overflow-wrap:anywhere }
.drawer-section :is(h3,p) { margin:0 }
.drawer-section h3 { font-size:15px }
.drawer-section summary { cursor:pointer;color:var(--hs-accent-text) }
.section-head,.drawer-actions { display:flex;gap:8px;align-items:center;flex-wrap:wrap }
.kv { display:grid;grid-template-columns:72px minmax(0,1fr);gap:8px;font-size:13px }
.kv>span:first-child { color:var(--hs-text-secondary) }
.kv code { font-size:12px }
.agent-fixed { display:flex;gap:8px;align-items:center;flex-wrap:wrap }
.agent-picker { display:flex;flex-direction:column;gap:4px;margin:6px 0 }
.cron-presets { display:flex;gap:8px;flex-wrap:wrap }
.cron-presets .btn+.btn { margin-left:0 }
.check-line { display:flex;align-items:center;gap:8px;font-size:13px;flex-wrap:wrap }
.check-line.locked { color:var(--hs-text-secondary) }
.time-row { display:flex;gap:8px;flex-wrap:wrap }
.day-select { max-width:160px }
.dep-block,.list { list-style:none;display:grid;gap:5px;margin:0;padding:0;font-size:13px }
.dep-row { display:flex;gap:8px;align-items:baseline }
.dep-row .pill { flex:none }
.log-view { margin:8px 0 0;white-space:pre-wrap;overflow-wrap:anywhere;font-size:12px;line-height:1.6;background:var(--hs-bg-surface);border-radius:var(--hs-radius-inset);padding:10px;max-height:300px;overflow:auto }
.prompt-view { margin:8px 0 0;white-space:pre-wrap;overflow-wrap:anywhere;font-family:inherit;font-size:13px;line-height:1.7;background:var(--hs-bg-surface);border-radius:var(--hs-radius-inset);padding:12px;max-height:440px;overflow:auto }
.prompt-agent { padding:8px 0;border-top:1px solid var(--hs-border-subtle) }
.prompt-agent p { margin:8px 0 }
.capability-note { font-size:12px;display:flex;gap:6px;align-items:center;flex-wrap:wrap }
.run-list { list-style:none;display:grid;gap:4px;margin:0;padding:0;max-height:min(32vh, 270px);overflow-y:auto }
.run-row { width:100%;display:grid;grid-template-columns:minmax(0,1fr) auto;gap:2px 8px;align-items:center;text-align:left;padding:8px 10px;border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-inset);background:var(--hs-bg-surface);color:var(--hs-text-primary);font:inherit;font-size:13px;cursor:pointer }
.run-row:hover,.run-row[aria-pressed='true'] { border-color:var(--hs-accent);background:var(--hs-bg-surface-hover) }
.run-meta { grid-column:1 / -1;color:var(--hs-text-secondary) }
.run-times { display:flex;gap:8px 18px;flex-wrap:wrap;margin:0 }
.run-times div { min-width:95px }
.run-times dt { font-size:12px;color:var(--hs-text-muted) }
.run-times dd { margin:0;font-size:13px }
.gap-list { margin-top:8px;max-height:180px;overflow:auto }
@media (max-width:767px) {
  .drawer { width:100vw;border-inline-start:0 }
  .drawer-head,.drawer-body { padding:12px 14px }
  .drawer :is(.btn,.ui-trigger,.run-row),.roster .link,.seg { min-height:44px }
  .search { max-width:none }
  .roster :is(th,td):is(:nth-child(3),:nth-child(5)) { display:none }
  .roster th,.roster td { padding:7px 5px }
}
</style>
