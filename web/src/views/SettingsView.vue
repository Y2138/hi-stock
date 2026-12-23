<script setup lang="ts">
import UiConfirmAction from "../components/forms/UiConfirmAction.vue";
import UiCheckbox from "../components/forms/UiCheckbox.vue";
import UiInput from "../components/forms/UiInput.vue";
import UiSelect from "../components/forms/UiSelect.vue";
// 设置 → 模型：两步式（先厂商、再模型），两个入口始终可见。
// 密钥只写不回显；编辑时留空表示保留原 Key。
import { computed, onMounted, reactive, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { apiClient } from "../api/client";
import type { InstanceInfo, LlmConfigResponse, LlmProvider } from "../api/types";

const route = useRoute();
const router = useRouter();
const initialTab = (): "models" | "market-data" | "messages" => {
  const value = route.query.tab;
  if (value === "market-data") return "market-data";
  if (value === "messages") return "messages";
  return "models";
};
const tab = ref<"models" | "market-data" | "messages">(initialTab());
const hithink = reactive({ configured: false, updated_at: "", api_key: "" });
const hithinkNotice = ref<string | null>(null);
const hithinkSaving = ref(false);

interface SubscriptionStatus { old_code: string; status: "mapped" | "candidate" | "paused"; new_code: string | null; note: string | null }
interface TaskOption { code: string; name: string; subscribed: boolean; alert: boolean; conclusion_supported: boolean }
interface FeishuSettings {
  main: { enabled: boolean; revision: number; configured: boolean; updated_at: string };
  personal: { enabled: boolean; revision: number; configured: boolean; updated_at: string };
  strategy: { enabled: boolean; revision: number; configured: boolean; updated_at: string };
  subscriptions: SubscriptionStatus[];
  available: TaskOption[];
}
interface EmailDelivery {
  id: string; task_code: string | null; event_key: string | null; kind: string; subject: string;
  status: string; attempts: number; error: string | null;
  created_at: string; sent_at: string | null; next_attempt_at: string;
}
interface EmailSettings {
  enabled: boolean; revision: number; configured: boolean;
  smtp_host: string | null; smtp_port: number | null; smtp_secure: boolean;
  smtp_user: string | null; from_address: string | null; recipients: string[];
  subscriptions: SubscriptionStatus[]; available: TaskOption[]; updated_at: string;
}
const feishu = ref<FeishuSettings | null>(null);
const email = ref<EmailSettings | null>(null);
const feishuForm = reactive({ enabled: false, webhook: "", sign_secret: "", personal_enabled: false, strategy_enabled: false });
const emailDeliveries = ref<EmailDelivery[]>([]);
const subscriptionBusy = ref(false);
const emailForm = reactive({
  enabled: false, smtp_host: "", smtp_port: 465, smtp_secure: true,
  smtp_user: "", smtp_password: "", from_address: "", recipients: "",
});
const messageBusy = ref(false);
const messageNotice = ref<string | null>(null);
const messageError = ref<string | null>(null);

const instance = ref<InstanceInfo | null>(null);
const config = ref<LlmConfigResponse | null>(null);
const loading = ref(true);
const error = ref<string | null>(null);
const notice = ref<string | null>(null);
const modelPanel = ref<HTMLElement | null>(null);
const providerPanel = ref<HTMLElement | null>(null);

const providerForm = reactive({
  provider_key: "",
  name: "",
  api_protocol: "openai-completions",
  base_url: "",
  api_key: "",
});
const editingProvider = ref<string | null>(null);
const showProviderForm = ref(false);

const modelDefaults = { context_window: 1_000_000, max_tokens: 128_000 };
const modelForm = reactive({
  provider_id: "",
  model_key: "",
  name: "",
  ...modelDefaults,
});
const showModelForm = ref(false);
interface Capability {
  matched: boolean;
  matched_by: string;
  context_window: number | null;
  max_tokens: number | null;
  source: string;
  verified: boolean;
  note?: string;
}
interface ProbeResult { status: string; ok: boolean; elapsed_ms: number; checked_at: string }
const probeResults = ref<Record<string, ProbeResult>>({});
const probing = ref<Record<string, boolean>>({});
const PROBE_TEXT: Record<string, string> = {
  ok: "可用",
  no_key: "无密钥",
  auth: "密钥或权限问题",
  unsupported: "模型或路由不支持",
  rate_limited: "限流",
  timeout: "超时",
  error: "调用失败",
};
const capability = ref<Capability | null>(null);
const manualEdited = ref(false);
const autoFilled = ref(false);

const canWrite = computed(() => instance.value?.can_write === true);
const MODE_LABEL: Record<string, string> = {
  readonly: "只读",
  takeover: "正式接管",
};
const providers = computed(() => config.value?.providers ?? []);
const hasProvider = computed(() => providers.value.length > 0);
const activeModelId = computed(() => config.value?.active_model_id ?? null);
const allModels = computed(() =>
  providers.value.flatMap((provider) =>
    provider.models.map((model) => ({ model, provider })),
  ),
);
/** 厂商左栏选中项：默认当前模型所属厂商，其次第一个厂商。 */
const selectedProviderId = ref<string | null>(null);
const selectedProvider = computed(
  () => providers.value.find((provider) => provider.id === selectedProviderId.value) ?? null,
);
const providerModels = computed(() => selectedProvider.value?.models ?? []);
const activeModel = computed(() => allModels.value.find((row) => row.model.id === activeModelId.value) ?? null);
const activeProviderName = computed(() => activeModel.value?.provider.name ?? null);


async function reload(message?: string): Promise<void> {
  const [inst, cfg] = await Promise.all([
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
    apiClient.get<LlmConfigResponse>("/api/llm/providers"),
  ]);
  instance.value = inst.ok ? inst.data : null;
  if (cfg.ok) {
    config.value = cfg.data;
    error.value = null;
    // 选中项失效（首次进入、厂商被删）时回落到当前模型所属厂商或第一个厂商
    const wanted = selectedProviderId.value;
    const fallback = cfg.data.active_model_id
      ? cfg.data.providers.find((provider) => provider.models.some((model) => model.id === cfg.data.active_model_id))
      : undefined;
    const next = cfg.data.providers.find((provider) => provider.id === wanted) ?? fallback ?? cfg.data.providers[0];
    selectedProviderId.value = next?.id ?? null;
  } else {
    config.value = null;
    error.value = `${cfg.message}（${cfg.code}）`;
  }
  if (message) notice.value = message;
}

async function loadHithink(): Promise<void> {
  const result = await apiClient.get<{ hithink_api_key_configured: boolean; updated_at: string }>("/api/system/settings");
  if (result.ok) {
    hithink.configured = result.data.hithink_api_key_configured;
    hithink.updated_at = result.data.updated_at;
  }
}

async function loadMessages(): Promise<void> {
  const [f, e] = await Promise.all([
    apiClient.get<FeishuSettings>("/api/settings/messages/feishu"),
    apiClient.get<EmailSettings>("/api/settings/messages/email"),
  ]);
  if (f.ok) {
    feishu.value = f.data;
    feishuForm.enabled = f.data.main.enabled;
    feishuForm.personal_enabled = f.data.personal.enabled;
    feishuForm.strategy_enabled = f.data.strategy.enabled;
  } else {
    messageError.value = `${f.message}（${f.code}）`;
  }
  if (e.ok) {
    email.value = e.data;
    emailForm.enabled = e.data.enabled;
    emailForm.smtp_host = e.data.smtp_host ?? "";
    emailForm.smtp_port = e.data.smtp_port ?? 465;
    emailForm.smtp_secure = e.data.smtp_secure;
    emailForm.smtp_user = e.data.smtp_user ?? "";
    emailForm.from_address = e.data.from_address ?? "";
    emailForm.recipients = (e.data.recipients ?? []).join(", ");
  } else {
    messageError.value = `${e.message}（${e.code}）`;
  }
}

const EMAIL_STATUS_LABEL: Record<string, string> = {
  pending: "待发送", sending: "发送中", sent: "已发送", failed: "失败", cancelled: "已作废",
};

const subscriptionRows = computed(() => (feishu.value?.available ?? []).map((option) => {
  const emailOption = (email.value?.available ?? []).find((item) => item.code === option.code);
  return {
    code: option.code,
    name: option.name,
    conclusionSupported: option.conclusion_supported,
    feishu: option.subscribed,
    email: emailOption?.subscribed ?? false,
    feishuAlert: option.alert,
    emailAlert: emailOption?.alert ?? false,
  };
}));

async function loadEmailDeliveries(): Promise<void> {
  const result = await apiClient.get<{ items: EmailDelivery[]; next_cursor: string | null }>(
    "/api/settings/messages/email/deliveries?limit=10");
  if (result.ok) emailDeliveries.value = result.data.items;
}

/** 订阅开关：只提交这一次变化，服务端按通道单独处理，旧码原样保留。 */
async function toggleSubscription(
  channel: "feishu" | "email",
  option: { code: string; name: string; subscribed: boolean },
  event: "conclusion" | "alert" = "conclusion",
): Promise<void> {
  subscriptionBusy.value = true;
  messageError.value = null;
  messageNotice.value = null;
  const body = option.subscribed
    ? { channel, event, remove: [option.code] }
    : { channel, event, add: [option.code] };
  const result = await apiClient.patch<{ added: string[]; removed: string[] }>(
    "/api/settings/messages/subscriptions", body);
  subscriptionBusy.value = false;
  if (!result.ok) { messageError.value = `${result.message}（${result.code}）`; return; }
  await loadMessages();
  const what = event === "alert" ? "失败与缺口告警" : "任务结论";
  messageNotice.value = option.subscribed
    ? `已取消 ${what}订阅 ${option.name}（该通道里这类待发记录同时作废）`
    : `已订阅 ${what} ${option.name}：下次触发会按当前通道发送`;
}

async function queueTestEmail(): Promise<void> {
  subscriptionBusy.value = true;
  messageError.value = null;
  messageNotice.value = null;
  const result = await apiClient.post<EmailDelivery>("/api/settings/messages/email/test");
  subscriptionBusy.value = false;
  if (!result.ok) { messageError.value = `${result.message}（${result.code}）`; return; }
  await loadEmailDeliveries();
  // 工作器未启动时这封测试邮件会停在待发送，如实说明，不假装已发出
  messageNotice.value = result.data.status === "sent"
    ? "测试邮件已发送"
    : `测试邮件已入队（${EMAIL_STATUS_LABEL[result.data.status] ?? result.data.status}）：发送需要通知工作器在运行（WORKBENCH_NOTIFY_WORKER=1）`;
}

async function retryEmail(id: string): Promise<void> {
  subscriptionBusy.value = true;
  messageError.value = null;
  messageNotice.value = null;
  const result = await apiClient.post<EmailDelivery>(`/api/settings/messages/email/deliveries/${id}/retry`);
  subscriptionBusy.value = false;
  if (!result.ok) { messageError.value = `${result.message}（${result.code}）`; return; }
  await loadEmailDeliveries();
  messageNotice.value = "已重置为待发送，工作器运行时会重新尝试";
}

async function saveFeishu(): Promise<void> {
  messageBusy.value = true;
  messageError.value = null;
  messageNotice.value = null;
  // 只提交改动过的字段：没改的不发，服务端也保留原值
  const patch: Record<string, unknown> = {};
  if (feishu.value) {
    if (feishuForm.enabled !== feishu.value.main.enabled) patch.enabled = feishuForm.enabled;
    if (feishuForm.personal_enabled !== feishu.value.personal.enabled) patch.personal_enabled = feishuForm.personal_enabled;
    if (feishuForm.strategy_enabled !== feishu.value.strategy.enabled) patch.strategy_enabled = feishuForm.strategy_enabled;
    patch.base_revision = feishu.value.main.revision;
  }
  if (feishuForm.webhook) patch.webhook = feishuForm.webhook;
  if (feishuForm.sign_secret) patch.sign_secret = feishuForm.sign_secret;
  const result = await apiClient.patch<FeishuSettings>("/api/settings/messages/feishu", patch);
  messageBusy.value = false;
  if (!result.ok) { messageError.value = `${result.message}（${result.code}）`; return; }
  feishu.value = result.data;
  feishuForm.webhook = "";
  feishuForm.sign_secret = "";
  messageNotice.value = "飞书设置已保存（密钥只写不回显）";
}

async function saveEmail(): Promise<void> {
  messageBusy.value = true;
  messageError.value = null;
  messageNotice.value = null;
  // 只提交改动过的字段：换授权码时不会顺手把主机/端口/收件人写回去
  const patch: Record<string, unknown> = {};
  if (email.value) {
    if (emailForm.enabled !== email.value.enabled) patch.enabled = emailForm.enabled;
    if (emailForm.smtp_host !== (email.value.smtp_host ?? "")) patch.smtp_host = emailForm.smtp_host;
    if (Number(emailForm.smtp_port) !== (email.value.smtp_port ?? 0)) patch.smtp_port = Number(emailForm.smtp_port);
    if (emailForm.smtp_secure !== email.value.smtp_secure) patch.smtp_secure = emailForm.smtp_secure;
    if (emailForm.smtp_user !== (email.value.smtp_user ?? "")) patch.smtp_user = emailForm.smtp_user;
    if (emailForm.from_address !== (email.value.from_address ?? "")) patch.from_address = emailForm.from_address;
    const recipients = emailForm.recipients.split(",").map((item) => item.trim()).filter(Boolean);
    if (recipients.join(",") !== (email.value.recipients ?? []).join(",")) patch.recipients = recipients;
    patch.base_revision = email.value.revision;
  }
  if (emailForm.smtp_password) patch.smtp_password = emailForm.smtp_password;
  const result = await apiClient.patch<EmailSettings>("/api/settings/messages/email", patch);
  messageBusy.value = false;
  if (!result.ok) { messageError.value = `${result.message}（${result.code}）`; return; }
  email.value = result.data;
  emailForm.smtp_password = "";
  messageNotice.value = "邮件设置已保存（密码只写不回显）";
}

const SUBSCRIPTION_LABEL: Record<string, string> = {
  mapped: "已对应新任务",
  candidate: "待人工确认",
  paused: "未映射 · 暂停",
};

async function saveHithink(): Promise<void> {
  hithinkSaving.value = true;
  hithinkNotice.value = null;
  const result = await apiClient.patch<{ hithink_api_key_configured: boolean; updated_at: string }>(
    "/api/system/settings",
    { hithink_api_key: hithink.api_key },
  );
  hithinkSaving.value = false;
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    return;
  }
  hithink.api_key = "";
  hithink.configured = result.data.hithink_api_key_configured;
  hithink.updated_at = result.data.updated_at;
  hithinkNotice.value = hithink.configured ? "扶摇 Key 已保存" : "扶摇 Key 已清空";
}

