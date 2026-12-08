<script setup lang="ts">
import { nextTick, onMounted, ref } from "vue";
import { apiClient } from "../api/client";
import RunTimeline from "../components/RunTimeline.vue";
import SideDrawer from "../components/SideDrawer.vue";
import { STATUS_LABELS, parseGapItem } from "../utils/analysis-format";

interface Run {
  id: string;
  task_name: string;
  task_code: string;
  status: string;
  target_date: string | null;
  trigger_kind: string;
  started_at: string | null;
  scheduled_for: string | null;
  created_at: string;
}
interface RunDetail {
  finished_at: string | null;
  attempt_count: number;
  backfill_of: string | null;
  data_gaps: unknown[];
  log: string;
  job: { job_type: string };
}

const rows = ref<Run[]>([]);
const cursors = ref<(string | null)[]>([null]);
const nextCursor = ref<string | null>(null);
const loading = ref(true);
const error = ref("");
const active = ref<Run | null>(null);
const detail = ref<RunDetail | null>(null);
const detailError = ref("");
const heading = ref<HTMLHeadingElement | null>(null);
let detailRequest = 0;

const beijingTime = new Intl.DateTimeFormat("sv-SE", {
  timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
});
function clock(value: string | null) {
  return value ? beijingTime.format(new Date(value)) : "—";
}
const executionAt = (row: Run) => row.started_at ?? row.scheduled_for ?? row.created_at;
const statusText = (status: string) => STATUS_LABELS[status] ?? status;
const statusTone = (status: string) => status === "success" ? "ok"
  : status === "failed" ? "bad" : ["partial", "missed"].includes(status) ? "warn" : "";

async function load(page = cursors.value, jumpToHeading = false) {
  const cursor = page.at(-1);
  loading.value = true;
  error.value = "";
  const query = new URLSearchParams({ limit: "30" });
  if (cursor) query.set("before_id", cursor);
  const result = await apiClient.get<{ items: Run[]; next_cursor: string | null }>(`/api/job-runs?${query}`);
  loading.value = false;
  if (!result.ok) { error.value = result.message; return; }
  rows.value = result.data.items;
  cursors.value = page;
  nextCursor.value = result.data.next_cursor;
  if (jumpToHeading) {
    await nextTick();
    heading.value?.focus({ preventScroll: true });
    heading.value?.scrollIntoView({ block: "nearest" });
  }
}

async function openRun(row: Run) {
  const request = ++detailRequest;
  active.value = row;
  detail.value = null;
  detailError.value = "";
  const result = await apiClient.get<RunDetail>(`/api/job-runs/${row.id}`);
  if (request !== detailRequest) return;
  if (result.ok) detail.value = result.data;
  else detailError.value = result.message;
}
function closeRun() {
  ++detailRequest;
  active.value = null;
}
onMounted(() => void load());
</script>

