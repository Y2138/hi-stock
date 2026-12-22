<script setup lang="ts">
// 经验管理（/experiences）：原「全局记忆」升级为一级菜单工作台，三视图切换。
// 1 生效经验库：按状态 / 关键词筛选，点行开右侧抽屉看完整规则、归因依据与停用/恢复。
// 2 待审核提案：Agent 产出的新增 / 合并 / 冲突 / 验证提案，人工拍板后写回经验库。
// 3 投喂盘面观点：填写观点原文后触发「经验提炼 Agent」，返回运行号并直达执行记录。
// 颜色只走 --hs-* 语义令牌（DESIGN.md §2）；加载用 .hs-skeleton，数字一律 .num。
import { computed, onMounted, onUnmounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";
import {
  DOMAIN_OPTIONS,
  RESOLUTION_OPTIONS,
  STATUS_LABEL,
  STATUS_OPTIONS,
  actionLabel,
  actionTone,
  approveProposal,
  distillExperience,
  domainLabel,
  experienceDomain,
  listExperiences,
  listProposals,
  normalizeExperienceDomain,
  rejectProposal,
  setExperienceStatus,
  type Experience,
  type ExperienceDomain,
  type ExperienceProposal,
  type ProposalResolution,
} from "../api/experiences";
import { experienceSourceText } from "../utils/experience-source";
import SideDrawer from "../components/SideDrawer.vue";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import UiInput from "../components/forms/UiInput.vue";
import UiRadioGroup from "../components/forms/UiRadioGroup.vue";
import UiSelect from "../components/forms/UiSelect.vue";
import UiConfirmAction from "../components/forms/UiConfirmAction.vue";
import { namedText } from "../utils/instrument-names";
import { openTaskRunDrawer } from "../utils/task-run-drawer";
import { isLive, runStatusText, runStatusTone } from "../utils/task-status";

type ViewKey = "library" | "proposals" | "feed";

const VIEWS: { key: ViewKey; label: string }[] = [
  { key: "library", label: "生效经验库" },
  { key: "proposals", label: "待审核提案" },
  { key: "feed", label: "投喂盘面观点" },
];

const route = useRoute();
const router = useRouter();

const view = ref<ViewKey>(normalizeView(route.query.view));
const instance = ref<InstanceInfo | null>(null);
const canWrite = computed(() => instance.value?.can_write === true);

/* ---------- 生效经验库 ---------- */
const experiences = ref<Experience[]>([]);
const domainCounts = ref<Record<ExperienceDomain, number>>({ market_sector: 0, stock: 0 });
const domainFilter = ref<"" | ExperienceDomain>("");
const listLoading = ref(true);
const listError = ref<string | null>(null);
const filtered = ref(false);
const status = ref("active");
const keyword = ref("");
const detail = ref<Experience | null>(null);
const detailBusy = ref(false);
const detailError = ref<string | null>(null);
let listRequest = 0;

const totalDomainCount = computed(() => domainCounts.value.market_sector + domainCounts.value.stock);
const domainTabs = computed(() => [
  { key: "" as const, label: "全部", count: totalDomainCount.value },
  { key: "market_sector" as const, label: "大盘/板块", count: domainCounts.value.market_sector },
  { key: "stock" as const, label: "个股", count: domainCounts.value.stock },
]);
const statusOptions = [{ value: "", label: "全部状态" }, ...STATUS_OPTIONS];

function normalizeView(value: unknown): ViewKey {
  return value === "proposals" || value === "feed" || value === "library" ? value : "library";
}

function when(value: string | null | undefined): string {
  if (!value) return "—";
  const at = new Date(value);
  if (!Number.isFinite(at.getTime())) return value;
  return new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hour12: false,
  }).format(at);
}

function statusTone(item: Experience): "ok" | "warn" | "bad" | "" {
  if (item.status === "deprecated") return "";
  if (item.status === "active" && !item.refuted_by_ref) return "ok";
  return "warn";
}

function statusText(item: Experience): string {
  if (item.status === "active" && item.refuted_by_ref) return "已暂停引用";
  if (item.refutation_pending_ref) return "反例待核";
  return STATUS_LABEL[item.status] ?? item.status;
}

async function loadExperiences(): Promise<void> {
  const seq = ++listRequest;
  listLoading.value = true;
  filtered.value = !!(status.value || domainFilter.value || keyword.value.trim());
  const result = await listExperiences({
    status: status.value,
    domain: domainFilter.value || undefined,
    q: keyword.value.trim(),
  });
  if (seq !== listRequest) return;
  listLoading.value = false;
  if (!result.ok) {
    listError.value = `${result.message}（${result.code}）`;
    experiences.value = [];
    return;
  }
  listError.value = null;
  experiences.value = result.data.items;
  domainCounts.value = result.data.domain_counts;
}

function selectDomain(next: "" | ExperienceDomain): void {
  if (domainFilter.value === next) return;
  domainFilter.value = next;
  void loadExperiences();
}