function switchTab(next: "models" | "market-data" | "messages"): void {
  tab.value = next;
  void router.replace({ query: { tab: next } });
}

onMounted(async () => {
  await reload();
  await loadHithink();
  await loadMessages();
  await loadEmailDeliveries();
  loading.value = false;
});

function resetProviderForm(): void {
  providerForm.provider_key = "";
  providerForm.name = "";
  providerForm.api_protocol = "openai-completions";
  providerForm.base_url = "";
  providerForm.api_key = "";
  editingProvider.value = null;
  showProviderForm.value = false;
}

/** 左栏「添加厂商」：右区切到空白厂商表单，不动已有厂商。 */
function startCreateProvider(): void {
  resetProviderForm();
  selectedProviderId.value = null;
  showProviderForm.value = true;
}

async function lookupCapability(): Promise<void> {
  const provider = providers.value.find((item) => item.id === modelForm.provider_id);
  if (!modelForm.model_key.trim()) {
    capability.value = null;
    return;
  }
  const query = `provider_key=${encodeURIComponent(provider?.provider_key ?? "")}&model_key=${encodeURIComponent(modelForm.model_key)}`;
  const result = await apiClient.get<Capability>(`/api/llm/model-capabilities?${query}`);
  if (!result.ok) return;
  capability.value = result.data;
  // 只在该型号有已核官方上限、且用户未手动改过时给建议值，绝不覆盖手填值。
  if (result.data.matched && result.data.verified && !manualEdited.value) {
    if (result.data.context_window) modelForm.context_window = result.data.context_window;
    if (result.data.max_tokens) modelForm.max_tokens = result.data.max_tokens;
    autoFilled.value = true;
    return;
  }
  // 未收录或未核：清掉上一型号自动带出的数值，避免被误当成推荐值。
  if (autoFilled.value && !manualEdited.value) {
    modelForm.context_window = "" as unknown as number;
    modelForm.max_tokens = "" as unknown as number;
    autoFilled.value = false;
  }
}

