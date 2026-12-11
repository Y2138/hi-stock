<script setup lang="ts">
import AgentWorkflowPanel from "../components/AgentWorkflowPanel.vue";
import UiCheckbox from "../components/forms/UiCheckbox.vue";
import UiInput from "../components/forms/UiInput.vue";
import UiModelPicker from "../components/forms/UiModelPicker.vue";
// 02/04 · Agent 管理：首屏只给主 Agent 摘要 + 子 Agent 名录；创建/详情走抽屉。
// 组件用 Reka UI（对话框、组合框、勾选），样式用 Tailwind utilities（局部引入，无 preflight）。
import { computed, nextTick, onMounted, ref } from "vue";
import {
  DialogClose, DialogContent, DialogDescription, DialogOverlay, DialogPortal, DialogRoot, DialogTitle,
} from "reka-ui";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";
import "../styles/agent-ui.css";

interface ModelOption { id: string; provider_name: string; model_key: string; name: string; context_window: number; max_tokens: number }
interface Tool { key: string; label: string; domain: string }
interface AgentVersion {
  id: string; version_no: number; prompt_content: string | null; model_id: string | null;
  model_key: string | null; model_snapshot: Record<string, unknown> | null;
  tools: string[]; change_summary: string | null; created_at: string;
}
interface Agent {
  id: string; name: string; status: "enabled" | "disabled"; is_main?: boolean;
  preset_key?: string | null;
  current: AgentVersion | null; versions: AgentVersion[];
  run_ready: boolean; not_runnable_reasons: string[]; affected_tasks?: number;
}
interface Preset { key: string; name: string; stance: string; sha256: string }
interface PresetResult {
  created: unknown[];
  upgraded?: unknown[];
  renamed?: Array<{ key: string; name: string }>;
  skipped: Array<{ key: string }>;
  model: { id: string | null; model_key: string | null; reason: string | null };
}

const instance = ref<InstanceInfo | null>(null);
const agents = ref<Agent[]>([]);
const models = ref<ModelOption[]>([]);
const tools = ref<Tool[]>([]);
const presets = ref<Preset[]>([]);
const mainInfo = ref<{ available: boolean; reasons: string[]; agent: Agent | null } | null>(null);
const error = ref<string | null>(null);
const notice = ref<string | null>(null);
const busy = ref(false);
const loading = ref(true);
/** 前后端版本不一致：GET /api/agents/presets 不存在（旧后端）时进入只读兼容模式。 */
const backendOutdated = ref(false);

const query = ref("");
const statusFilter = ref<"all" | "enabled" | "disabled">("all");

const createOpen = ref(false);
const mainOpen = ref(false);
const detailOpen = ref(false);
const detail = ref<Agent | null>(null);
const editing = ref(false);
const detailTab = ref<'role' | 'workflow'>('role');
const workflowPanel = ref<InstanceType<typeof AgentWorkflowPanel> | null>(null);
const canEditWorkflow = computed(() => canWrite.value && instance.value?.write_capabilities?.includes('settings') === true);
const confirmDiscard = ref(false);

const form = ref({ name: "", prompt: "", model_id: "", tools: [] as string[], summary: "" });
const edit = ref({ prompt: "", model_id: "", tools: [] as string[], summary: "" });

// 权限未知（实例信息没取到）一律按不可写处理，不让界面误报可保存
const canWrite = computed(() => instance.value?.can_write === true);
const modelLabel = (model: ModelOption): string =>
  `${model.provider_name} · ${model.name}（${model.model_key}）`;

const stanceOf = (agent: Agent): string => {
  const preset = presets.value.find((item) => item.key === agent.preset_key);
  if (preset) return preset.stance;
  // 预置键可能带「A股-」前缀，按包含关系归纳立场
  if (agent.name.includes("价值")) return "价值";
  if (agent.name.includes("情绪")) return "情绪";
  if (agent.name.includes("交易") || agent.name.includes("筹码")) return "交易";
  return "自定义";
};