function clearFilters(): void {
  status.value = "active";
  domainFilter.value = "";
  keyword.value = "";
  void loadExperiences();
}

function openDetail(item: Experience): void {
  detail.value = item;
  detailError.value = null;
}

async function toggleStatus(item: Experience, next: "active" | "deprecated"): Promise<void> {
  detailBusy.value = true;
  detailError.value = null;
  const result = await setExperienceStatus(item.id, next, item.updated_at);
  detailBusy.value = false;
  if (!result.ok) {
    detailError.value = `${result.message}（${result.code}）`;
    return;
  }
  detail.value = result.data;
  await loadExperiences();
}

/* ---------- 待审核提案 ---------- */
const proposals = ref<ExperienceProposal[]>([]);
const proposalsLoading = ref(true);
const proposalsError = ref<string | null>(null);
const pendingCount = ref(0);
const busyProposal = ref<number | null>(null);
const proposalErrors = ref<Record<number, string>>({});
const draft = ref<Record<number, { title: string; content: string; invalidation: string; domain: ExperienceDomain; resolution: ProposalResolution }>>({});

async function loadProposals(): Promise<void> {
  proposalsLoading.value = true;
  const result = await listProposals({ status: "pending" });
  proposalsLoading.value = false;
  if (!result.ok) {
    proposalsError.value = `${result.message}（${result.code}）`;
    proposals.value = [];
    pendingCount.value = 0;
    return;
  }
  proposalsError.value = null;
  proposals.value = result.data;
  pendingCount.value = result.data.length;
  const next: typeof draft.value = {};
  for (const item of result.data) {
    next[item.id] = draft.value[item.id] ?? {
      title: item.title,
      content: item.content,
      invalidation: item.invalidation,
      domain: normalizeExperienceDomain(item.domain),
      resolution: "keep_both",
    };
  }
  draft.value = next;
}

async function approve(item: ExperienceProposal): Promise<void> {
  const edit = draft.value[item.id];
  if (!edit) return;
  const content = edit.content.trim();
  const derivedTitle = (content.split(/[\n。；;]/u)[0] ?? content).trim().slice(0, 48) || edit.title.trim() || item.title;
  busyProposal.value = item.id;
  proposalErrors.value = { ...proposalErrors.value, [item.id]: "" };
  const result = await approveProposal(item.id, {
    title: derivedTitle,
    content,
    invalidation: "",
    domain: edit.domain,
    ...(item.action === "conflict" ? { resolution: edit.resolution } : {}),
  });
  busyProposal.value = null;
  if (!result.ok) {
    proposalErrors.value = { ...proposalErrors.value, [item.id]: `${result.message}（${result.code}）` };
    return;
  }
  await Promise.all([loadProposals(), loadExperiences()]);
}

async function reject(item: ExperienceProposal): Promise<void> {
  busyProposal.value = item.id;
  proposalErrors.value = { ...proposalErrors.value, [item.id]: "" };
  const result = await rejectProposal(item.id, "人工审核驳回");
  busyProposal.value = null;
  if (!result.ok) {
    proposalErrors.value = { ...proposalErrors.value, [item.id]: `${result.message}（${result.code}）` };
    return;
  }
  await loadProposals();
}

/* ---------- 投喂盘面观点 ---------- */
const feed = ref<{
  target_date: string;
  source_label: string;
  domain: ExperienceDomain;
  symbols: string;
  viewpoint: string;
}>({
  target_date: today(),
  source_label: "",
  domain: "market_sector",
  symbols: "",
  viewpoint: "",
});
const feeding = ref(false);
const feedError = ref<string | null>(null);
const feedResult = ref<{ run_id: number; job_code: string } | null>(null);

const SOURCE_PRESETS = ["自研复盘", "盘后复盘", "博主观点"];

interface DistillRunSummary {
  id: number;
  status: string;
  target_date?: string;
  log?: string;
  created_at?: string;
  started_at?: string;
  finished_at?: string;
  attempt_count?: number;
}

const distillRuns = ref<DistillRunSummary[]>([]);
const runsLoading = ref(false);
const runsError = ref<string | null>(null);
let runsPollTimer: ReturnType<typeof setInterval> | null = null;

/** 运行状态统一走控制面口径（与执行记录页同一套文案与语义色）。 */
const runTone = runStatusTone;
const runText = runStatusText;

function stopRunsPoll(): void {
  if (runsPollTimer !== null) {
    clearInterval(runsPollTimer);
    runsPollTimer = null;
  }
}

function syncRunsPoll(): void {
  const hasActive = distillRuns.value.some((r) => r.status === "queued" || r.status === "running");
  if (hasActive && runsPollTimer === null) {
    // 只轮询列表本身：详情在全局抽屉里看，由抽屉自己的「刷新」按钮重读
    runsPollTimer = setInterval(() => void loadDistillRuns(true), 5000);
  } else if (!hasActive) {
    stopRunsPoll();
  }
}

