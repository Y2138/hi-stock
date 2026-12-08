<script setup lang="ts">
import UiCheckbox from "../components/forms/UiCheckbox.vue";
import UiInput from "../components/forms/UiInput.vue";
import { resolveNames, namedText } from "../utils/instrument-names";
import UiSelect from "../components/forms/UiSelect.vue";
// 03 · 全局记忆：按主题/状态/来源查看正式复盘产生的记忆；归档建议由系统提出，用户执行。
// 只读列表 + 归档动作；归档后不再注入，历史产物不回改。
import { computed, onMounted, ref } from "vue";
import { apiClient } from "../api/client";
import type { InstanceInfo } from "../api/types";

type MemoryStatus = "active" | "review_required" | "superseded" | "deprecated";

interface Memory {
  id: string;
  title: string;
  category: string;
  summary: string;
  content: string;
  tags: string[];
  scope: string;
  review_ref: string | null;
  refuted_by_ref: string | null;
  refutation_conflict: string | null;
  refutation_pending_ref: string | null;
  invalidation: string | null;
  applies_to: { kind?: string; indices?: string[] };
  memory_version: number;
  evidence: string;
  status: MemoryStatus;
  supersedes_id: string | null;
  last_verified_at: string;
  created_at: string;
  updated_at: string;
}

interface ArchiveCandidate {
  id: string;
  title: string;
  status: MemoryStatus;
  review_ref: string | null;
  last_verified_at: string;
  updated_at: string;
  reasons: string[];
}

interface ApplicableMemory {
  id: string;
  title: string;
  scope: string;
  content: string;
  memory_version: number;
  review_ref: string | null;
  last_verified_at: string;
  reverify_due?: boolean;
}

interface ArchiveResult { id: string; ok: boolean; status: MemoryStatus | null; error: string | null }

interface MemoryPolicy {
  validity_days: number;
  stale_days: number;
  inject_limit: number;
  pending_confirmation: boolean;
}

const STATUS_LABEL: Record<MemoryStatus, string> = {
  active: "已应用", review_required: "待核", superseded: "已被替代", deprecated: "已归档",
};

const instance = ref<InstanceInfo | null>(null);
const memories = ref<Memory[]>([]);
const candidates = ref<ArchiveCandidate[]>([]);
const injectable = ref<ApplicableMemory[]>([]);
const status = ref<string>("");
const keyword = ref("");
const selected = ref<Record<string, boolean>>({});
const reason = ref("");
const error = ref<string | null>(null);
const notice = ref<string | null>(null);
const detail = ref<Memory | null>(null);
const policy = ref<MemoryPolicy | null>(null);
const busy = ref(false);
const listLoading = ref(true), filtered = ref(false);
let request = 0;

const canWrite = computed(() => instance.value?.can_write === true);
const reverifyCount = computed(() => injectable.value.filter((item) => item.reverify_due).length);
const selectedIds = computed(() => candidates.value.map((item) => item.id).filter((id) => selected.value[id]));

function when(value: string | null): string {
  if (!value) return "—";
  return new Date(value).toLocaleString("zh-CN", { timeZone: "Asia/Shanghai", hour12: false });
}

async function load(): Promise<void> {
  const seq = ++request, filterRequested = !!(status.value || keyword.value.trim());
  listLoading.value = true;
  const params = new URLSearchParams({ limit: "100" });
  if (status.value) params.set("status", status.value);
  if (keyword.value.trim()) params.set("keyword", keyword.value.trim());
  const [list, inst, archive, applicable, policyResult] = await Promise.all([
    apiClient.get<Memory[]>(`/api/memory?${params.toString()}`),
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
    apiClient.get<ArchiveCandidate[]>("/api/memory/archive-candidates"),
    apiClient.get<ApplicableMemory[]>("/api/memory/applicable?kind=market"),
    apiClient.get<MemoryPolicy>("/api/memory/policy"),
  ]);
  if (seq !== request) return;
  listLoading.value = false; filtered.value = filterRequested; error.value = null;
  policy.value = policyResult.ok ? policyResult.data : null;
  instance.value = inst.ok ? inst.data : null;
  memories.value = list.ok ? list.data : [];
  candidates.value = archive.ok ? archive.data : [];
  injectable.value = applicable.ok ? applicable.data : [];
  void resolveNames([memories.value, candidates.value, injectable.value]);
  if (!list.ok) error.value = `${list.message}（${list.code}）`;
  const keep = new Set(candidates.value.map((item) => item.id));
  selected.value = Object.fromEntries(Object.entries(selected.value).filter(([id, checked]) => checked && keep.has(id)));
}

async function savePolicy(): Promise<void> {
  if (!policy.value) return;
  error.value = null; notice.value = null;
  busy.value = true;
  const result = await apiClient.post<MemoryPolicy>("/api/memory/policy", {
    validity_days: policy.value.validity_days,
    stale_days: policy.value.stale_days,
    inject_limit: policy.value.inject_limit,
  });
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  policy.value = result.data;
  notice.value = `记忆参数已保存（重新核验提醒 ${result.data.validity_days} 天、待核 ${result.data.stale_days} 天、单次最多 ${result.data.inject_limit} 条）`;
  await load();
}

