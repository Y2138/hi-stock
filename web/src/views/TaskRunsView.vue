<script setup lang="ts">
// 执行记录：顶部 Tab 切换「Agent 任务记录」与「数据拉取记录」。
// Agent 记录来自 /api/job-runs（job_run），数据拉取记录来自 /api/data-job-runs（data_job_run），
// 两张表各自从 #1 编号，所以两个 Tab 的编号不跨表比较、各自独立展示。
import { nextTick, onMounted, ref } from "vue";
import { apiClient } from "../api/client";
import { clockText, isLive, runStatusText, runStatusTone } from "../utils/task-status";
import { openTaskRunDrawer, taskRunDrawer } from "../utils/task-run-drawer";

type Kind = "agent" | "data";

interface RunRow {
  id: string;
  task_name: string;
  task_code: string;
  status: string;
  target_date: string | null;
  trigger_kind: string;
  started_at: string | null;
  scheduled_for: string | null;
  created_at: string;
  backfill_of?: string | null;
}

const TABS: Array<{ key: Kind; label: string; endpoint: string; hint: string; empty: string }> = [
  { key: "agent", label: "Agent 任务记录", endpoint: "/api/job-runs", hint: "Agent 任务与运维任务运行，编号自 #1 起", empty: "暂无 Agent 任务记录。" },
  { key: "data", label: "数据拉取记录", endpoint: "/api/data-job-runs", hint: "数据拉取任务运行，编号自 #1 起", empty: "暂无数据拉取记录。" },
];
const kind = ref<Kind>("agent");
const current = () => TABS.find((tab) => tab.key === kind.value) ?? TABS[0]!;

const rows = ref<RunRow[]>([]);
const cursors = ref<(string | null)[]>([null]);
const nextCursor = ref<string | null>(null);
const loading = ref(true);
const error = ref("");
const heading = ref<HTMLHeadingElement | null>(null);

const executionAt = (row: RunRow) => row.started_at ?? row.scheduled_for ?? row.created_at;
const statusText = runStatusText;
const statusTone = runStatusTone;
/** 当前打开在全局抽屉里的行：只用来高亮，详情内容由 TaskRunDrawerHost 统一呈现。 */
const isOpenRow = (row: RunRow) =>
  taskRunDrawer.open && String(taskRunDrawer.target?.runId ?? "") === row.id;

async function load(page = cursors.value, jumpToHeading = false) {
  const cursor = page.at(-1);
  loading.value = true;
  error.value = "";
  const query = new URLSearchParams({ limit: "30" });
  if (cursor) query.set("before_id", cursor);
  const result = await apiClient.get<{ items: RunRow[]; next_cursor: string | null }>(`${current().endpoint}?${query}`);
  loading.value = false;
  if (!result.ok) { error.value = result.message; rows.value = []; return; }
  rows.value = result.data.items;
  cursors.value = page;
  nextCursor.value = result.data.next_cursor;
  if (jumpToHeading) {
    await nextTick();
    heading.value?.focus({ preventScroll: true });
    heading.value?.scrollIntoView({ block: "nearest" });
  }
}

/** 切换 Tab：清空当前列表，从每个接口自己的第一页重新读取。 */
function switchKind(next: Kind): void {
  if (next === kind.value) return;
  kind.value = next;
  nextCursor.value = null;
  rows.value = [];
  void load([null]);
}

/**
 * 点行 / 编号：打开全站统一执行详情抽屉。
 * 带上任务名与代码，抽屉抬头在详情回来之前就能显示可读标题。
 */
function openRun(row: RunRow): void {
  openTaskRunDrawer({ runId: row.id, kind: kind.value, title: row.task_name, subtitle: row.task_code });
}
onMounted(() => void load());
</script>