async function loadDistillRuns(silent = false): Promise<void> {
  if (!silent) runsLoading.value = true;
  const result = await apiClient.get<{ runs?: DistillRunSummary[] } | DistillRunSummary[]>(
    "/api/jobs/workbench_experience_distill/runs?limit=20",
  );
  if (!silent) runsLoading.value = false;
  if (!result.ok) {
    runsError.value = `${result.message}（${result.code}）`;
    return;
  }
  runsError.value = null;
  const list = Array.isArray(result.data) ? result.data : (result.data.runs ?? []);
  distillRuns.value = list;
  syncRunsPoll();
  if (!list.some((r) => r.status === "queued" || r.status === "running")) {
    void loadProposals();
  }
}

/** 投喂结果与最近提炼记录统一打开全站执行详情抽屉（Agent 运行表 job_run）。 */
function openRunDetail(runId: number | string): void {
  openTaskRunDrawer({ runId, kind: "agent" });
}

function today(): string {
  return new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
}

async function submitFeed(): Promise<void> {
  feedError.value = null;
  if (!feed.value.source_label.trim()) { feedError.value = "请填写观点来源（如「自研复盘」「博主-某某」）"; return; }
  if (!feed.value.viewpoint.trim()) { feedError.value = "请填写盘面分析与操作指引原文"; return; }
  feeding.value = true;
  const symbols = feed.value.symbols.split(/[,，\s]+/u).map((item) => item.trim()).filter(Boolean);
  const result = await distillExperience({
    target_date: feed.value.target_date || undefined,
    source_label: feed.value.source_label.trim(),
    domain: feed.value.domain,
    ...(symbols.length ? { symbols } : {}),
    viewpoint: feed.value.viewpoint.trim(),
  });
  feeding.value = false;
  if (!result.ok) {
    feedError.value = `${result.message}（${result.code}）`;
    return;
  }
  feedResult.value = result.data;
  feed.value.viewpoint = "";
  // 新提案会进入待审队列：顺手刷新徽标数量与当前页执行记录
  void loadProposals();
  void loadDistillRuns();
}

function goRuns(): void {
  void router.push("/task-runs");
}

function switchView(next: ViewKey): void {
  view.value = next;
  void router.replace({ path: "/experiences", query: next === "library" ? {} : { view: next } });
  if (next === "feed") {
    void loadDistillRuns();
  }
}

onMounted(async () => {
  const inst = await apiClient.get<InstanceInfo>("/api/workbench/instance");
  instance.value = inst.ok ? inst.data : null;
  await Promise.all([loadExperiences(), loadProposals(), loadDistillRuns()]);
});

onUnmounted(() => {
  stopRunsPoll();
});
</script>