const visible = computed(() => agents.value
  .filter((agent) => (statusFilter.value === "all" ? true : agent.status === statusFilter.value))
  .filter((agent) => {
    const text = query.value.trim().toLowerCase();
    if (!text) return true;
    return agent.name.toLowerCase().includes(text) || stanceOf(agent).toLowerCase().includes(text);
  }));

// 预置健康状态按「已建齐/待绑模型」实测，不用模板数量冒充
const presetAgents = computed(() => agents.value.filter((agent) => Boolean(agent.preset_key)));
const presetTotal = computed(() => presets.value.length);
const missingPresets = computed(() => Math.max(0, presetTotal.value - presetAgents.value.length));
const pendingPresetModels = computed(() => presetAgents.value.filter((agent) => !agent.current?.model_id).length);
const presetHealth = computed(() => {
  if (presetTotal.value === 0) return null;
  if (missingPresets.value > 0) return `预置身份 ${presetAgents.value.length}/${presetTotal.value}：还缺 ${missingPresets.value} 个待初始化`;
  if (pendingPresetModels.value > 0) return `预置身份 ${presetTotal.value}/${presetTotal.value} 已建齐 · ${pendingPresetModels.value} 个待绑模型`;
  return `预置身份 ${presetTotal.value}/${presetTotal.value} 已就绪`;
});
const presetActionLabel = computed(() => {
  if (missingPresets.value > 0) return `初始化预置身份（缺 ${missingPresets.value}）`;
  if (pendingPresetModels.value > 0) return `补齐预置模型绑定（${pendingPresetModels.value}）`;
  return "预置身份已就绪";
});


const mainModelText = computed(() => {
  const current = mainInfo.value?.agent?.current;
  return current?.model_key ?? "模型待配置";
});

function dirty(): boolean {
  if (createOpen.value) return form.value.name.trim() !== "" || form.value.prompt.trim() !== "" || form.value.tools.length > 0 || !!form.value.model_id || !!form.value.summary.trim();
  if (editing.value) return edit.value.prompt !== (detail.value?.current?.prompt_content ?? '')
    || edit.value.model_id !== (detail.value?.current?.model_id ?? '') || !!edit.value.summary.trim()
    || [...edit.value.tools].sort().join('|') !== [...(detail.value?.current?.tools ?? [])].sort().join('|');
  return false;
}

/** 受控关闭：有未保存内容时先要求确认，Esc 与点外部走同一判断。 */
function onCreateOpenChange(value: boolean): void {
  if (value) { createOpen.value = true; return; }
  if (busy.value) return;
  if (dirty()) { confirmDiscard.value = true; return; }
  confirmDiscard.value = false;
  createOpen.value = false;
}

function onDetailOpenChange(value: boolean): void {
  if (value) { detailOpen.value = true; return; }
  if (workflowPanel.value?.saving || busy.value) return;
  if ((editing.value && dirty()) || workflowPanel.value?.dirty) { confirmDiscard.value = true; return; }
  confirmDiscard.value = false;
  detailOpen.value = false;
  editing.value = false;
  detail.value = null;
}

function closeCreate(): void { onCreateOpenChange(false); }
function closeDetail(): void { onDetailOpenChange(false); }

async function load(): Promise<void> {
  loading.value = true;
  const [list, options, inst, main, presetList] = await Promise.all([
    apiClient.get<Agent[]>("/api/agents"),
    apiClient.get<{ models: ModelOption[]; tools: Tool[] }>("/api/agents/options"),
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
    apiClient.get<{ available: boolean; reasons: string[]; agent: Agent | null }>("/api/agents/main"),
    apiClient.get<Preset[]>("/api/agents/presets"),
  ]);
  loading.value = false;
  mainInfo.value = main.ok ? main.data : null;
  instance.value = inst.ok ? inst.data : null;
  if (options.ok) { models.value = options.data.models; tools.value = options.data.tools; }
  if (presetList.ok) presets.value = presetList.data;
  // 旧后端会把 /api/agents/presets 当成 /api/agents/:id 解析（400），也视为版本不一致
  else backendOutdated.value = true;
  agents.value = list.ok ? list.data.filter((agent) => !agent.is_main) : [];
  if (!list.ok) error.value = `${list.message}（${list.code}）`;
}