<template>
  <section class="card">
    <header class="card-head runs-head">
      <h1 ref="heading" class="page-title" tabindex="-1">任务执行记录</h1>
      <button type="button" class="btn ghost" :disabled="loading" @click="load([null])">刷新</button>
    </header>
    <p v-if="loading" class="muted" role="status">正在读取任务执行记录…</p>
    <p v-else-if="error" role="alert">{{ error }} <button class="btn small" type="button" @click="load()">重试</button></p>
    <p v-else-if="!rows.length" class="muted">暂无任务执行记录。</p>
    <table v-if="rows.length" class="hs-table runs-table">
      <thead><tr><th scope="col" class="id-column" aria-sort="descending">运行编号 <span aria-hidden="true">↓</span></th><th scope="col">任务</th><th scope="col" class="code-column">任务代码</th><th scope="col">执行时机</th><th scope="col">状态</th></tr></thead>
      <tbody>
        <tr v-for="row in rows" :key="row.id">
          <td class="id-column"><button type="button" class="run-link num" aria-haspopup="dialog" @click="openRun(row)">#{{ row.id }}</button></td>
          <td>
            <button type="button" class="run-link mobile-name" aria-haspopup="dialog" @click="openRun(row)">
              <span class="num">#{{ row.id }}</span> {{ row.task_name }}
            </button>
            <span class="desktop-name">{{ row.task_name }}</span>
            <code class="mobile-code num">{{ row.task_code }}</code>
          </td>
          <td class="code-column"><code class="num">{{ row.task_code }}</code></td>
          <td class="time-column">
            <time class="num" :datetime="executionAt(row)"><span>{{ clock(executionAt(row)).slice(0, 10) }}</span> <span>{{ clock(executionAt(row)).slice(11) }}</span></time>
            <span class="cell-secondary">{{ row.started_at ? '实际开始' : row.scheduled_for ? '计划执行' : '受理时间' }}</span>
          </td>
          <td><span class="pill" :class="statusTone(row.status)">{{ statusText(row.status) }}</span></td>
        </tr>
      </tbody>
    </table>
    <nav v-if="cursors.length > 1 || nextCursor" class="run-pages" aria-label="任务记录分页">
      <button class="btn" type="button" :disabled="loading || cursors.length === 1" @click="load(cursors.slice(0, -1), true)">上一页</button>
      <span class="muted num">第 {{ cursors.length }} 页</span>
      <button class="btn" type="button" :disabled="loading || !nextCursor" @click="load([...cursors, nextCursor], true)">下一页</button>
    </nav>
  </section>

  <SideDrawer v-if="active" :title="`${active.task_name} · #${active.id}`" :subtitle="active.task_code" @close="closeRun">
    <template #meta><span class="pill" :class="statusTone(active.status)">{{ statusText(active.status) }}</span></template>
    <dl class="hs-facts">
      <dt>目标日期</dt><dd class="num">{{ active.target_date ?? '—' }}</dd>
      <dt>触发方式</dt><dd>{{ detail?.backfill_of ? `补跑 #${detail.backfill_of}` : active.trigger_kind === 'cron' ? '定时' : '手动' }}</dd>
      <dt>计划执行</dt><dd class="num">{{ clock(active.scheduled_for) }}</dd>
      <dt>实际开始</dt><dd class="num">{{ clock(active.started_at) }}</dd>
      <dt>执行结束</dt><dd class="num">{{ clock(detail?.finished_at ?? null) }}</dd>
    </dl>
    <p v-if="detailError" role="alert">{{ detailError }} <button class="btn small" type="button" @click="openRun(active)">重试</button></p>
    <p v-else-if="!detail" role="status">正在读取运行详情…</p>
    <template v-else>
      <details v-if="detail.data_gaps?.length">
        <summary>数据缺项 · {{ detail.data_gaps.length }} 项</summary>
        <ul><li v-for="(gap, index) in detail.data_gaps" :key="index">{{ parseGapItem(typeof gap === 'string' ? gap : JSON.stringify(gap)).summary }}</li></ul>
      </details>
      <RunTimeline v-if="active.started_at && detail.job.job_type === 'analysis'" :key="active.id" :run-id="active.id" :agent-names="{}" />
      <details><summary>运行日志</summary><pre class="run-log">{{ detail.log || '暂无日志' }}</pre></details>
    </template>
  </SideDrawer>
</template>

<style scoped>
.runs-head,.run-pages { display:flex;align-items:center;justify-content:space-between;gap:12px }
.runs-table td { overflow-wrap:anywhere }
.runs-table tbody tr { cursor:default }
.time-column { white-space:nowrap }
.time-column .cell-secondary { display:block }
.run-pages { justify-content:flex-end;margin-top:12px }
.run-link { display:inline-flex;align-items:center;min-height:34px;padding:0;border:0;background:none;color:var(--hs-accent-text);font-size:inherit;cursor:pointer }
.run-link:hover { text-decoration:underline }
.mobile-code,.run-link.mobile-name { display:none }
.run-log { white-space:pre-wrap;overflow-wrap:anywhere;background:var(--hs-bg-inset);padding:12px;max-height:300px;overflow:auto }
@media(max-width:767px) {
  .id-column,.code-column,.desktop-name { display:none }
  .run-link.mobile-name { display:inline-block;text-align:left }
  .mobile-code { display:block;font-size:11px;color:var(--hs-text-secondary) }
  .time-column time span { display:block }
  .runs-table th,.runs-table td { padding:6px 4px }
  .runs-table .pill { padding-inline:5px }
  .run-link,.runs-head .btn,.run-pages .btn { min-height:44px }
}
</style>