<template>
  <div class="page exp-page">
    <header class="exp-head">
      <div class="exp-title">
        <h1>经验管理</h1>
        <p class="exp-sub">
          把盘面观点、复盘结论沉淀成可复用的判断规则：Agent 提炼成提案，人工审核后生效，再回流到下一次分析。
        </p>
      </div>
      <div class="exp-head-meta">
        <span class="pill" :title="listLoading ? '正在读取' : '当前筛选下条数'">
          经验 <span class="num">{{ experiences.length }}</span>
        </span>
        <span class="pill" :class="pendingCount > 0 ? 'warn' : ''">
          待审 <span class="num">{{ pendingCount }}</span>
        </span>
      </div>
    </header>

    <div class="seg-wrap" role="tablist" aria-label="经验管理视图">
      <button
        v-for="item in VIEWS"
        :key="item.key"
        type="button"
        role="tab"
        class="seg"
        :class="{ on: view === item.key }"
        :aria-selected="view === item.key"
        @click="switchView(item.key)"
      >
        {{ item.label }}
        <span v-if="item.key === 'proposals' && pendingCount > 0" class="seg-badge num">{{ pendingCount }}</span>
      </button>
    </div>

    <!-- 1 生效经验库 -->
    <section v-if="view === 'library'" class="card" aria-label="生效经验库">
      <div class="domain-tabs" role="tablist" aria-label="经验分类筛选">
        <button
          v-for="tab in domainTabs"
          :key="tab.key || 'all'"
          type="button"
          role="tab"
          class="seg"
          :class="{ on: domainFilter === tab.key }"
          :aria-selected="domainFilter === tab.key"
          @click="selectDomain(tab.key)"
        >
          {{ tab.label }}
          <span class="seg-badge num">{{ tab.count }}</span>
        </button>
      </div>
      <div class="filters">
        <UiInput v-model="keyword" class="control" type="search" placeholder="搜索标题、结论或正文" aria-label="搜索经验" @keyup.enter="loadExperiences" />
        <UiSelect v-model="status" :options="statusOptions" aria-label="状态筛选" @change="loadExperiences" />
        <button type="button" class="btn ghost" :disabled="listLoading" @click="loadExperiences">刷新</button>
        <button v-if="filtered" type="button" class="btn ghost" @click="clearFilters">清除筛选</button>
      </div>

      <div v-if="listLoading" class="skeleton-list" role="status" aria-label="正在读取经验">
        <div v-for="n in 4" :key="n" class="hs-skeleton is-panel" />
      </div>
      <p v-else-if="listError" class="state err" role="alert">
        读取经验失败：{{ listError }}
        <button type="button" class="btn small" @click="loadExperiences">重试</button>
      </p>
      <div v-else-if="experiences.length === 0" class="state">
        <template v-if="filtered">没有匹配的经验。<button type="button" class="btn small link" @click="clearFilters">清除筛选</button></template>
        <template v-else>经验库还是空的：先到「投喂盘面观点」提交一条观点，Agent 提炼并经审核后才会入库。</template>
      </div>
      <div v-else class="table-scroll" role="region" aria-label="经验列表" tabindex="0">
        <table class="table exp-table">
          <thead>
            <tr>
              <th>分类</th>
              <th>经验正文</th>
              <th class="num-col">版本</th>
              <th>来源</th>
              <th class="num-col">最近验证</th>
              <th>状态</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="item in experiences" :key="item.id" class="exp-row" tabindex="0"
              @click="openDetail(item)" @keydown.enter="openDetail(item)" @keydown.space.prevent="openDetail(item)">
              <td data-label="分类"><span class="pill">{{ domainLabel(experienceDomain(item)) }}</span></td>
              <td data-label="经验正文">
                <div class="exp-name">{{ namedText(item.content || item.title) }}</div>
              </td>
              <td data-label="版本" class="num-col num">v{{ item.memory_version }}</td>
              <td data-label="来源">{{ experienceSourceText(item) }}</td>
              <td data-label="最近验证" class="num-col num">{{ when(item.last_verified_at) }}</td>
              <td data-label="状态"><span class="pill" :class="statusTone(item)">{{ statusText(item) }}</span></td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <!-- 2 待审核提案 -->
    <section v-else-if="view === 'proposals'" class="card" aria-label="待审核提案">
      <p class="card-sub">
        Agent 提炼与盘后复盘的产出都先进这里。审核前可以微调标题与核心内容；采纳后才写回经验库，驳回不会改动已生效经验。
      </p>
      <div v-if="proposalsLoading" class="skeleton-list" role="status" aria-label="正在读取提案">
        <div v-for="n in 3" :key="n" class="hs-skeleton is-panel" />
      </div>
      <p v-else-if="proposalsError" class="state err" role="alert">
        读取提案失败：{{ proposalsError }}
        <button type="button" class="btn small" @click="loadProposals">重试</button>
      </p>
      <div v-else-if="proposals.length === 0" class="state">
        当前没有待审提案。投喂盘面观点或执行盘后复盘后，新经验会出现在这里。
      </div>
      <div v-else class="proposal-list">
        <article v-for="item in proposals" :key="item.id" class="proposal">
          <header class="proposal-head">
            <span class="pill" :class="actionTone(item.action, item.verdict)">{{ actionLabel(item.action, item.verdict) }}</span>
            <span class="pill">{{ domainLabel(draft[item.id]?.domain ?? item.domain) }}</span>
            <strong class="proposal-title">{{ item.title || "（未命名提案）" }}</strong>
            <span class="proposal-meta num">
              #{{ item.id }} · {{ item.source_label || (item.source_type === "recap" ? "盘后复盘" : "自研复盘") }} · 目标日 {{ item.target_date || "—" }}
            </span>
          </header>

          <p v-if="item.rationale" class="proposal-rationale">
            <span class="rationale-label">归因</span>{{ namedText(item.rationale) }}
          </p>

          <!-- 相似合并：原经验 vs 建议合并内容 -->
          <div v-if="item.action === 'merge'" class="diff">
            <div class="diff-col">
              <p class="diff-head">原经验 #{{ item.target_memory_id ?? "—" }}<span v-if="item.target_memory" class="num"> · v{{ item.target_memory.memory_version }}</span></p>
              <p class="diff-body">{{ item.target_memory ? namedText(item.target_memory.content) : "原经验未随队列返回，可在生效经验库按编号查看。" }}</p>
              <p v-if="item.target_memory?.invalidation" class="diff-foot">失效条件：{{ namedText(item.target_memory.invalidation) }}</p>
            </div>
            <div class="diff-col is-new">
              <p class="diff-head">建议合并后</p>
              <p class="diff-body">{{ namedText(item.content) || "—" }}</p>
              <p v-if="item.invalidation" class="diff-foot">失效条件：{{ namedText(item.invalidation) }}</p>
            </div>
          </div>

          <!-- 对立冲突：双方分歧点 + 处理策略 -->
          <div v-else-if="item.action === 'conflict'" class="conflict">
            <div class="conflict-side">
              <p class="diff-head">原经验 #{{ item.target_memory_id ?? "—" }}</p>
              <p class="diff-body">{{ item.target_memory ? namedText(item.target_memory.content) : "原经验未随队列返回。" }}</p>
            </div>
            <p class="conflict-divider" aria-hidden="true">分歧点</p>
            <div class="conflict-side is-new">
              <p class="diff-head">新经验建议</p>
              <p class="diff-body">{{ namedText(item.content) || "—" }}</p>
            </div>
            <fieldset class="resolution">
              <legend>处理策略</legend>
              <UiRadioGroup
                v-model="draft[item.id]!.resolution"
                :options="RESOLUTION_OPTIONS"
                :name="`提案 ${item.id} 处理策略`"
              />
            </fieldset>
          </div>

          <!-- 新增 / 验证：直接看建议内容 -->
          <template v-else>
            <p v-if="item.summary" class="proposal-summary">{{ namedText(item.summary) }}</p>
            <p v-if="item.action === 'verify' && item.verdict" class="proposal-summary">
              验证结论：<span class="pill" :class="actionTone(item.action, item.verdict)">{{ item.verdict === "refuted" ? "反例成立，原经验需复核" : "正例成立，延长有效期" }}</span>
            </p>
          </template>

          <div v-if="draft[item.id]" class="proposal-edit">
            <label class="field">
              <span>经验分类</span>
              <UiSelect v-model="draft[item.id]!.domain" :options="DOMAIN_OPTIONS" aria-label="提案经验分类" />
            </label>
            <label class="field"><span>经验正文（精华）</span><UiInput v-model="draft[item.id]!.content" multiline /></label>
          </div>

          <p v-if="proposalErrors[item.id]" class="state err" role="alert">{{ proposalErrors[item.id] }}</p>
          <footer class="proposal-foot">
            <button type="button" class="btn primary" :disabled="busyProposal === item.id || !canWrite" @click="approve(item)">
              {{ busyProposal === item.id ? "提交中…" : "采纳生效" }}
            </button>
            <UiConfirmAction
              label="驳回"
              :title="`驳回提案 #${item.id}`"
              description="驳回后该提案不再出现在待审队列，已生效经验保持不变；后续可重新投喂观点生成新提案。"
              :disabled="busyProposal === item.id || !canWrite"
              @confirm="reject(item)"
            />
            <span v-if="!canWrite" class="inline-hint">当前实例只读，无法审核。</span>
          </footer>
        </article>
      </div>
    </section>

    <!-- 3 投喂盘面观点 -->
    <section v-else class="card" aria-label="投喂盘面观点">
      <p class="card-sub">
        把当天的盘面判断与操作指引原文贴进来：Agent 会结合目标日及近期真实行情走势，反推判断逻辑与操作指引的对应关系，
        检索现有经验库后产出提案，进入「待审核提案」等你拍板。
      </p>
      <form class="feed-form" @submit.prevent="submitFeed">
        <label class="field">
          <span>目标日期</span>
          <UiDatePicker v-model="feed.target_date" :max="today()" aria-label="目标日期" />
        </label>
        <label class="field">
          <span>观点来源</span>
          <UiInput v-model="feed.source_label" placeholder="如「自研复盘」「博主-某某」" aria-label="观点来源" />
          <span class="preset-row">
            <button v-for="preset in SOURCE_PRESETS" :key="preset" type="button" class="chip-btn" @click="feed.source_label = preset">{{ preset }}</button>
          </span>
        </label>
        <label class="field">
          <span>经验分类</span>
          <UiSelect v-model="feed.domain" :options="DOMAIN_OPTIONS" aria-label="经验分类" />
        </label>
        <label class="field">
          <span>相关标的（可选，逗号分隔代码）</span>
          <UiInput v-model="feed.symbols" placeholder="600519.SH, 000001.SZ" aria-label="相关标的" />
        </label>
        <label class="field is-wide">
          <span>盘面分析与操作指引原文</span>
          <UiInput v-model="feed.viewpoint" multiline placeholder="粘贴原文，例如：今日缩量回踩 5 日线不破，明日若开盘 15 分钟站上 3420 则以低吸为主；跌破 3380 视为失效。" aria-label="盘面分析与操作指引原文" />
        </label>
        <div class="feed-actions">
          <button type="submit" class="btn primary" :disabled="feeding || !canWrite">
            {{ feeding ? "正在触发…" : "发起经验提炼 Agent" }}
          </button>
          <span class="inline-hint">会调用一次模型，提交后可在执行记录查看工具链与终态。</span>
        </div>
      </form>

      <p v-if="feedError" class="state err" role="alert">{{ feedError }}</p>
      <div v-if="feedResult" class="feed-result" role="status">
        <p>
          <span class="pill ok">已受理</span>
          本次提炼任务运行号 <code class="chip num">#{{ feedResult.run_id }}</code>，任务代码
          <code class="chip">{{ feedResult.job_code }}</code>。
        </p>
        <p class="inline-hint">提炼完成后新提案进入「待审核提案」，下方列表会自动刷新状态。</p>
        <div class="feed-result-actions">
          <button type="button" class="btn small primary" @click="openRunDetail(feedResult.run_id)">查看本次任务详情</button>
          <button type="button" class="btn small" @click="goRuns">全部执行记录 →</button>
        </div>
      </div>

      <!-- 本页内嵌：最近提炼执行记录 -->
      <div class="distill-runs-block">
        <header class="distill-runs-head">
          <div>
            <h2>最近提炼执行记录</h2>
            <p class="inline-hint">点击任意记录可在右侧执行详情抽屉查看运行状态、执行时间线、Token 用量与日志，无需跳转页面。</p>
          </div>
          <button type="button" class="btn small" :disabled="runsLoading" @click="loadDistillRuns()">
            {{ runsLoading ? "刷新中…" : "刷新记录" }}
          </button>
        </header>
        <div v-if="runsLoading && distillRuns.length === 0" class="skeleton-list" role="status" aria-label="正在读取执行记录">
          <div v-for="n in 3" :key="n" class="hs-skeleton is-row" />
        </div>
        <p v-else-if="runsError" class="state err" role="alert">
          读取执行记录失败：{{ runsError }}
          <button type="button" class="btn small" @click="loadDistillRuns()">重试</button>
        </p>
        <div v-else-if="distillRuns.length === 0" class="state">暂无提炼执行记录。</div>
        <div v-else class="table-scroll" role="region" aria-label="最近提炼执行记录" tabindex="0">
          <table class="table runs-table">
            <thead>
              <tr>
                <th class="num-col">运行号</th>
                <th>状态</th>
                <th class="num-col">目标日</th>
                <th class="num-col">开始时间</th>
                <th>执行摘要 / 日志</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="run in distillRuns" :key="run.id" class="exp-row" tabindex="0"
                @click="openRunDetail(run.id)" @keydown.enter="openRunDetail(run.id)" @keydown.space.prevent="openRunDetail(run.id)">
                <td data-label="运行号" class="num-col num">#{{ run.id }}</td>
                <td data-label="状态"><span class="pill" :class="runTone(run.status)">
                  <i v-if="isLive(run.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ runText(run.status) }}</span></td>
                <td data-label="目标日" class="num-col num">{{ run.target_date || "—" }}</td>
                <td data-label="开始时间" class="num-col num">{{ when(run.started_at || run.created_at) }}</td>
                <td data-label="执行摘要 / 日志" class="run-log-cell">
                  <span class="cell-text">{{ run.log || "（暂无日志）" }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </section>

    <!-- 经验详情抽屉（DESIGN.md §4.8）：结论 → 规则 → 证据，底部就地停用/恢复 -->
    <SideDrawer
      v-if="detail"
      :title="namedText(detail.title)"
      :subtitle="`#${detail.id} · v${detail.memory_version}`"
      @close="detail = null"
    >
      <template #meta>
        <span class="pill">{{ domainLabel(experienceDomain(detail)) }}</span>
        <span class="pill" :class="statusTone(detail)">{{ statusText(detail) }}</span>
      </template>
      <section class="drawer-block">
        <p class="drawer-lead">{{ namedText(detail.summary) || "（无摘要）" }}</p>
        <dl class="hs-facts">
          <dt>来源</dt><dd>{{ experienceSourceText(detail) }}</dd>
          <dt>首次写入</dt><dd class="num">{{ when(detail.created_at) }}</dd>
          <dt>最近验证</dt><dd class="num">{{ when(detail.last_verified_at) }}</dd>
        </dl>
      </section>
      <section class="drawer-block">
        <h3>规则</h3>
        <p class="drawer-body">{{ namedText(detail.content) || "—" }}</p>
        <h3>适用条件</h3>
        <p class="drawer-body">{{ namedText(detail.scope) || "—" }}</p>
        <h3>失效条件</h3>
        <p class="drawer-body is-danger">{{ namedText(detail.invalidation || "") || "未标注" }}</p>
        <p v-if="detail.supersedes_id" class="inline-hint">替代了经验 #{{ detail.supersedes_id }}</p>
      </section>
      <section class="drawer-block">
        <h3>归因与证据</h3>
        <p v-if="detail.refutation_conflict" class="drawer-body">冲突：{{ detail.refutation_conflict }}</p>
        <pre v-if="detail.evidence" class="drawer-evidence">{{ detail.evidence }}</pre>
        <p v-else class="inline-hint">未记录证据原文。</p>
      </section>
      <p v-if="detailError" class="state err" role="alert">{{ detailError }}</p>
      <template #footer>
        <button
          v-if="detail.status === 'active'"
          type="button"
          class="btn danger"
          :disabled="detailBusy || !canWrite"
          @click="toggleStatus(detail, 'deprecated')"
        >停用该经验</button>
        <button
          v-else
          type="button"
          class="btn primary"
          :disabled="detailBusy || !canWrite"
          @click="toggleStatus(detail, 'active')"
        >恢复引用</button>
        <span class="inline-hint">停用后不再注入后续分析，历史产物中的引用保持原样。</span>
      </template>
    </SideDrawer>
  </div>
</template>

<style scoped>
.exp-page { display: grid; gap: 12px; }
.exp-head { display: flex; align-items: flex-start; gap: 12px; flex-wrap: wrap; }
.exp-title h1 { margin: 0; font-size: 20px; line-height: 1.35; letter-spacing: -0.01em; }
.exp-sub { margin: 4px 0 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); max-width: 68ch; }
.exp-head-meta { margin-left: auto; display: flex; gap: 8px; align-items: center; }