async function openMain(): Promise<void> {
  const fresh = await apiClient.get<{ available: boolean; reasons: string[]; agent: Agent | null }>("/api/agents/main");
  if (fresh.ok) mainInfo.value = fresh.data;
  mainOpen.value = true;
}

async function openDetail(agent: Agent): Promise<void> {
  const full = await apiClient.get<Agent>(`/api/agents/${agent.id}`);
  detail.value = full.ok ? full.data : agent;
  detailTab.value = 'role';
  pendingDisable.value = false;
  editing.value = false;
  confirmDiscard.value = false;
  detailOpen.value = true;
}

function startEdit(): void {
  const current = detail.value?.current;
  edit.value = {
    prompt: current?.prompt_content ?? "",
    model_id: current?.model_id ?? "",
    tools: [...(current?.tools ?? [])],
    summary: "",
  };
  editing.value = true;
}

function openCreate(): void {
  form.value = { name: "", prompt: "", model_id: "", tools: [], summary: "" };
  confirmDiscard.value = false;
  createOpen.value = true;
}

function toggle(list: "create" | "edit", key: string): void {
  const bucket = list === "create" ? form.value : edit.value;
  bucket.tools = bucket.tools.includes(key) ? bucket.tools.filter((item) => item !== key) : [...bucket.tools, key];
}

async function create(): Promise<void> {
  busy.value = true; error.value = null; notice.value = null;
  const result = await apiClient.post<Agent>("/api/agents", {
    name: form.value.name.trim(),
    prompt_content: form.value.prompt.trim() || null,
    model_id: form.value.model_id || null,
    tools: form.value.tools,
    change_summary: form.value.summary.trim() || "首版",
  });
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  notice.value = `已创建「${result.data.name}」v${result.data.current?.version_no ?? 1}`;
  createOpen.value = false;
  await load();
  await nextTick();
  const row = document.querySelector<HTMLElement>(`[data-agent-row="${result.data.id}"]`);
  row?.focus();
}

async function saveVersion(): Promise<void> {
  const agent = detail.value;
  if (!agent?.current) return;
  busy.value = true; error.value = null; notice.value = null;
  const result = await apiClient.post<Agent>(`/api/agents/${agent.id}/versions`, {
    expected_version_no: agent.current.version_no,
    prompt_content: edit.value.prompt.trim() || null,
    model_id: edit.value.model_id || null,
    tools: edit.value.tools,
    change_summary: edit.value.summary.trim() || null,
  });
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  notice.value = `已追加 v${result.data.current?.version_no}，历史版本与运行不变`;
  detail.value = result.data;
  editing.value = false;
  await load();
}

const pendingDisable = ref(false);
async function toggleStatus(): Promise<void> {
  const agent = detail.value;
  if (!agent) return;
  if (agent.status === "enabled" && !pendingDisable.value) { pendingDisable.value = true; return; }
  busy.value = true; error.value = null; notice.value = null;
  const result = await apiClient.post<Agent>(`/api/agents/${agent.id}/status`, {
    status: agent.status === "enabled" ? "disabled" : "enabled",
  });
  busy.value = false;
  pendingDisable.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  detail.value = result.data;
  notice.value = result.data.status === "enabled" ? "已启用" : "已停用";
  await load();
}

async function initPresets(): Promise<void> {
  busy.value = true; error.value = null; notice.value = null;
  const result = await apiClient.post<PresetResult>("/api/agents/presets/subagents", {});
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  const data = result.data;
  const renamed = data.renamed?.length ?? 0;
  notice.value = `预置身份：新建 ${data.created.length}，跳过 ${data.skipped.length}`
    + (renamed > 0 ? `，显示名同步 ${renamed}` : "")
    + (data.model.reason ? `；${data.model.reason}` : `；已绑定 ${data.model.model_key}`);
  await load();
}

onMounted(load);
</script>