function markManual(): void {
  manualEdited.value = true;
  autoFilled.value = false;
}

function openModelForm(providerId?: string): void {
  modelForm.provider_id = providerId ?? providers.value[0]?.id ?? "";
  modelForm.model_key = "";
  modelForm.name = "";
  Object.assign(modelForm, modelDefaults);
  capability.value = null;
  manualEdited.value = false;
  autoFilled.value = false;
  showModelForm.value = true;
  modelPanel.value?.scrollIntoView({ behavior: "smooth", block: "start" });
}

function startEdit(provider: LlmProvider): void {
  providerForm.provider_key = provider.provider_key;
  providerForm.name = provider.name;
  providerForm.api_protocol = provider.api_protocol;
  providerForm.base_url = provider.base_url;
  providerForm.api_key = "";
  editingProvider.value = provider.id;
  selectedProviderId.value = provider.id;
  showProviderForm.value = true;
  providerPanel.value?.scrollIntoView({ behavior: "smooth", block: "start" });
}

async function saveProvider(): Promise<void> {
  notice.value = null;
  error.value = null;
  const wasEditing = !!editingProvider.value;
  let createdId: string | null = null;
  let result;
  if (editingProvider.value) {
    const patch: Record<string, unknown> = {
      name: providerForm.name,
      api_protocol: providerForm.api_protocol,
      base_url: providerForm.base_url,
    };
    if (providerForm.api_key.trim()) patch.api_key = providerForm.api_key;
    result = await apiClient.patch<LlmConfigResponse>(`/api/llm/providers/${editingProvider.value}`, patch);
  } else {
    result = await apiClient.post<LlmConfigResponse & { id: string }>("/api/llm/providers", {
      provider_key: providerForm.provider_key,
      name: providerForm.name,
      api_protocol: providerForm.api_protocol,
      base_url: providerForm.base_url,
      api_key: providerForm.api_key || null,
    });
    if (result.ok) createdId = (result.data as { id?: string }).id ?? null;
  }
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    return;
  }
  const keepId = createdId ?? editingProvider.value;
  resetProviderForm();
  await reload(wasEditing ? "厂商已更新，密钥未变" : "厂商已添加");
  if (keepId) selectedProviderId.value = keepId;
  if (!wasEditing) openModelForm(createdId ?? providers.value[providers.value.length - 1]?.id);
}