/* 三段式视图切换：沿用 .seg 样式，切换用 --hs-dur-fast（DESIGN.md §6.3） */
.seg-wrap,
.domain-tabs {
  display: inline-flex;
  gap: 4px;
  padding: 3px;
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  width: fit-content;
  max-width: 100%;
  overflow-x: auto;
}
.domain-tabs {
  margin-bottom: 12px;
}
.seg {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  border: 0;
  background: transparent;
  padding: 6px 14px;
  border-radius: var(--hs-radius-inset);
  font: inherit;
  font-size: 13px;
  color: var(--hs-text-secondary);
  cursor: pointer;
  white-space: nowrap;
  transition: background-color var(--hs-dur-fast) var(--hs-ease-out), color var(--hs-dur-fast) var(--hs-ease-out);
}
.seg:hover { color: var(--hs-text-primary); }
.seg.on { background: var(--hs-bg-surface); color: var(--hs-text-primary); font-weight: 600; }
.seg-badge {
  min-width: 18px;
  padding: 0 5px;
  border-radius: 999px;
  font-size: 11px;
  line-height: 16px;
  text-align: center;
  background: var(--hs-warn-soft);
  color: var(--hs-status-warn);
}

.filters { display: flex; gap: 8px; flex-wrap: wrap; align-items: center; margin-bottom: 12px; }
.filters .control { min-width: 0; }
.skeleton-list { display: grid; gap: 10px; }
.state {
  margin: 8px 0 0;
  padding: 14px 16px;
  border: 1px dashed var(--hs-border-strong);
  border-radius: var(--hs-radius-inset);
  font-size: 13px;
  color: var(--hs-text-secondary);
  background: var(--hs-bg-inset);
}
.state.err { border-color: var(--hs-status-danger); color: var(--hs-status-danger); background: var(--hs-danger-soft); }