<template>
  <div class="agent-admin">
    <section class="card">
      <div class="card-head">
        <h1 class="page-title">Agent 管理</h1>
        <span class="pill" :class="canWrite ? 'ok' : 'warn'">{{ canWrite ? "可写入" : "只读" }}</span>
        <div class="head-actions"><button class="btn ghost" @click="load">刷新</button></div>
      </div>
      <div class="main-row" data-testid="main-agent-summary">
        <div class="main-line">
          <span class="tag">系统主 Agent</span>
          <strong>{{ mainInfo?.agent?.name ?? "未初始化" }}</strong>
          <span class="muted">v{{ mainInfo?.agent?.current?.version_no ?? "—" }}</span>
          <span class="muted">· {{ mainModelText }}</span>
          <span class="pill" :class="mainInfo?.available ? 'ok' : 'warn'">
            {{ mainInfo?.available ? "可运行" : "待配置" }}
          </span>
          <span v-if="!mainInfo?.available" class="muted">{{ mainInfo?.reasons.join("、") }}</span>
        </div>
        <button class="btn ghost" type="button" @click="openMain">查看 / 配置</button>
      </div>
      <p v-if="backendOutdated" class="capability-note">
        <span class="pill warn">版本不一致</span>
        后端还没有预置接口（当前进程是旧版本）：本页按只读兼容模式展示，暂不能初始化或编辑。
      </p>
      <p v-if="notice" class="capability-note" role="status"><span class="pill ok">结果</span>{{ notice }}</p>
      <p v-if="error" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ error }}</p>
    </section>

    <section class="card">
      <div class="toolbar">
        <UiInput v-model="query" class="control search" type="search" placeholder="搜索名称或研究立场" aria-label="搜索子 Agent" />
        <div class="segmented" role="group" aria-label="按状态筛选">
          <button v-for="item in [{ key: 'all', label: '全部' }, { key: 'enabled', label: '启用' }, { key: 'disabled', label: '停用' }]"
                  :key="item.key" class="seg" :class="{ on: statusFilter === item.key }" :aria-pressed="statusFilter === item.key"
                  @click="statusFilter = item.key as 'all' | 'enabled' | 'disabled'">{{ item.label }}</button>
        </div>
        <button class="btn primary" :disabled="!canWrite" @click="openCreate">新建子 Agent</button>
        <button class="btn ghost" :disabled="!canWrite || busy || (missingPresets === 0 && pendingPresetModels === 0)"
                @click="initPresets">{{ presetActionLabel }}</button>
        <span v-if="presetHealth" class="muted small">{{ presetHealth }}</span>
      </div>

      <p v-if="loading" class="muted">正在读取身份…</p>
      <p v-else-if="visible.length === 0" class="empty">
        {{ agents.length === 0 ? "还没有子 Agent。点「新建子 Agent」，或用预置身份一键初始化。" : "没有匹配的身份，换个关键词或清除筛选。" }}
        <button v-if="agents.length > 0" class="btn ghost" @click="query = ''; statusFilter = 'all'">清除筛选</button>
      </p>
      <div v-else class="table-scroll" role="region" aria-label="子 Agent 名录" tabindex="0"><table class="roster">
        <thead><tr><th>名称</th><th>研究立场</th><th>状态</th><th>版本</th><th>操作</th></tr></thead>
        <tbody>
          <tr v-for="agent in visible" :key="agent.id" :data-agent-row="agent.id" tabindex="0"
              @click="openDetail(agent)" @keydown.enter.prevent="openDetail(agent)" @keydown.space.prevent="openDetail(agent)">
            <td>
              <button class="link" type="button" @click.stop="openDetail(agent)">{{ agent.name }}</button>
              <div v-if="!agent.run_ready" class="muted small">{{ agent.not_runnable_reasons.join("、") }}</div>
            </td>
            <td>{{ stanceOf(agent) }}</td>
            <td><span class="pill" :class="agent.status === 'enabled' ? 'ok' : 'warn'">{{ agent.status === "enabled" ? "启用" : "停用" }}</span></td>
            <td>v{{ agent.current?.version_no ?? "—" }}</td>
            <td><button class="btn ghost small" type="button" @click.stop="openDetail(agent)">详情</button></td>
          </tr>
        </tbody>
      </table></div>
    </section>

    <!-- 详情 / 编辑抽屉 -->
    <DialogRoot :open="detailOpen" @update:open="onDetailOpenChange">
      <!-- 关闭一律走受控判断：脏表单先确认 -->
      <DialogPortal>
        <DialogOverlay class="drawer-overlay" />
        <DialogContent class="drawer" @escape-key-down.prevent.stop="closeDetail">
          <DialogTitle class="drawer-title">{{ detail?.name }}</DialogTitle>
          <DialogDescription class="muted">
            v{{ detail?.current?.version_no ?? "—" }} · {{ detail?.current?.model_key ?? "模型待配置" }} ·
            {{ detail?.run_ready ? "可运行" : `草稿：${detail?.not_runnable_reasons.join("、")}` }}
          </DialogDescription>

          <div v-if="detail?.preset_key" class="drawer-actions" role="group" aria-label="提示词类型">
            <button type="button" class="btn" :class="{primary:detailTab === 'role'}" :aria-pressed="detailTab === 'role'" :disabled="workflowPanel?.editing || workflowPanel?.saving" @click="detailTab = 'role'">角色说明</button>
            <button type="button" class="btn" :class="{primary:detailTab === 'workflow'}" :aria-pressed="detailTab === 'workflow'" :disabled="editing" @click="detailTab = 'workflow'">任务流程 · 板块分析</button>
          </div>
          <AgentWorkflowPanel v-if="detail && detailTab === 'workflow'" :key="detail.id" ref="workflowPanel" :agent-id="detail.id" :agent-name="detail.name" :can-write="canEditWorkflow" @close="closeDetail" />
          <div v-else-if="!editing" class="drawer-body">
            <p class="muted small">角色说明</p>
            <pre class="prompt-view">{{ detail?.current?.prompt_content ?? "（尚无正文）" }}</pre>
            <p class="muted small">工具：{{ (detail?.current?.tools ?? []).join(" · ") || "无" }}</p>
            <p class="muted small">历史版本</p>
            <ul class="version-list">
              <li v-for="version in (detail?.versions ?? [])" :key="version.id">
                v{{ version.version_no }} · {{ version.model_key ?? "无模型" }} ·
                {{ (version.prompt_content ?? "").slice(0, 24) }}…
              </li>
            </ul>
            <div class="drawer-actions">
              <button v-if="canWrite" class="btn primary" @click="startEdit">编辑</button>
              <button v-if="canWrite" class="btn ghost" :disabled="busy" @click="toggleStatus">
                {{ detail?.status === "enabled" ? (pendingDisable ? `确认停用${detail?.affected_tasks ? `（影响 ${detail.affected_tasks} 个任务）` : ""}` : "停用") : "启用" }}
              </button>
              <span v-if="!canWrite" class="muted small">当前实例只读：可查看，不能保存或停用。</span>
              <DialogClose as-child><button class="btn ghost">关闭</button></DialogClose>
            </div>
          </div>

          <div v-else class="drawer-body">
            <label class="field"><span>提示词正文</span>
              <UiInput multiline v-model="edit.prompt" class="control prompt-area" rows="14" />
            </label>
            <div class="field"><span>模型（可搜索）</span>
              <UiModelPicker v-model="edit.model_id" :options="models.map(model => ({ value: model.id, label: modelLabel(model) }))" empty-label="模型待配置" />
            </div>
            <div class="field"><span>工具权限</span>
              <div class="tool-grid">
                <label v-for="tool in tools" :key="tool.key" class="check">
                  <UiCheckbox :model-value="edit.tools.includes(tool.key)" @update:model-value="toggle('edit', tool.key)" />
                  {{ tool.label }}
                </label>
              </div>
            </div>
            <label class="field"><span>变更说明</span><UiInput v-model="edit.summary" class="control" /></label>
            <div class="drawer-actions">
              <button class="btn primary" :disabled="busy || !canWrite" @click="saveVersion">保存为新版本</button>
              <button class="btn ghost" @click="editing = false">取消编辑</button>
            </div>
          </div>

          <div v-if="confirmDiscard" class="discard">
            <p>有未保存的修改，关闭会丢弃。</p>
            <div class="drawer-actions">
              <button class="btn primary" @click="confirmDiscard = false">继续编辑</button>
              <button class="btn ghost" @click="confirmDiscard = false; editing = false; detailOpen = false; detail = null">放弃修改</button>
            </div>
          </div>
        </DialogContent>
      </DialogPortal>
    </DialogRoot>

    <!-- 主 Agent 详情抽屉：只读展示正文与历史版本 -->
    <DialogRoot :open="mainOpen" @update:open="(value: boolean) => { if (!value) mainOpen = false; }">
      <DialogPortal>
        <DialogOverlay class="drawer-overlay" />
        <DialogContent class="drawer" @escape-key-down.prevent.stop="mainOpen = false">
          <DialogTitle class="drawer-title">系统主 Agent</DialogTitle>
          <DialogDescription class="muted">
            {{ mainInfo?.agent?.name ?? "未初始化" }} · v{{ mainInfo?.agent?.current?.version_no ?? "—" }} ·
            {{ mainInfo?.agent?.current?.model_key ?? "模型待配置" }}
          </DialogDescription>
          <div class="drawer-body">
            <p class="muted small">
              {{ mainInfo?.available ? "可运行" : `不可运行：${mainInfo?.reasons.join("、") ?? "未知"}` }}
            </p>
            <p class="muted small">角色正文（系统预置，用户改版走版本）</p>
            <pre class="prompt-view">{{ mainInfo?.agent?.current?.prompt_content ?? "（尚无正文）" }}</pre>
            <p class="muted small">历史版本</p>
            <ul class="version-list">
              <li v-for="version in (mainInfo?.agent?.versions ?? [])" :key="version.id">
                v{{ version.version_no }} · {{ version.model_key ?? "无模型" }} ·
                {{ (version.prompt_content ?? "").slice(0, 24) }}…
              </li>
            </ul>
            <div class="drawer-actions">
              <span v-if="!canWrite" class="muted small">当前实例只读：只能查看。</span>
              <DialogClose as-child><button class="btn ghost">关闭</button></DialogClose>
            </div>
          </div>
        </DialogContent>
      </DialogPortal>
    </DialogRoot>

    <!-- 创建抽屉 -->
    <DialogRoot :open="createOpen" @update:open="onCreateOpenChange">
      <DialogPortal>
        <DialogOverlay class="drawer-overlay" />
        <DialogContent class="drawer" @escape-key-down.prevent.stop="closeCreate">
          <DialogTitle class="drawer-title">新建子 Agent</DialogTitle>
          <DialogDescription class="muted">用于板块分析、选股与自选研究；正文从空开始，模型可搜索。</DialogDescription>
          <div class="drawer-body">
            <label class="field"><span>名称</span><UiInput v-model="form.name" class="control" placeholder="例如 板块轮动研究" /></label>
            <label class="field"><span>提示词正文</span>
              <UiInput multiline v-model="form.prompt" class="control prompt-area" rows="14" placeholder="写清这个身份怎么想、看什么、何时认错" />
            </label>
            <div class="field"><span>模型（可搜索）</span>
              <UiModelPicker v-model="form.model_id" :options="models.map(model => ({ value: model.id, label: modelLabel(model) }))" empty-label="暂不绑定（草稿）" />
            </div>
            <div class="field"><span>工具权限</span>
              <div class="tool-grid">
                <label v-for="tool in tools" :key="tool.key" class="check">
                  <UiCheckbox :model-value="form.tools.includes(tool.key)" @update:model-value="toggle('create', tool.key)" />
                  {{ tool.label }}
                </label>
              </div>
            </div>
            <label class="field"><span>变更说明</span><UiInput v-model="form.summary" class="control" placeholder="选填" /></label>
            <div class="drawer-actions">
              <button class="btn primary" :disabled="busy || !canWrite || !form.name.trim()" @click="create">创建 v1</button>
              <button class="btn ghost" @click="closeCreate">取消</button>
              <span v-if="!canWrite" class="muted small">当前实例只读：创建会被拒绝。</span>
            </div>
          </div>
          <div v-if="confirmDiscard" class="discard">
            <p>已输入的内容会被丢弃。</p>
            <div class="drawer-actions">
              <button class="btn primary" @click="confirmDiscard = false">继续编辑</button>
              <button class="btn ghost" @click="createOpen = false; confirmDiscard = false">放弃创建</button>
            </div>
          </div>
        </DialogContent>
      </DialogPortal>
    </DialogRoot>
  </div>
