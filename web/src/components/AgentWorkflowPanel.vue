<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { apiClient } from '../api/client';
import UiInput from './forms/UiInput.vue';

const props = defineProps<{ agentId: string; agentName: string; canWrite: boolean }>();
const emit = defineEmits<{ close: [] }>();
interface Revision { revision_id: string; change_summary?: string | null; revision_no: number; content: string; created_at?: string }
interface Workflow {
  effective: Revision & { source: 'inherit' | 'agent'; version_token: string; inherited_from: { revision_no: number; content: string } | null };
  versions: Revision[];
}
const path = `/api/agents/${encodeURIComponent(props.agentId)}/task-prompts/workbench_sector_analysis`;
const workflow = ref<Workflow | null>(null);
const editing = ref(false), saving = ref(false), loading = ref(false), conflict = ref(false);
const draft = ref(''), original = ref(''), error = ref(''), notice = ref('');
const summary = ref(''), resetConfirm = ref(false);
const dirty = computed(() => editing.value && (draft.value !== original.value || !!summary.value.trim()));
defineExpose({ dirty, saving, editing });
async function load() {
  loading.value = true; error.value = '';
  const result = await apiClient.get<Workflow>(path);
  loading.value = false;
  if (!result.ok) { error.value = result.message; return; }
  workflow.value = result.data;
  conflict.value = false;
  if (editing.value) notice.value = '已读取最新版本。请对照当前正文后再保存草稿。';
}
function startEdit() {
  if (!workflow.value) return;
  original.value = workflow.value.effective.content;
  summary.value = ''; resetConfirm.value = false;
  draft.value = original.value; error.value = ''; notice.value = ''; editing.value = true;
}
async function save(mode: 'custom' | 'reset_inherit') {
  if (!props.canWrite || !workflow.value || saving.value || loading.value || (mode === 'custom' && !draft.value.trim()) || conflict.value) return;
  saving.value = true; error.value = ''; notice.value = '';
  const result = await apiClient.patch<Workflow>(path, {
    mode, expected_revision_id: workflow.value.effective.version_token,
    ...(mode === 'custom' ? { content: draft.value, change_summary: summary.value.trim() } : {}),
  });
  saving.value = false;
  if (!result.ok) { conflict.value = result.code === 'AGENT_PROMPT_CONFLICT'; resetConfirm.value = false; error.value = conflict.value ? (editing.value ? '版本已更新，草稿已保留。' : '流程版本已更新，请读取最新版本后再操作。') : result.message; return; }
  workflow.value = result.data; editing.value = false; resetConfirm.value = false;
  notice.value = mode === 'reset_inherit' ? `已恢复继承，${props.agentName} 后续板块任务将使用默认流程。` : `已保存 ${props.agentName} 的板块流程。新入队的任务使用此版本。`;
}
onMounted(load);
</script>
<template>
  <section class="workflow" aria-label="板块分析任务流程">
    <p v-if="loading" role="status">正在读取任务流程…</p>
    <p v-if="error" role="alert">{{ error }} <button v-if="!workflow || conflict" type="button" class="btn small" :disabled="loading" @click="load">{{ conflict ? '读取最新版本' : '重试' }}</button></p>
    <p v-if="notice" role="status">{{ notice }}</p>
    <template v-if="workflow">
      <div class="form-actions"><strong>流程 v{{ workflow.effective.revision_no }}</strong><span class="pill">{{ workflow.effective.source === 'inherit' ? '继承任务默认流程' : '本 Agent 自定义' }}</span></div>
      <template v-if="editing">
        <label class="field"><span>流程正文</span><UiInput multiline v-model="draft" rows="14" maxlength="40000" :disabled="saving" /></label>
        <label class="field"><span>变更说明（选填）</span><UiInput v-model="summary" :disabled="saving" /></label>
        <details><summary>对照当前生效正文 · v{{ workflow.effective.revision_no }}</summary><pre>{{ workflow.effective.content }}</pre></details>
        <p class="inline-hint">保存后用于{{ agentName }}新入队的板块分析。</p>
        <div class="form-actions"><button type="button" class="btn primary" :disabled="!canWrite || !draft.trim() || !dirty || saving || loading || conflict" @click="save('custom')">{{ saving ? '保存中…' : '保存流程新版本' }}</button>
          <button type="button" class="btn" :disabled="saving || loading" @click="editing = false; conflict = false; notice = ''; error = ''">取消编辑</button></div>
      </template>
      <template v-else>
        <pre tabindex="0" aria-label="当前流程正文">{{ workflow.effective.content }}</pre>
        <details v-if="workflow.versions.length"><summary>流程版本历史（{{ workflow.versions.length }}）</summary><details v-for="version in workflow.versions" :key="version.revision_id"><summary>v{{ version.revision_no }} · {{ version.change_summary || "查看正文" }}</summary><pre>{{ version.content }}</pre></details></details>
        <details v-if="workflow.effective.source === 'agent' && workflow.effective.inherited_from"><summary>任务默认流程 · v{{ workflow.effective.inherited_from.revision_no }}</summary><pre>{{ workflow.effective.inherited_from.content }}</pre></details>
        <div v-if="resetConfirm"><p>恢复后，{{ agentName }} 新入队的板块任务将使用任务默认流程。</p><div class="form-actions"><button type="button" class="btn" :disabled="saving" @click="save('reset_inherit')">确认恢复继承</button><button type="button" class="btn" :disabled="saving" @click="resetConfirm = false">取消</button></div></div>
        <p v-if="!canWrite" class="inline-hint">当前实例只读，可查看流程和历史版本。</p>
        <div class="form-actions"><button v-if="canWrite" type="button" class="btn primary" :disabled="saving || loading || conflict || resetConfirm" @click="startEdit">编辑任务流程</button><button v-if="canWrite && !resetConfirm && workflow.effective.source === 'agent' && workflow.effective.inherited_from" type="button" class="btn" :disabled="saving || conflict" @click="resetConfirm = true">恢复继承</button><button type="button" class="btn" @click="emit('close')">关闭</button></div>
      </template>
    </template>
  </section>
</template>
<style scoped>
.workflow { display:grid;gap:12px;min-width:0 }
.workflow p { margin:0 }
.workflow pre { white-space:pre-wrap;overflow-wrap:anywhere;max-height:48vh;overflow:auto;font:inherit;font-size:13px;line-height:1.7;padding:12px;margin:0;background:var(--bg);border-radius:8px }
.workflow summary { cursor:pointer }
.workflow details details { margin:6px 0 0 12px }
.workflow textarea { width:100% }
</style>