async function removeProvider(id: string): Promise<void> {
  const result = await apiClient.delete<LlmConfigResponse>(`/api/llm/providers/${id}`);
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    return;
  }
  await reload("厂商已删除");
}

async function saveModel(): Promise<void> {
  notice.value = null;
  error.value = null;
  if (!modelForm.provider_id) {
    error.value = "请先选择厂商";
    return;
  }
  const contextWindow = Number(modelForm.context_window);
  const maxTokens = Number(modelForm.max_tokens);
  if (!Number.isInteger(contextWindow) || contextWindow <= 0 || !Number.isInteger(maxTokens) || maxTokens <= 0) {
    error.value = "上下文窗口与最大输出必须填写正整数（未收录型号请按供应商文档手填）";
    return;
  }
  const result = await apiClient.post<LlmConfigResponse>(
    `/api/llm/providers/${modelForm.provider_id}/models`,
    {
      model_key: modelForm.model_key,
      name: modelForm.name,
      input_modalities: ["text"],
      context_window: Number(modelForm.context_window),
      max_tokens: Number(modelForm.max_tokens),
    },
  );
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    return;
  }
  showModelForm.value = false;
  await reload("模型已添加，点「激活」设为当前模型");
}

async function activate(id: string): Promise<void> {
  const result = await apiClient.post<LlmConfigResponse>(`/api/llm/models/${id}/activate`);
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    return;
  }
  await reload("已激活为当前模型");
}

async function probe(id: string): Promise<void> {
  if (probing.value[id]) return; // 单行去重：点击后未返回前不重复发请求
  probing.value = { ...probing.value, [id]: true };
  const result = await apiClient.post<ProbeResult>(`/api/llm/models/${id}/probe`);
  probing.value = { ...probing.value, [id]: false };
  if (!result.ok) {
    probeResults.value = {
      ...probeResults.value,
      [id]: { ok: false, status: "error", elapsed_ms: 0, checked_at: new Date().toISOString() },
    };
    error.value = `拨测未执行：${result.message}`;
    return;
  }
  probeResults.value = { ...probeResults.value, [id]: result.data };
}

async function removeModel(id: string): Promise<void> {
  const result = await apiClient.delete<LlmConfigResponse>(`/api/llm/models/${id}`);
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    return;
  }
  await reload("模型已删除");
}
</script>