function statusLabel(item: Memory): string {
  if (item.status === "deprecated") return STATUS_LABEL.deprecated;
  if (item.refuted_by_ref) return "已暂停引用（待归档）";
  if (item.refutation_pending_ref) return "反例待核";
  return STATUS_LABEL[item.status];
}

async function openDetail(item: Memory): Promise<void> {
  detail.value = item;
}

async function archive(): Promise<void> {
  error.value = null; notice.value = null;
  const ids = selectedIds.value;
  if (ids.length === 0) { error.value = "请先勾选要归档的条目"; return; }
  if (reason.value.trim() === "") { error.value = "归档必须写明原因"; return; }
  busy.value = true;
  const items = ids.map((id) => {
    const row = candidates.value.find((item) => item.id === id);
    return { id, expected_updated_at: row?.updated_at };
  });
  const result = await apiClient.post<{ results: ArchiveResult[] }>("/api/memory/archive", { items, reason: reason.value });
  busy.value = false;
  if (!result.ok) { error.value = `${result.message}（${result.code}）`; return; }
  const ok = result.data.results.filter((item) => item.ok).length;
  const failed = result.data.results.filter((item) => !item.ok);
  notice.value = `已归档 ${ok} 条${failed.length > 0 ? `；失败 ${failed.length} 条：${failed.map((item) => `${item.id}（${item.error}）`).join("、")}` : ""}`;
  selected.value = {};
  await load();
}

onMounted(load);
</script>