.exp-row { cursor: pointer; }
.exp-table td[data-label="来源"] { white-space: nowrap; }
/* 窄屏（DESIGN.md §4.7 / §5.2）：表格改为一条一卡的堆叠，不出现横向滚动条。
   列头进表头 aria 保留语义，卡片内用 data-label 还原字段名。 */
@media (max-width: 767px) {
  .exp-table thead { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
  .exp-table, .exp-table tbody { display: block; width: 100%; }
  .exp-table tbody tr {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 6px 12px;
    padding: 12px 0;
    border-bottom: 1px solid var(--hs-border-subtle);
  }
  .exp-table tbody tr:last-child { border-bottom: 0; }
  .exp-table tbody td {
    display: block;
    padding: 0;
    border: 0;
    text-align: left;
    min-width: 0;
  }
  .exp-table tbody td::before {
    content: attr(data-label);
    display: block;
    font-size: 10.5px;
    letter-spacing: 0.04em;
    color: var(--hs-text-muted);
  }
  .exp-table tbody td:first-child { grid-column: 1 / -1; }
  .exp-table tbody td:first-child::before { display: none; }
  .exp-table tbody td[data-label="来源"],
  .exp-table tbody td[data-label="失效条件"] { grid-column: 1 / -1; }
  .exp-table .exp-summary { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
  .invalidation { max-width: none; }
}
.exp-name { font-size: 14px; font-weight: 600; color: var(--hs-text-primary); }
.exp-summary { font-size: 12px; line-height: 1.5; color: var(--hs-text-muted); margin-top: 2px; }
.muted-code { font-family: ui-monospace, "SF Mono", Menlo, monospace; font-size: 11px; color: var(--hs-text-muted); }
.invalidation { font-size: 12px; color: var(--hs-text-secondary); max-width: 26ch; }
.num-col { text-align: right; }
.num { font-variant-numeric: tabular-nums; }

.proposal-list { display: grid; gap: 12px; }
.proposal {
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  background: var(--hs-bg-surface);
  padding: 14px 16px;
  display: grid;
  gap: 10px;
}
.proposal-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.proposal-title { font-size: 14px; }
.proposal-meta { margin-left: auto; font-size: 12px; color: var(--hs-text-muted); font-variant-numeric: tabular-nums; }
.proposal-rationale { margin: 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); }
.rationale-label {
  display: inline-block;
  margin-right: 6px;
  padding: 0 6px;
  border-radius: 4px;
  font-size: 11px;
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
}
.proposal-summary { margin: 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); }