<template>
  <section class="card">
    <header class="card-head runs-head">
      <h1 ref="heading" class="page-title" tabindex="-1">执行记录</h1>
      <button type="button" class="btn ghost" :disabled="loading" @click="load([null])">刷新</button>
    </header>
    <div class="tabs" role="tablist" aria-label="执行记录类型">
      <button v-for="tab in TABS" :key="tab.key" type="button" role="tab" class="tab" :class="{ active: kind === tab.key }"
              :aria-selected="kind === tab.key" @click="switchKind(tab.key)">{{ tab.label }}</button>
    </div>
    <p class="muted small tab-hint">{{ current().hint }}</p>

    <div v-if="loading" class="skeleton-rows" role="status" aria-label="正在读取执行记录" data-testid="runs-skeleton">
      <div v-for="row in 6" :key="row" class="skeleton-row">
        <span class="hs-skeleton sk-id"></span>
        <span class="hs-skeleton sk-name"></span>
        <span class="hs-skeleton sk-meta"></span>
        <span class="hs-skeleton sk-pill"></span>
      </div>
    </div>
    <p v-else-if="error" role="alert">{{ error }} <button class="btn small" type="button" @click="load()">重试</button></p>
    <p v-else-if="!rows.length" class="muted">{{ current().empty }}</p>
    <table v-if="rows.length" class="hs-table runs-table">
      <thead><tr><th scope="col" class="id-column" aria-sort="descending">运行编号 <span aria-hidden="true">↓</span></th><th scope="col">任务</th><th scope="col" class="code-column">任务代码</th><th scope="col">执行时机</th><th scope="col">状态</th></tr></thead>
      <tbody>
        <tr v-for="row in rows" :key="row.id" :data-active="isOpenRow(row) ? 'true' : undefined">
          <td class="id-column"><button type="button" class="run-link num" aria-haspopup="dialog" :aria-expanded="isOpenRow(row)" @click="openRun(row)">#{{ row.id }}</button></td>
          <td>
            <button type="button" class="run-link mobile-name" aria-haspopup="dialog" :aria-expanded="isOpenRow(row)" @click="openRun(row)">
              <span class="num">#{{ row.id }}</span> {{ row.task_name }}
            </button>
            <span class="desktop-name">{{ row.task_name }}</span>
            <code class="mobile-code num">{{ row.task_code }}</code>
          </td>
          <td class="code-column"><code class="num">{{ row.task_code }}</code></td>
          <td class="time-column">
            <time class="num" :datetime="executionAt(row)"><span>{{ clockText(executionAt(row)).slice(0, 10) }}</span> <span>{{ clockText(executionAt(row)).slice(11) }}</span></time>
            <span class="cell-secondary">{{ row.started_at ? "实际开始" : row.scheduled_for ? "计划执行" : "受理时间" }}</span>
          </td>
          <td><span class="pill" :class="statusTone(row.status)">
            <i v-if="isLive(row.status)" class="hs-pulse-dot" aria-hidden="true"></i>{{ statusText(row.status) }}
          </span></td>
        </tr>
      </tbody>
    </table>
    <nav v-if="cursors.length > 1 || nextCursor" class="run-pages" aria-label="任务记录分页">
      <button class="btn" type="button" :disabled="loading || cursors.length === 1" @click="load(cursors.slice(0, -1), true)">上一页</button>
      <span class="muted num">第 {{ cursors.length }} 页</span>
      <button class="btn" type="button" :disabled="loading || !nextCursor" @click="load([...cursors, nextCursor], true)">下一页</button>
    </nav>
  </section>
</template>

<style scoped>
.runs-head,.run-pages { display:flex;align-items:center;justify-content:space-between;gap:12px }
.runs-head { margin-bottom:10px }
.tab-hint { margin:8px 0 12px }
.runs-table td { overflow-wrap:anywhere }
/* 行悬停 / 当前打开行：底色与左侧指示条过渡走 --hs-dur-fast，点开详情不跳动（§6.3、§4.7） */
.runs-table tbody tr { cursor:pointer;transition:background-color var(--hs-dur-fast) var(--hs-ease-out) }
.runs-table tbody tr:hover td { background:var(--hs-bg-surface-hover) }
.runs-table tbody tr[data-active='true'] td { background:var(--hs-bg-surface-hover) }
.runs-table tbody tr[data-active='true'] td:first-child { box-shadow:inset 2px 0 0 var(--hs-accent) }
.time-column { white-space:nowrap }
.time-column .cell-secondary { display:block }
.run-pages { justify-content:flex-end;margin-top:12px }
.run-link { display:inline-flex;align-items:center;min-height:34px;padding:0;border:0;background:none;color:var(--hs-accent-text);font-size:inherit;cursor:pointer }
.run-link:hover { text-decoration:underline }
.mobile-code,.run-link.mobile-name { display:none }
.muted { color:var(--hs-text-secondary);font-size:12px }
.small { font-size:12px }
/* 骨架行：与真实行同高，首屏不跳版（DESIGN.md §6.2 加载态） */
.skeleton-rows { display:grid;border-top:1px solid var(--hs-border-subtle);margin-top:4px }
.skeleton-row {
  display:grid;grid-template-columns:72px minmax(0,1.6fr) minmax(0,1.1fr) 96px;gap:12px;align-items:center;
  height:44px;padding:0 12px;border-bottom:1px solid var(--hs-border-subtle);
}
.sk-id { height:12px;width:44px }
.sk-name { height:14px;width:64% }
.sk-meta { height:12px;width:70% }
.sk-pill { height:20px;border-radius:999px;width:84px }
@media(max-width:767px) {
  .id-column,.code-column,.desktop-name { display:none }
  .run-link.mobile-name { display:inline-block;text-align:left }
  .mobile-code { display:block;font-size:11px;color:var(--hs-text-secondary) }
  .time-column time span { display:block }
  .runs-table th,.runs-table td { padding:6px 4px }
  .runs-table .pill { padding-inline:5px }
  .run-link,.runs-head .btn,.run-pages .btn,.tab { min-height:44px }
  .skeleton-row { grid-template-columns:minmax(0,1fr) 84px;height:52px;padding:0 8px }
  .sk-meta { display:none }
}
</style>