<template>
  <div class="page">
    <section class="card">
      <div class="card-head">
        <h1 class="page-title">全局记忆</h1>
        <span class="pill ok">正式复盘自动保存</span>
        <span class="inline-hint">
          当前会注入大盘任务的记忆 {{ injectable.length }} 条<template v-if="reverifyCount > 0">，其中 {{ reverifyCount }} 条建议重新核验（仍照常引用）</template>
        </span>
      </div>
      <p class="card-sub">
        只有正式复盘产生的结论、带失效条件且证据齐备的条目会自动保存并注入后续判断；演练、回放和缺证据的候选只能查看，不进入上下文。
        归档建议由系统提出，是否归档由你决定；归档后不再注入，历史产物里的引用保持原样。
      </p>
      <div class="toolbar">
        <UiInput v-model="keyword" class="control" placeholder="搜索标题、结论或正文" aria-label="搜索记忆" @keyup.enter="load" />
        <UiSelect v-model="status" class="control" aria-label="状态筛选"
              :options="[{ value: '', label: '全部状态' }, { value: 'active', label: '已应用' }, { value: 'review_required', label: '待核' }, { value: 'superseded', label: '已被替代' }, { value: 'deprecated', label: '已归档' }]" />
        <button class="btn ghost" :disabled="busy" @click="load">刷新</button>
      </div>
      <p v-if="error" class="capability-note" role="alert"><span class="pill bad">失败</span>{{ error }}</p>
      <p v-if="notice" class="capability-note" role="status"><span class="pill ok">结果</span>{{ notice }}</p>
    </section>

    <section class="card">
      <div class="card-head">
        <h2>记忆列表</h2>
        <span class="pill">{{ memories.length }}</span>
      </div>
      <div class="table-scroll" role="region" aria-label="记忆列表" tabindex="0"><table class="table">
        <thead>
          <tr><th>结论</th><th>范围</th><th>状态</th><th>版本</th><th>来源</th><th>最近核验</th><th></th></tr>
        </thead>
        <tbody>
          <tr v-for="item in memories" :key="item.id">
            <td>
              <div>{{ namedText(item.title) }}</div>
              <div class="inline-hint">{{ namedText(item.summary) }}</div>
            </td>
            <td class="inline-hint">{{ namedText(item.scope) }}</td>
            <td>
              <span class="pill" :class="item.status === 'active' && !item.refuted_by_ref ? 'ok' : 'warn'">{{ statusLabel(item) }}</span>
            </td>
            <td class="inline-hint">v{{ item.memory_version }}</td>
            <td class="inline-hint"><code class="chip">{{ item.review_ref ?? "无来源引用" }}</code></td>
            <td class="inline-hint">{{ when(item.last_verified_at) }}</td>
            <td><button class="btn ghost" @click="openDetail(item)">详情</button></td>
          </tr>
          <tr v-if="memories.length === 0"><td colspan="7" class="inline-hint"><span v-if="listLoading" role="status">正在读取记忆…</span><span v-else-if="error">读取未成功，请重试。</span><template v-else-if="filtered">没有匹配的记忆。 <button class="btn small" @click="keyword = ''; status = ''; load()">清除筛选</button></template><span v-else>还没有记忆：正式复盘产出的结论才会入库。</span></td></tr>
        </tbody>
      </table></div>
    </section>

    <section v-if="detail" class="card">
      <div class="card-head">
        <h2>{{ namedText(detail.title) }}</h2>
        <span class="pill">{{ STATUS_LABEL[detail.status] }} v{{ detail.memory_version }}</span>
        <button class="btn ghost" @click="detail = null">关闭</button>
      </div>
      <p class="card-sub">{{ namedText(detail.summary) }}</p>
      <p><strong>结论</strong>：{{ namedText(detail.content) }}</p>
      <p><strong>适用条件</strong>：{{ namedText(detail.scope) }}（范围 {{ detail.applies_to.kind ?? "未标" }}）</p>
      <p><strong>来源</strong>：<code class="chip">{{ detail.review_ref ?? "无" }}</code>；首次写入 {{ when(detail.created_at) }}，最近核验 {{ when(detail.last_verified_at) }}</p>
      <p v-if="detail.supersedes_id" class="inline-hint">替代了记忆 #{{ detail.supersedes_id }}</p>
      <p v-if="detail.invalidation"><strong>失效条件</strong>：{{ namedText(detail.invalidation) }}</p>
      <p v-if="detail.refuted_by_ref">
        <span class="pill bad">反例已核实，已暂停引用</span>
        <code class="chip">{{ detail.refuted_by_ref }}</code>
      </p>
      <p v-if="detail.refuted_by_ref" class="inline-hint">冲突：{{ detail.refutation_conflict }}。系统只暂停引用，是否归档由你在下方建议清单决定。</p>
      <p v-if="detail.refutation_pending_ref" class="inline-hint">
        <span class="pill warn">反例待核</span> <code class="chip">{{ detail.refutation_pending_ref }}</code>（未核实冲突，引用照常，建议补证或归档）
      </p>
      <pre class="evidence">{{ detail.evidence }}</pre>
    </section>

    <section v-if="policy" class="card">
      <div class="card-head">
        <h2>记忆参数</h2>
        <span class="pill" :class="policy.pending_confirmation ? 'warn' : 'ok'">
          {{ policy.pending_confirmation ? "待确认参数（默认值）" : "已确认" }}
        </span>
      </div>
      <p class="card-sub">
        重新核验提醒只用于提示该复验，到了提醒天数也不会停止引用；待核阈值决定多久未补证进入归档建议；
        单次上限决定一次任务最多注入几条。默认值未经你确认前只作初值，保存后才按你的设定执行。
      </p>
      <div class="toolbar">
        <label class="field">重新核验提醒（天）<UiInput v-model.number="policy.validity_days" type="number" min="1" class="control" /></label>
        <label class="field">待核阈值（天）<UiInput v-model.number="policy.stale_days" type="number" min="1" class="control" /></label>
        <label class="field">单次注入上限<UiInput v-model.number="policy.inject_limit" type="number" min="1" max="20" class="control" /></label>
        <button class="btn primary" :disabled="busy || !canWrite" @click="savePolicy">保存参数</button>
      </div>
    </section>

    <section class="card">
      <div class="card-head">
        <h2>归档建议</h2>
        <span class="pill warn">{{ candidates.length }}</span>
        <span class="inline-hint">由系统按过期、重复、长期未补证提出；不会自动归档</span>
      </div>
      <div class="table-scroll" role="region" aria-label="归档建议" tabindex="0"><table class="table">
        <thead>
          <tr><th></th><th>结论</th><th>状态</th><th>建议原因</th><th>最近核验</th></tr>
        </thead>
        <tbody>
          <tr v-for="item in candidates" :key="item.id">
            <td><UiCheckbox v-model="selected[item.id]" :aria-label="`选择 ${item.title}`" /></td>
            <td>{{ namedText(item.title) }}<div class="inline-hint"><code class="chip">{{ item.review_ref ?? "无来源" }}</code></div></td>
            <td class="inline-hint">{{ STATUS_LABEL[item.status] }}</td>
            <td class="inline-hint">{{ item.reasons.join("；") }}</td>
            <td class="inline-hint">{{ when(item.last_verified_at) }}</td>
          </tr>
          <tr v-if="candidates.length === 0"><td colspan="5" class="inline-hint">当前没有需要归档的条目。</td></tr>
        </tbody>
      </table></div>
      <div class="toolbar">
        <UiInput v-model="reason" class="control" placeholder="归档原因（必填，会写入该条记忆）" aria-label="归档原因" />
        <button class="btn danger" :disabled="busy || !canWrite || selectedIds.length === 0" @click="archive">
          归档选中 {{ selectedIds.length }} 条
        </button>
      </div>
      <p class="inline-hint">归档前请核对上方勾选范围；批量归档会逐条返回成功与失败对象，重试不会重复改写。</p>
    </section>
  </div>
</template>

<style scoped>
.toolbar { display:flex;gap:8px;align-items:center;margin:12px 0;flex-wrap:wrap }
.field { display:flex;align-items:center;gap:6px;font-size:12px;color:var(--hs-text-secondary) }
.evidence { white-space:pre-wrap;font-size:12px;color:#555;background:var(--hs-bg-surface-hover);border-radius:8px;padding:10px }
</style>