</template>

<style scoped>
/* 只引用 theme.css 的 --hs-* 语义令牌，明暗双主题共用一套样式（DESIGN.md §2.2） */
@media(max-width:560px) {
  .drawer { width:100vw;padding:14px }
  .tool-grid { grid-template-columns:minmax(0,1fr) }
  .search { max-width:none }
  .roster th:nth-child(2),.roster td:nth-child(2) { display:none }
}
.main-row { display:flex;align-items:center;justify-content:space-between;gap:12px;flex-wrap:wrap }
.main-line { display:flex;align-items:center;gap:8px;flex-wrap:wrap }
.tag { font-size:12px;color:var(--hs-text-secondary);border:1px solid var(--hs-border-subtle);border-radius:999px;padding:1px 8px }
.muted { color:var(--hs-text-secondary);font-size:12px }
.small { font-size:12px }
.toolbar { display:flex;gap:10px;align-items:center;flex-wrap:wrap;margin-bottom:12px }
.search { min-width:200px;flex:1 1 200px;max-width:340px }
.segmented { display:inline-flex;border:1px solid var(--hs-border-subtle);border-radius:9px;overflow:hidden }
.seg { border:0;background:transparent;padding:6px 12px;font:inherit;font-size:13px;cursor:pointer;color:var(--hs-text-secondary);transition:background-color var(--hs-dur-fast) var(--hs-ease-out),color var(--hs-dur-fast) var(--hs-ease-out) }
.seg.on { background:var(--hs-bg-inset);color:var(--hs-text-primary) }
.roster { width:100%;border-collapse:collapse }
.roster th,.roster td { text-align:left;padding:10px 8px;border-bottom:1px solid var(--hs-border-subtle);font-size:13px }
.roster th { background:var(--hs-bg-inset);color:var(--hs-text-muted);font-size:12px;font-weight:500 }
.roster tbody tr { cursor:pointer;transition:background-color var(--hs-dur-fast) var(--hs-ease-out) }
.roster tbody tr:hover td,.roster tbody tr:focus-visible td { background:var(--hs-bg-surface-hover) }
.roster tbody tr:focus-visible { outline:2px solid var(--hs-accent);outline-offset:-2px }
.link { border:0;background:none;padding:0;font:inherit;color:var(--hs-accent);cursor:pointer;text-align:left }
.empty { color:var(--hs-text-secondary);font-size:13px;display:flex;align-items:center;gap:10px;flex-wrap:wrap }
.drawer-overlay { position:fixed;inset:0;background:var(--hs-scrim);z-index:40;animation:hs-fade-in var(--hs-dur-panel) var(--hs-ease-out) both }
.drawer {
  position:fixed;top:0;right:0;bottom:0;width:min(560px,92vw);
  background:var(--hs-bg-surface);border-left:1px solid var(--hs-border-strong);
  z-index:41;padding:18px;overflow-y:auto;display:flex;flex-direction:column;gap:10px;
  box-shadow:var(--hs-shadow);
}
.drawer-title { font-size:16px;font-weight:600 }
.drawer-body { display:flex;flex-direction:column;gap:10px }
.drawer-actions { display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin-top:8px }
.prompt-view { white-space:pre-wrap;font-size:12px;line-height:1.7;background:var(--hs-bg-inset);border-radius:10px;padding:12px;max-height:320px;overflow:auto }
.prompt-area { min-height:220px;width:100% }
.version-list { font-size:12px;color:var(--hs-text-secondary);display:flex;flex-direction:column;gap:4px }
.tool-grid { display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:4px 10px }
.check { display:flex;align-items:center;gap:6px;font-size:13px }
.discard { border-top:1px solid var(--hs-border-subtle);padding-top:10px;font-size:13px }
</style>