<template>
  <div class="settings">
    <header class="page-head">
      <div>
        <h1 class="page-title">设置</h1>
        <p class="card-sub">管理模型与行情数据源；保存后只在本实例生效，不会同步到其它实例。</p>
      </div>
      <nav class="tabs" aria-label="设置分区">
        <button class="tab" :class="{ active: tab === 'models' }" @click="switchTab('models')">模型</button>
        <button class="tab" :class="{ active: tab === 'market-data' }" @click="switchTab('market-data')">行情数据源</button>
        <button class="tab" :class="{ active: tab === 'messages' }" @click="switchTab('messages')">消息设置</button>
      </nav>
    </header>

    <div v-if="instance" class="instance-bar">
      <span class="pill" :class="instance.can_write ? 'ok' : 'warn'">
        {{ instance.can_write ? "可写" : "只读" }}
      </span>
      <span class="inline-hint">
        实例 <strong>{{ instance.database }}</strong> · 模式 {{ MODE_LABEL[instance.mode ?? 'readonly'] }} ·
        <template v-if="(instance.mode ?? 'readonly') === 'takeover'">
          正式目标 {{ instance.takeover_declared ?? "未声明" }} · {{ instance.takeover_confirmed ? "已确认接管" : "未确认接管" }}
        </template>
        · 写入{{ instance.write_enabled ? "已开启" : "已关闭" }}
      </span>
      <span v-if="!instance.can_write && instance.write_reason" class="inline-hint">{{ instance.write_reason }}</span>
    </div>

    <div v-if="notice" class="banner ok">{{ notice }}</div>
    <div v-if="error && config" class="banner bad">{{ error }}</div>

    <div v-if="loading" class="card empty-box">正在读取配置…</div>
    <div v-else-if="error && !config" class="card">
      <h2>读取失败</h2>
      <p class="card-sub">{{ error }}</p>
    </div>

    <template v-else-if="tab === 'models'">
      <section class="llm-settings card">
        <div class="card-head">
          <h2>模型</h2>
          <span class="pill" :class="activeModel ? 'ok' : 'warn'">
            <template v-if="activeModel">当前模型 {{ activeModel.model.name }} · {{ activeProviderName }}</template>
            <template v-else>还没有激活模型</template>
          </span>
          <span v-if="activeModel" class="pill">
            上下文 {{ activeModel.model.context_window.toLocaleString("zh-CN") }} / 输出 {{ activeModel.model.max_tokens.toLocaleString("zh-CN") }}
          </span>
          <div class="head-actions">
            <button v-if="canWrite" class="btn ghost" type="button" @click="startCreateProvider">添加厂商</button>
            <button v-if="canWrite" class="btn primary" type="button" :disabled="!hasProvider" @click="openModelForm(selectedProviderId ?? undefined)">
              添加模型
            </button>
          </div>
        </div>
        <p class="card-sub">先在左栏选厂商，右区改它的协议、地址与密钥，再给它加模型并激活。密钥保存后只显示「已配置」，不回显。</p>

        <div class="llm-layout">
          <aside class="llm-rail">
            <button
              v-for="provider in providers"
              :key="provider.id"
              type="button"
              class="llm-rail-item"
              :class="{ active: provider.id === selectedProviderId }"
              @click="selectedProviderId = provider.id; showProviderForm = false"
            >
              <strong>{{ provider.name }}</strong>
              <span class="llm-rail-meta">
                {{ provider.provider_key }} · {{ provider.models.length }} 个模型
              </span>
              <span class="llm-rail-meta">
                {{ provider.api_key_configured ? "密钥已配置" : "密钥未配置" }}
                <template v-if="activeModel?.provider.id === provider.id"> · 当前</template>
              </span>
            </button>
            <p v-if="!providers.length" class="empty-box">还没有厂商。先点「添加厂商」，再给它加模型。</p>
          </aside>

          <div class="llm-main">
            <div v-if="!selectedProvider && !showProviderForm" class="empty-box">从左栏选一个厂商，或添加新厂商。</div>

            <form v-if="showProviderForm && canWrite" ref="providerPanel" class="provider-form" @submit.prevent="saveProvider">
              <div class="card-head">
                <h3>{{ editingProvider ? "编辑厂商" : "新增厂商" }}</h3>
              </div>
              <div class="form-grid">
                <label class="field">
                  <span>厂商标识</span>
                  <UiInput v-model="providerForm.provider_key" class="control" placeholder="小写字母、数字、._-" :disabled="!!editingProvider" required />
                </label>
                <label class="field">
                  <span>显示名称</span>
                  <UiInput v-model="providerForm.name" class="control" placeholder="如 智谱 GLM" required />
                </label>
                <label class="field">
                  <span>接口协议</span>
                  <UiSelect v-model="providerForm.api_protocol" class="control"
              :options="(config?.protocols ?? []).map(value => ({ value, label: value }))" />
                </label>
                <label class="field">
                  <span>Base URL</span>
                  <UiInput v-model="providerForm.base_url" class="control" placeholder="https://…" required />
                </label>
                <label class="field">
                  <span>API Key</span>
                  <UiInput
                    v-model="providerForm.api_key"
                    class="control"
                    type="password"
                    autocomplete="new-password"
                    :placeholder="editingProvider ? '留空表示保留原密钥' : 'sk-…'"
                  />
                </label>
              </div>
              <div class="form-actions">
                <button class="btn primary" type="submit">保存厂商</button>
                <button class="btn ghost" type="button" @click="resetProviderForm">取消</button>
              </div>
            </form>

            <template v-if="selectedProvider">
              <div ref="providerPanel" class="item">
                <div class="item-head">
                  <strong>{{ selectedProvider.name }}</strong>
                  <code class="chip">{{ selectedProvider.provider_key }}</code>
                  <span class="pill">{{ selectedProvider.api_protocol }}</span>
                  <span class="pill" :class="selectedProvider.api_key_configured ? 'ok' : 'bad'">
                    密钥{{ selectedProvider.api_key_configured ? "已配置" : "未配置" }}
                  </span>
                  <div class="item-actions">
                    <button v-if="canWrite" class="btn ghost" type="button" @click="startEdit(selectedProvider)">编辑</button>
                    <UiConfirmAction v-if="canWrite" label="删除" :title="`删除模型厂商「${selectedProvider.name}」？`" description="此操作会移除厂商配置。若当前启用的模型属于该厂商，请先切换模型。" @confirm="removeProvider(selectedProvider.id)" />
                  </div>
                </div>
                <p class="item-meta">{{ selectedProvider.base_url }} · {{ selectedProvider.models.length }} 个模型</p>
              </div>

              <form v-if="showModelForm && canWrite" ref="modelPanel" class="model-form" @submit.prevent="saveModel">
                <div class="form-grid">
                  <label class="field">
                    <span>所属厂商</span>
                    <UiSelect v-model="modelForm.provider_id" class="control" required
              :options="providers.map(p => ({ value: p.id, label: `${p.name}（${p.provider_key}）` }))" />
                  </label>
                  <label class="field">
                    <span>模型 ID（供应商侧）</span>
                    <UiInput v-model="modelForm.model_key" class="control" placeholder="如 glm-5.4" required @blur="lookupCapability" />
                  </label>
                  <label class="field">
                    <span>显示名称</span>
                    <UiInput v-model="modelForm.name" class="control" placeholder="如 GLM-5.4" required />
                  </label>
                  <label class="field">
                    <span>上下文窗口上限（token）</span>
                    <UiInput v-model.number="modelForm.context_window" class="control" type="number" min="1" @input="markManual" />
                  </label>
                  <label class="field">
                    <span>最大输出上限（token）</span>
                    <UiInput v-model.number="modelForm.max_tokens" class="control" type="number" min="1" @input="markManual" />
                  </label>
                </div>
                <p v-if="capability" class="capability-note">
                  <span class="pill" :class="capability.matched && capability.verified ? 'ok' : 'warn'">
                    {{ capability.matched ? (capability.verified ? "已核官方口径" : "部分已核") : "未收录" }}
                  </span>
                  <span v-if="capability.matched && capability.context_window">上下文 {{ capability.context_window.toLocaleString("zh-CN") }}</span>
                  <span v-if="capability.matched && capability.max_tokens">输出 {{ capability.max_tokens.toLocaleString("zh-CN") }}</span>
                  <span v-if="capability.source">来源 {{ capability.source }}</span>
                  <span v-if="capability.note">{{ capability.note }}</span>
                  <span v-if="manualEdited">已手填，保存以手填值为准</span>
                </p>
                <div class="form-actions">
                  <button class="btn primary" type="submit">保存模型</button>
                  <button class="btn ghost" type="button" @click="showModelForm = false">取消</button>
                </div>
              </form>

              <h3 class="llm-sub">所属模型</h3>
              <p v-if="!providerModels.length" class="empty-box">这个厂商还没有模型。点页头「添加模型」。</p>
              <div v-else class="table-scroll" role="region" aria-label="所属模型" tabindex="0"><table class="table">
                <thead>
                  <tr><th>模型</th><th>模型 ID</th><th>上下文 / 输出</th><th>状态</th><th></th></tr>
                </thead>
                <tbody>
                  <tr v-for="model in providerModels" :key="model.id">
                    <td>{{ model.name }}</td>
                    <td><code class="chip">{{ model.model_key }}</code></td>
                    <td class="inline-hint">{{ model.context_window }} / {{ model.max_tokens }}</td>
                    <td>
                      <span v-if="model.id === activeModelId" class="pill ok">当前模型</span>
                      <span v-else class="pill">{{ model.enabled ? "已启用" : "已停用" }}</span>
                    </td>
                    <td class="row-actions">
                      <button class="btn ghost" type="button" :disabled="probing[model.id]" @click="probe(model.id)">
                        {{ probing[model.id] ? "测试中…" : "测试连接" }}
                      </button>
                      <span
                        v-if="probeResults[model.id]"
                        class="pill"
                        :class="probeResults[model.id]?.ok ? 'ok' : 'bad'"
                      >
                        {{ PROBE_TEXT[probeResults[model.id]?.status ?? 'error'] ?? '调用失败' }}
                        <template v-if="probeResults[model.id]?.elapsed_ms">· {{ probeResults[model.id]?.elapsed_ms }}ms</template>
                      </span>
                      <button v-if="canWrite && model.id !== activeModelId" class="btn ghost" type="button" @click="activate(model.id)">激活</button>
                      <UiConfirmAction v-if="canWrite && model.id !== activeModelId" label="删除" :title="`删除模型「${model.name}」？`" description="删除后，该模型将不再出现在模型配置列表中。" @confirm="removeModel(model.id)" />
                    </td>
                  </tr>
                </tbody>
              </table></div>
            </template>
          </div>
        </div>
      </section>
    </template>

    <template v-else-if="tab === 'market-data'">
      <section class="card">
        <div class="card-head">
          <h2>行情数据源 · 扶摇</h2>
          <span class="pill" :class="hithink.configured ? 'ok' : 'bad'">
            密钥{{ hithink.configured ? "已配置" : "未配置" }}
          </span>
        </div>
        <p class="card-sub">
          采集接口（日线、快照、财报等）使用这把 Key。保存后只显示配置状态，不回显密钥内容；清空并保存即移除。
        </p>
        <form class="form" @submit.prevent="saveHithink">
          <div class="form-grid">
            <label class="field">
              <span>扶摇 API Key</span>
              <UiInput
                v-model="hithink.api_key"
                type="password"
                autocomplete="new-password"
                placeholder="粘贴你的 Key；留空保存即清空"
                :disabled="!canWrite || hithinkSaving"
              />
            </label>
          </div>
          <div class="form-actions">
            <button class="btn primary" type="submit" :disabled="!canWrite || hithinkSaving">保存</button>
            <span v-if="hithinkNotice" class="pill ok">{{ hithinkNotice }}</span>
            <span v-if="!canWrite" class="inline-hint">当前实例不可写，保存会被拒绝。</span>
          </div>
        </form>
        <p v-if="hithink.configured && hithink.updated_at" class="item-meta">最近更新 {{ hithink.updated_at }}</p>
      </section>
    </template>

    <template v-else>
      <div v-if="messageNotice" class="banner ok">{{ messageNotice }}</div>
      <div v-if="messageError" class="banner bad">{{ messageError }}</div>

      <section class="card">
        <div class="card-head">
          <h2>飞书消息</h2>
          <span class="pill" :class="feishu?.main.configured ? 'ok' : 'bad'">
            {{ feishu?.main.configured ? "Webhook 已配置" : "未配置" }}
          </span>
          <span v-if="feishu" class="pill">v{{ feishu.main.revision }}</span>
        </div>
        <p class="card-sub">
          沿用数据库里已有的飞书通道；Webhook 与签名密钥只写不回显，留空保存表示保持原值。旧订阅保留为历史，未核实的任务不会被发送。
        </p>
        <form class="form" @submit.prevent="saveFeishu">
          <label class="check-line">
            <UiCheckbox v-model="feishuForm.enabled" :disabled="!canWrite" />
            启用主通道
          </label>
          <div class="form-grid">
            <label class="field">
              <span>Webhook（留空保留原值）</span>
              <UiInput v-model="feishuForm.webhook" type="password" autocomplete="new-password" :disabled="!canWrite" />
            </label>
            <label class="field">
              <span>签名密钥（留空保留原值）</span>
              <UiInput v-model="feishuForm.sign_secret" type="password" autocomplete="new-password" :disabled="!canWrite" />
            </label>
          </div>
          <div class="form-actions">
            <button class="btn primary" type="submit" :disabled="!canWrite || messageBusy">保存飞书设置</button>
            <span v-if="!canWrite" class="inline-hint">当前实例不可写，保存会被拒绝。</span>
          </div>
        </form>
        <p v-if="feishu" class="item-meta">
          个人通道 {{ feishu.personal.enabled ? "开" : "关" }} · 策略通道 {{ feishu.strategy.enabled ? "开" : "关" }} ·
          最近更新 {{ feishu.main.updated_at }}
        </p>
      </section>

      <section class="card">
        <div class="card-head">
          <h2>邮件通知</h2>
          <span class="pill" :class="email?.configured ? 'ok' : 'bad'">
            {{ email?.configured ? "SMTP 密码已配置" : "未配置密码" }}
          </span>
          <span v-if="email" class="pill">v{{ email.revision }}</span>
        </div>
        <p class="card-sub">SMTP 密码只写不回显；收件人用英文逗号分隔。保存不会发送任何测试邮件。</p>
        <form class="form" @submit.prevent="saveEmail">
          <label class="check-line">
            <UiCheckbox v-model="emailForm.enabled" :disabled="!canWrite" />
            启用邮件通知
          </label>
          <div class="form-grid">
            <label class="field"><span>SMTP 主机</span>
              <UiInput v-model="emailForm.smtp_host" :disabled="!canWrite" />
            </label>
            <label class="field"><span>端口</span>
              <UiInput v-model.number="emailForm.smtp_port" type="number" :disabled="!canWrite" />
            </label>
            <label class="field"><span>账号</span>
              <UiInput v-model="emailForm.smtp_user" :disabled="!canWrite" />
            </label>
            <label class="field"><span>密码（留空保留原值）</span>
              <UiInput v-model="emailForm.smtp_password" type="password" autocomplete="new-password" :disabled="!canWrite" />
            </label>
            <label class="field"><span>发件人</span>
              <UiInput v-model="emailForm.from_address" :disabled="!canWrite" />
            </label>
            <label class="field"><span>收件人（逗号分隔）</span>
              <UiInput v-model="emailForm.recipients" :disabled="!canWrite" />
            </label>
          </div>
          <label class="check-line">
            <UiCheckbox v-model="emailForm.smtp_secure" :disabled="!canWrite" />
            使用 TLS/SSL
          </label>
          <div class="form-actions">
            <button class="btn primary" type="submit" :disabled="!canWrite || messageBusy">保存邮件设置</button>
          </div>
        </form>
        <div class="item-meta sub-block">
          <p class="card-sub">
            测试邮件只入队一封，不直接发送；真正发出需要通知工作器在运行。订阅哪个任务，就只在那个任务产出结论后发。
          </p>
          <div class="form-actions">
            <button class="btn ghost" type="button" :disabled="!canWrite || subscriptionBusy" @click="queueTestEmail">入队测试邮件</button>
            <button class="btn ghost" type="button" @click="loadEmailDeliveries">刷新投递记录</button>
          </div>
          <div v-if="emailDeliveries.length" class="table-scroll" role="region" aria-label="邮件投递" tabindex="0"><table class="table">
            <thead><tr><th>入队时间</th><th>任务</th><th>类型</th><th>状态</th><th>尝试</th><th>说明</th><th></th></tr></thead>
            <tbody>
              <tr v-for="row in emailDeliveries" :key="row.id">
                <td class="inline-hint">{{ row.created_at.slice(5, 16) }}</td>
                <td>{{ row.task_code ?? "—" }}</td>
                <td>{{ row.kind === "test" ? "测试" : "结论" }}</td>
                <td>
                  <span class="pill" :class="row.status === 'sent' ? 'ok' : row.status === 'failed' ? 'bad' : ''">
                    {{ EMAIL_STATUS_LABEL[row.status] ?? row.status }}
                  </span>
                </td>
                <td class="inline-hint">{{ row.attempts }}</td>
                <td class="inline-hint">{{ row.error ?? (row.sent_at ? `发送于 ${row.sent_at.slice(5, 16)}` : "—") }}</td>
                <td class="row-actions">
                  <button v-if="canWrite && row.status === 'failed'" class="btn ghost" type="button" :disabled="subscriptionBusy" @click="retryEmail(row.id)">重试</button>
                </td>
              </tr>
            </tbody>
          </table></div>
          <p v-else class="inline-hint">还没有邮件投递记录。</p>
        </div>
      </section>

      <section class="card">
        <div class="card-head">
          <h2>新任务订阅</h2>
          <span class="pill">{{ subscriptionRows.filter((row) => row.feishu || row.email).length }} 项已订阅</span>
        </div>
        <p class="card-sub">
          「结论」只对会产出结论的任务开放：任务跑出正式产物后按通道发送。
          「告警」是独立事件：任务失败或带缺口时发送，和结论互不替代；没订告警就不会收到失败通知。
          取消勾选会作废该通道里这类待发记录。
        </p>
        <div class="table-scroll" role="region" aria-label="任务订阅" tabindex="0"><table class="table">
          <thead>
            <tr>
              <th>任务</th><th>任务码</th>
              <th>结论 · 飞书</th><th>结论 · 邮件</th>
              <th>告警 · 飞书</th><th>告警 · 邮件</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in subscriptionRows" :key="row.code">
              <td>{{ row.name }}</td>
              <td><code class="chip">{{ row.code }}</code></td>
              <td>
                <span v-if="!row.conclusionSupported" class="inline-hint">无结论事件</span>
                <UiCheckbox
                  v-else
                  :aria-label="row.name + ' 飞书结论'" :model-value="row.feishu"
                  :disabled="!canWrite || subscriptionBusy"
                  @update:model-value="toggleSubscription('feishu', { code: row.code, name: row.name, subscribed: row.feishu }, 'conclusion')"
                />
              </td>
              <td>
                <span v-if="!row.conclusionSupported" class="inline-hint">无结论事件</span>
                <UiCheckbox
                  v-else
                  :aria-label="row.name + ' 邮件结论'" :model-value="row.email"
                  :disabled="!canWrite || subscriptionBusy"
                  @update:model-value="toggleSubscription('email', { code: row.code, name: row.name, subscribed: row.email }, 'conclusion')"
                />
              </td>
              <td>
                <UiCheckbox
                  :aria-label="row.name + ' 飞书告警'" :model-value="row.feishuAlert"
                  :disabled="!canWrite || subscriptionBusy"
                  @update:model-value="toggleSubscription('feishu', { code: row.code, name: row.name, subscribed: row.feishuAlert }, 'alert')"
                />
              </td>
              <td>
                <UiCheckbox
                  :aria-label="row.name + ' 邮件告警'" :model-value="row.emailAlert"
                  :disabled="!canWrite || subscriptionBusy"
                  @update:model-value="toggleSubscription('email', { code: row.code, name: row.name, subscribed: row.emailAlert }, 'alert')"
                />
              </td>
            </tr>
          </tbody>
        </table></div>
      </section>

      <section class="card">
        <div class="card-head">
          <h2>订阅迁移状态</h2>
          <span class="pill">旧订阅保留</span>
        </div>
        <p class="card-sub">只有已核实一一对应的新任务才会迁移；其余标未映射或待人工确认，不会自动发送。</p>
        <div class="table-scroll" role="region" aria-label="订阅迁移" tabindex="0"><table class="table">
          <thead><tr><th>通道</th><th>旧任务码</th><th>状态</th><th>新任务码 / 说明</th></tr></thead>
          <tbody>
            <tr v-for="item in feishu?.subscriptions ?? []" :key="'f-' + item.old_code">
              <td>飞书</td><td>{{ item.old_code }}</td>
              <td><span class="pill" :class="item.status === 'mapped' ? 'ok' : item.status === 'candidate' ? 'warn' : ''">{{ SUBSCRIPTION_LABEL[item.status] }}</span></td>
              <td>{{ item.new_code ?? "—" }}{{ item.note ? " · " + item.note : "" }}</td>
            </tr>
            <tr v-for="item in email?.subscriptions ?? []" :key="'e-' + item.old_code">
              <td>邮件</td><td>{{ item.old_code }}</td>
              <td><span class="pill" :class="item.status === 'mapped' ? 'ok' : item.status === 'candidate' ? 'warn' : ''">{{ SUBSCRIPTION_LABEL[item.status] }}</span></td>
              <td>{{ item.new_code ?? "—" }}{{ item.note ? " · " + item.note : "" }}</td>
            </tr>
          </tbody>
        </table></div>
      </section>
    </template>
  </div>