.diff { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.diff-col {
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-inset);
  padding: 10px 12px;
  min-width: 0;
}
.diff-col.is-new { border-color: var(--hs-accent-border); background: var(--hs-accent-soft); }
.diff-head { margin: 0 0 6px; font-size: 12px; font-weight: 600; color: var(--hs-text-primary); }
.diff-body { margin: 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); overflow-wrap: anywhere; }
.diff-foot { margin: 6px 0 0; font-size: 12px; color: var(--hs-text-muted); }

.conflict {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
  border: 1px solid var(--hs-status-danger);
  border-radius: var(--hs-radius-inset);
  padding: 10px 12px;
  background: var(--hs-danger-soft);
}
.conflict-side { min-width: 0; }
.conflict-side.is-new .diff-body { color: var(--hs-text-primary); }
.conflict-divider {
  grid-column: 1 / -1;
  margin: 0;
  text-align: center;
  font-size: 11px;
  letter-spacing: 0.08em;
  color: var(--hs-status-danger);
}
.resolution { grid-column: 1 / -1; margin: 0; border: 0; padding: 0; display: grid; gap: 6px; }
.resolution legend { font-size: 12px; color: var(--hs-text-secondary); padding: 0; margin-bottom: 4px; }

.proposal-edit { display: grid; gap: 8px; }
.proposal-edit .field > span { font-size: 12px; color: var(--hs-text-secondary); }
.proposal-edit :deep(textarea.control) { min-height: 96px; }
.proposal-foot { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }

