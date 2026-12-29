<script setup lang="ts">
import { computed, ref } from 'vue';
import { DialogRoot, DialogTrigger, DialogPortal, DialogOverlay, DialogContent, DialogTitle, DialogDescription, DialogClose } from 'reka-ui';
import { apiClient } from '../api/client';
import UiInput from './forms/UiInput.vue';

const props = defineProps<{ canWrite: boolean }>();
interface Branch { agent_id: string; name: string; boards: number; stocks: number }
interface Settings { updated_at: string; branches: Branch[] }
const endpoint = '/api/workbench/sectors/limits';
const open = ref(false), loading = ref(false), saving = ref(false);
const settings = ref<Settings>(), error = ref(''), saved = ref('');
const conflict = ref(false);
const valid = computed(() => !!settings.value?.branches.length && settings.value.branches.every(b =>
  Number.isInteger(b.boards) && b.boards >= 1 && b.boards <= 30 &&
  Number.isInteger(b.stocks) && b.stocks >= 1 && b.stocks <= 10));
let generation = 0;
async function read() {
  const id = ++generation;
  loading.value = true;
  settings.value = undefined;
  error.value = ''; conflict.value = false;
  const res = await apiClient.get<Settings>(endpoint);
  if (id !== generation) return;
  loading.value = false;
  if (res.ok) settings.value = res.data;
  else error.value = res.message;
}
function toggle(value: boolean) {
  if (saving.value) return;
  open.value = value;
  saved.value = '';
  if (value) void read();
  else ++generation;
}
async function save() {
  if (!settings.value || !valid.value || !props.canWrite || saving.value || conflict.value) return;
  saving.value = true;
  error.value = '';
  const limits = Object.fromEntries(settings.value.branches.map(({agent_id, boards, stocks}) => [agent_id, {boards, stocks}]));
  try {
    const res = await fetch(endpoint, {method: 'PUT', headers: {'Content-Type':'application/json'},
      body: JSON.stringify({base_updated_at:settings.value.updated_at,limits})});
    const body = await res.json();
    if (!res.ok) {
      conflict.value = res.status === 409;
      error.value = body?.error?.message || '保存失败，请重试。';
      return;
    }
    open.value = false;
    saved.value = '已保存，下次新分析生效';
  } catch {
    error.value = '保存结果未确认，请重新读取配置。';
    conflict.value = true;
  } finally { saving.value = false; }
}
</script>

<template>
  <DialogRoot :open="open" @update:open="toggle">
    <DialogTrigger as-child><button type="button" class="btn small">分支配置</button></DialogTrigger>
    <DialogPortal>
      <DialogOverlay class="sl-overlay" />
      <DialogContent class="sl-dialog">
        <DialogTitle class="sl-title">分支配置</DialogTitle>
        <DialogDescription class="sl-desc">这里只列出板块任务当前绑定的流派。数量上限仅对新的板块分析生效，不影响独立价值研究和原号续跑。</DialogDescription>
        <form @submit.prevent="save">
          <div v-if="loading" role="status">正在读取分支配置…</div>
          <template v-else-if="settings?.branches.length">
            <div class="sl-row sl-heading"><span>研究派别</span><span>板块上限<br>1–30</span><span>标的上限<br>1–10</span></div>
            <div class="sl-row" v-for="row in settings.branches" :key="row.agent_id">
              <strong>{{ row.name || `Agent #${row.agent_id}` }}</strong>
              <UiInput v-model="row.boards" type="number" inputmode="numeric" required min="1" max="30" step="1" :aria-label="`${row.name}板块上限`" :disabled="!canWrite || saving || conflict" />
              <UiInput v-model="row.stocks" type="number" inputmode="numeric" required min="1" max="10" step="1" :aria-label="`${row.name}标的上限`" :disabled="!canWrite || saving || conflict" />
            </div>
            <p v-if="!valid" class="sl-error" role="alert">请输入范围内的整数，板块 1–30 个，标的 1–10 只。</p>
          </template>
          <p v-else-if="settings">尚未绑定研究派别，请先在定时任务中绑定 Agent。</p>
          <p class="sl-rule">各派先按标的上限完成内部初选（建议 5 只），再按本派选股逻辑横向对比精选 0–2 只。仅正式批次自动将各派精选加入关注池，每派每日最多新增 2 只。</p>
          <p v-if="!canWrite" role="status">当前只读，可查看配置。</p>
          <p v-if="error" class="sl-error" role="alert">{{error}}</p>
          <footer>
            <button type="button" class="btn small" v-if="conflict || (!settings && error)" @click="read">重新读取</button>
            <DialogClose as-child><button class="btn" type="button" :disabled="saving">{{canWrite?'取消':'关闭'}}</button></DialogClose>
            <button class="btn primary" type="submit" v-if="canWrite" :disabled="!valid || saving || conflict">{{saving?'保存中…':'保存配置'}}</button>
          </footer>
        </form>
      </DialogContent>
    </DialogPortal>
  </DialogRoot>
  <span v-if="saved" class="sl-saved" role="status">{{saved}}</span>
</template>

<style scoped>
.sl-overlay{position:fixed;inset:0;background:var(--hs-scrim);z-index:126}
.sl-dialog{position:fixed;top:50%;left:50%;transform:translate(-50%,-50%);width:min(510px,calc(100% - 24px));box-sizing:border-box;max-height:90dvh;overflow:auto;background:var(--hs-bg-popover);color:var(--hs-text-primary);border:1px solid var(--hs-border-subtle);border-radius:var(--hs-radius-panel);box-shadow:var(--hs-shadow);padding:18px;z-index:127;font-size:14px;line-height:1.55;overflow-wrap:anywhere}
.sl-title{font-size:18px;margin:0}.sl-desc,.sl-heading,.sl-rule{color:var(--hs-text-secondary);font-size:13px}.sl-desc{margin:8px 0 12px}
.sl-row{display:grid;grid-template-columns:minmax(0,1fr) 88px 88px;gap:12px;align-items:center;padding:7px 0;border-bottom:1px solid var(--hs-border-subtle)}
.sl-heading span+span{text-align:center}.sl-row :deep(input){width:100%;min-width:0;box-sizing:border-box;text-align:center;font-variant-numeric:tabular-nums}
.sl-rule{padding:10px 12px;background:var(--hs-bg-inset);border-radius:var(--hs-radius-inset)}.sl-error{color:var(--hs-status-danger)}.sl-saved{font-size:13px;color:var(--hs-status-ok)}
footer{display:flex;align-items:center;justify-content:flex-end;gap:8px;flex-wrap:wrap}
@media(max-width:600px){.sl-dialog{padding:14px}.sl-row{grid-template-columns:minmax(0,1fr) 64px 64px;gap:8px}.sl-row :deep(input),footer button{min-height:44px}}
</style>