</template>

<style scoped>
@media(max-width:560px) {
  .page-head { flex-direction:column;align-items:flex-start }
  .head-actions { margin-left:0;width:100% }
}
@media(max-width:900px) {
  .settings-grid { grid-template-columns:1fr }
}
@media(max-width:760px) {
  .llm-layout { grid-template-columns:1fr }
  .llm-rail { border-right:none;border-bottom:1px solid var(--line);padding:0 0 10px }
  .llm-main { padding:12px 0 0 }
}
.sub-block { margin-top:12px;padding-top:12px;border-top:1px solid var(--line) }
.settings { max-width:980px }
.page-head { display:flex;align-items:flex-end;justify-content:space-between;gap:16px;margin-bottom:12px }
.page-head h1 { font-size:22px;margin:0 0 4px }
.tabs { display:flex;gap:6px }
.tab { padding:4px 12px;border-radius:999px;font-size:13px;color:var(--ink-2);border:1px solid transparent;background:transparent;cursor:pointer;font:inherit }
.tab:hover { background:var(--hs-bg-inset) }
.tab.active { background:var(--hs-bg-surface);border:1px solid var(--line);color:var(--ink) }
.instance-bar { display:flex;align-items:center;gap:10px;flex-wrap:wrap;padding:10px 14px;border:1px solid var(--line);border-radius:12px;background:var(--hs-bg-surface);margin-bottom:16px }
.head-actions { margin-left:auto;display:flex;gap:8px }
.banner { border-radius:10px;padding:9px 12px;font-size:13px;margin-bottom:12px }
.banner.ok { background:#e9f5ee;color:#1f7a45;border:1px solid #cfe8da }
.banner.bad { background:#fbeceb;color:#b3261e;border:1px solid #f0d6d4 }
.capability-note { display:flex;gap:8px;flex-wrap:wrap;align-items:center;font-size:12px;color:var(--ink-2);background:var(--hs-bg-surface);border:1px solid var(--line);border-radius:10px;padding:8px 10px;margin:0 0 12px }
.row-actions { display:flex;gap:var(--control-gap);justify-content:flex-end }
.settings-grid { display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1.15fr);gap:16px;align-items:start }
.settings-grid>.card { min-width:0 }
.llm-layout { display:grid;grid-template-columns:200px minmax(0,1fr);gap:0;min-height:420px }
.llm-rail { padding:12px 10px 12px 0;border-right:1px solid var(--line) }
.llm-rail-item { display:grid;gap:2px;width:100%;margin-bottom:4px;padding:9px 10px;border:1px solid transparent;border-radius:10px;background:transparent;color:var(--ink);text-align:left;font:inherit;cursor:pointer }
.llm-rail-item:hover { border-color:var(--line);background:#fbf9f5 }
.llm-rail-item.active { border-color:var(--line);background:var(--hs-bg-surface) }
.llm-rail-item.active strong { color:var(--accent-ink, var(--ink)) }
.llm-rail-meta { font-size:12px;color:var(--ink-2) }
.llm-main { padding:4px 0 0 16px;min-width:0 }
.llm-main>.item { margin-top:0 }
.llm-sub { margin:14px 0 6px;font-size:14px }
.provider-form,.model-form { margin-bottom:12px }
.provider-form,.model-form { margin-bottom:12px }
</style>
