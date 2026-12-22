<script setup lang="ts">
// 任务详情抽屉：排程 / 依赖 / 任务提示词（取证与交付要求、默认流程、授权工具、Agent 绑定）/ 手动执行。
// 定时任务页与实时任务页共用同一实现；实时任务没有 cron，排程区只说明触发方式。
// 抽屉的遮罩、焦点、Esc、滚动锁与固定抬头由 SideDrawer（DESIGN.md §4.8）负责。
import { computed, ref } from "vue";
import { apiClient } from "../api/client";
import { clockText, executorText, triggerText, VALUE_RESEARCH, type TaskJobRef } from "../utils/task-status";
import UiDatePicker from "../components/forms/UiDatePicker.vue";

export interface TaskDependency {
  code: string;
  mode: string;
  ready: boolean;
  blocking: boolean;
  reason: string;
}

export interface TaskJob extends TaskJobRef {
  code: string;
  name: string;
  category: string;
  job_type: string;
  schedule_text: string | null;
  cron: string;
  trading_day_only: boolean;
  enabled: boolean;
  registered: boolean;
  executor?: string;
  executor_state?: string;
  historical_run: boolean;
  run_capability: string;
  deadline: string | null;
  expected_by: string | null;
  congestion_note: string | null;
  plan_is_estimate?: boolean;
  purpose: string;
  next_run: string | null;
  upcoming: string[];
  depends_on: TaskDependency[];
  requires?: string[];
  updated_at?: string | null;
  latest_run: TaskRunBrief | null;
}

export interface TaskRunBrief {
  id: string;
  target_date: string | null;
  status: string;
  attempt_count: number;
  scheduled_for: string | null;
  started_at: string | null;
  finished_at: string | null;
  created_at?: string;
  trigger_kind?: string;
  backfill_of?: string | null;
}

interface PromptRevision { revision_id: string; revision_no: number; content: string }
export interface TaskPrompt {
  base: PromptRevision | null;
  instruction: string;
  owner_rule: string | null;
  agents: Array<{ id: string; name: string; status: string; version_no: number | null; role_prompt: string | null;
    workflow: (PromptRevision & { source: "agent" | "inherit" }) | null; tools: string[] }>;
}

const props = withDefaults(defineProps<{
  job: TaskJob;
  today: string;
  canWrite: boolean;
  writeCapabilities: string[];
  jobNames: Record<string, string>;
  realtime?: boolean;
}>(), { realtime: false });
const emit = defineEmits<{ close: []; records: [job: TaskJob]; submitted: [message: string] }>();

const DEP_MODE_LABEL: Record<string, string> = {
  same_day: "当日", latest: "有效期内", previous_official: "上一正式产物", same_target_optional: "同日可选", market_facts: "库内行情",
};

const prompt = ref<TaskPrompt | null>(null);
const promptLoading = ref(false);
const promptError = ref("");
const manualDay = ref(props.today);
const manualBusy = ref(false);
const manualError = ref("");
let promptRequest = 0;

const canRun = computed(() => props.canWrite && props.job.registered && props.job.executor === "ready"
  && props.writeCapabilities.includes(props.job.run_capability));

async function loadPrompt(): Promise<void> {
  if (!props.job.registered) return;
  const seq = ++promptRequest;
  promptLoading.value = true;
  promptError.value = "";
  const result = await apiClient.get<TaskPrompt | null>(`/api/jobs/${encodeURIComponent(props.job.code)}/prompt?detail=1`);
  if (seq !== promptRequest) return;
  promptLoading.value = false;
  if (result.ok) prompt.value = result.data;
  else promptError.value = result.message;
}
void loadPrompt();