.feed-form { display: grid; grid-template-columns: 200px repeat(2, minmax(0, 1fr)); gap: 14px 16px; align-items: start; }
.feed-form .is-wide { grid-column: 1 / -1; }
.feed-form .field { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.feed-form .field > span { font-size: 12px; color: var(--hs-text-secondary); }
.preset-row { display: flex; gap: 6px; flex-wrap: wrap; }
.chip-btn {
  border: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-inset);
  color: var(--hs-text-secondary);
  border-radius: 999px;
  padding: 2px 10px;
  font: inherit;
  font-size: 12px;
  cursor: pointer;
  transition: border-color var(--hs-dur-fast) var(--hs-ease-out), color var(--hs-dur-fast) var(--hs-ease-out);
}
.chip-btn:hover { border-color: var(--hs-accent-border); color: var(--hs-accent-text); }
.feed-actions { grid-column: 1 / -1; display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.feed-result {
  margin-top: 14px;
  border: 1px solid var(--hs-accent-border);
  border-radius: var(--hs-radius-inset);
  background: var(--hs-accent-soft);
  padding: 12px 14px;
  display: grid;
  gap: 8px;
  justify-items: start;
  font-size: 13px;
  color: var(--hs-text-primary);
}
.feed-result-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.distill-runs-block {
  margin-top: 22px;
  padding-top: 18px;
  border-top: 1px solid var(--hs-border-subtle);
  display: grid;
  gap: 12px;
}
.distill-runs-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.distill-runs-head h2 {
  margin: 0 0 2px;
  font-size: 14px;
  font-weight: 600;
  color: var(--hs-text-primary);
}
.run-log-cell { max-width: 420px; }

.drawer-block { display: grid; gap: 6px; margin-bottom: 16px; }
.drawer-block h3 { margin: 8px 0 0; font-size: 12px; font-weight: 600; letter-spacing: 0.04em; color: var(--hs-text-muted); }
.drawer-lead { margin: 0 0 6px; font-size: 14px; font-weight: 600; line-height: 1.5; color: var(--hs-text-primary); }
.drawer-body { margin: 0; font-size: 13px; line-height: 1.62; color: var(--hs-text-secondary); overflow-wrap: anywhere; }
.drawer-body.is-danger { color: var(--hs-status-danger); }
.drawer-evidence {
  margin: 0;
  white-space: pre-wrap;
  font-size: 12px;
  line-height: 1.62;
  color: var(--hs-text-muted);
  background: var(--hs-bg-inset);
  border-radius: var(--hs-radius-inset);
  padding: 10px 12px;
  overflow-wrap: anywhere;
}

@media (max-width: 900px) {
  .diff, .conflict, .feed-form { grid-template-columns: minmax(0, 1fr); }
  .proposal-meta { margin-left: 0; width: 100%; }
}
@media (max-width: 767px) {
  .exp-head-meta { margin-left: 0; }
  .seg { min-height: 44px; }
  .filters .control { width: 100%; }
}
</style>