/** 实时任务的目标日固定为今天；历史补跑型任务可选目标日（不晚于今天）。 */
async function submitManual(): Promise<void> {
  if (!canRun.value || manualBusy.value) return;
  const target = props.job.historical_run && !props.realtime ? manualDay.value : props.today;
  if (!target) return;
  manualBusy.value = true;
  manualError.value = "";
  const result = await apiClient.post<{ id: string; target_date: string; status: string; reused: boolean }>(
    `/api/jobs/${encodeURIComponent(props.job.code)}/trigger`,
    { target_date: target },
  );
  manualBusy.value = false;
  if (!result.ok) { manualError.value = result.message; return; }
  const { id, target_date, reused } = result.data;
  emit("submitted", `${reused ? "已定位在途运行" : "已提交运行"} #${id} · ${target_date}`);
}
</script>

<template>
  <div class="drawer-body">
    <section class="drawer-section">
      <div class="section-head">
        <h3>排程</h3>
        <span class="pill" :class="job.enabled ? 'ok' : 'warn'">{{ realtime ? "手动触发" : job.enabled ? "启用" : "停用" }}</span>
        <span v-if="!realtime" class="muted small">{{ job.registered ? executorText(job) : "定义未登记" }}</span>
      </div>
      <div class="kv"><span>执行时机</span><strong>{{ realtime ? "盘中手动触发（无定时排程）" : job.schedule_text ?? job.cron }}</strong></div>
      <div class="kv"><span>任务编码</span><code>{{ job.code }}</code></div>
      <template v-if="!realtime">
        <div class="kv"><span>日历</span><span>{{ job.trading_day_only ? "仅开市日执行" : "休市日也可执行" }}</span></div>
        <div v-if="job.deadline" class="kv"><span>硬截止</span><span class="num">{{ job.deadline }}</span></div>
        <div v-if="job.expected_by" class="kv"><span>期望完成</span><span class="num">{{ job.expected_by }}</span></div>
        <div class="kv"><span>近期计划</span>
          <ul class="list num">
            <li v-for="item in job.upcoming" :key="item">{{ clockText(item) }}</li>
            <li v-if="!job.upcoming.length" class="muted">{{ job.enabled ? "暂无计划时点" : "任务未启用" }}</li>
          </ul>
        </div>
      </template>
      <div class="kv"><span>用途</span><span>{{ job.purpose }}</span></div>
      <div class="kv"><span>最近运行</span>
        <span v-if="job.latest_run" class="num">
          #{{ job.latest_run.id }} · {{ job.latest_run.target_date ?? "—" }} · {{ triggerText(job.latest_run) }} ·
          {{ clockText(job.latest_run.started_at ?? job.latest_run.scheduled_for) }}
        </span>
        <span v-else class="muted">暂无记录</span>
      </div>
      <div class="drawer-actions">
        <button class="btn" type="button" @click="emit('records', job)">执行记录</button>
      </div>
    </section>

    <section class="drawer-section">
      <h3>依赖</h3>
      <div class="dep-block">
        <div v-if="job.depends_on.length === 0" class="muted">无上游依赖</div>
        <div v-for="dep in job.depends_on" :key="dep.code" class="dep-row">
          <span class="pill" :class="dep.ready ? 'ok' : dep.blocking ? 'bad' : 'warn'">
            {{ dep.ready ? "就绪" : dep.blocking ? "待就绪" : "缺项" }}
          </span>
          <div><strong>{{ jobNames[dep.code] ?? dep.code }}</strong>
            <div class="muted small">{{ DEP_MODE_LABEL[dep.mode] ?? dep.mode }} · {{ dep.reason }}</div></div>
        </div>
      </div>
      <p v-if="job.congestion_note" class="muted small">{{ job.congestion_note }}</p>
      <p v-if="(job.requires ?? []).length" class="muted small">需要能力：{{ (job.requires ?? []).join("、") }}</p>
    </section>

    <section class="drawer-section">
      <h3>任务提示词</h3>
      <p class="muted small">当前配置 · 新发起任务按执行身份采用对应流程</p>
      <p v-if="promptLoading" role="status">正在读取提示词…</p>
      <p v-else-if="promptError" role="alert">{{ promptError }} <button type="button" class="btn small" @click="loadPrompt">重试读取</button></p>
      <template v-else-if="prompt">
        <details v-if="prompt.instruction" open>
          <summary>取证与交付要求</summary>
          <pre class="prompt-view">{{ prompt.instruction }}</pre>
        </details>
        <details v-if="prompt.base">
          <summary>任务默认流程 · 修订 {{ prompt.base.revision_no }}</summary>
          <pre class="prompt-view">{{ prompt.base.content }}</pre>
        </details>
        <p v-if="!prompt.instruction && !prompt.base" class="muted">此任务没有配置任务级提示词。</p>
        <p v-if="prompt.owner_rule" class="muted small">{{ prompt.owner_rule }}</p>
        <details v-for="agent in prompt.agents" :key="agent.id" class="prompt-agent">
          <summary>{{ agent.name }} · {{ agent.workflow?.source === "agent" ? "专属流程" : "继承任务" }}<template v-if="agent.workflow"> · 修订 {{ agent.workflow.revision_no }}（编号 {{ agent.workflow.revision_id }}）</template></summary>
          <p class="muted small">身份版本 {{ agent.version_no ?? "未配置" }} · 授权能力 {{ agent.tools.join("、") || "暂无" }}</p>
          <pre v-if="agent.workflow" class="prompt-view">{{ agent.workflow.content }}</pre>
          <p v-else class="muted">暂无流程正文</p>
          <details v-if="agent.role_prompt"><summary>身份提示词</summary><pre class="prompt-view">{{ agent.role_prompt }}</pre></details>
        </details>
        <p v-if="!prompt.agents.length" class="muted small">尚未绑定执行 Agent。</p>
      </template>
      <p v-else class="muted">此任务没有配置任务级提示词。</p>
    </section>

    <section v-if="job.code === VALUE_RESEARCH" class="drawer-section">
      <h3>手动试跑</h3>
      <p class="muted small">定时执行生成正式研究。手动试跑只读，不替代正式记录，不入关注池。</p>
      <div><RouterLink class="btn small" to="/value">前往价值研究</RouterLink></div>
    </section>
    <form v-else class="drawer-section" @submit.prevent="submitManual">
      <h3>手动执行</h3>
      <div v-if="canRun" class="drawer-actions">
        <span class="muted small">目标日</span>
        <UiDatePicker v-if="job.historical_run && !realtime" v-model="manualDay" :max="today" aria-label="手动执行目标日" />
        <span v-else class="num">{{ today }}</span>
        <button type="submit" class="btn primary" :disabled="manualBusy || !manualDay">{{ manualBusy ? "提交中…" : "提交执行" }}</button>
      </div>
      <p v-else class="muted">{{ job.registered ? "当前执行能力不可用。" : "登记任务后可手动执行。" }}</p>
      <p v-if="manualError" class="capability-note" role="alert"><span class="pill bad">提交失败</span>{{ manualError }}</p>
    </form>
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
.kv { display:grid;grid-template-columns:72px minmax(0,1fr);gap:8px;font-size:13px }
.kv>span:first-child { color:var(--hs-text-secondary) }
.kv code,.list.num { font-size:12px;font-variant-numeric:tabular-nums }
.dep-block,.list { list-style:none;display:grid;gap:5px;margin:0;padding:0;font-size:13px }
.dep-row { display:flex;gap:8px;align-items:baseline }
.dep-row .pill { flex:none }
.prompt-view { margin:8px 0 0;white-space:pre-wrap;overflow-wrap:anywhere;font-family:inherit;font-size:13px;line-height:1.7;background:var(--hs-bg-surface);border-radius:var(--hs-radius-inset);padding:12px;max-height:440px;overflow:auto }
.prompt-agent { padding:8px 0;border-top:1px solid var(--hs-border-subtle) }
.prompt-agent p { margin:8px 0 }
.capability-note { font-size:12px;display:flex;gap:6px;align-items:center;flex-wrap:wrap }
@media (max-width:767px) { .kv { grid-template-columns:64px minmax(0,1fr) } }
</style>
