<script setup lang="ts">
// 数据与任务（只读）：数据日期、采集审计、任务范围与最近运行。
// 不写库、不触发任务；未开启写入时只说明状态。全库覆盖查询很慢（约 21s），
// 这里只取最近 5 个开市日与最近 15 次采集审计，保证首屏可用。
import { computed, onMounted, ref } from "vue";
import { apiClient } from "../api/client";
import type { CoverageResponse, InstanceInfo } from "../api/types";
import { beijingTime, num, pct, yi } from "../utils/format";

interface FetchRunRow {
  id: string;
  job_run_id: string | null;
  channel: string;
  scope: unknown;
  rows_written: number;
  degraded_from: string | null;
  gaps: unknown;
  started_at: string | null;
  finished_at: string | null;
}

interface JobRow {
  id: string;
  code: string;
  name: string;
  cron: string;
  job_type: string;
  purpose: string | null;
  phase: string | null;
  enabled: boolean;
  next_run: string | null;
  unsupported: boolean;
}

interface JobRunRow {
  id: string;
  target_date: string | null;
  status: string;
  attempt_count: number;
  scheduled_for: string | null;
  finished_at: string | null;
  log: string;
  data_gaps: unknown;
}

interface FuturesContractRow {
  code: string;
  contract_kind: string;
  latest_date: string | null;
}

interface FuturesListPayload {
  contracts: FuturesContractRow[];
  coverage: FuturesCoverageRow[];
}

interface FuturesCoverageRow {
  product_code: string;
  target_date: string;
  dataset: string;
  status: string;
  expected_count: number;
  written_count: number;
}

const instance = ref<InstanceInfo | null>(null);
const coverage = ref<CoverageResponse | null>(null);
const fetchRuns = ref<FetchRunRow[]>([]);
const jobs = ref<JobRow[]>([]);
const futures = ref<FuturesListPayload | null>(null);
const tab = ref<"overview" | "audit" | "tasks">("overview");
const loading = ref(true);
const error = ref<string | null>(null);
const runDetail = ref<{ code: string; rows: JobRunRow[]; loading: boolean } | null>(null);

const DAY_LIMIT = 5;

async function load(): Promise<void> {
  loading.value = true;
  error.value = null;
  const [inst, cov, fr, jb, fut] = await Promise.all([
    apiClient.get<InstanceInfo>("/api/workbench/instance"),
    apiClient.get<CoverageResponse>(`/api/workbench/coverage?limit=${DAY_LIMIT}`),
    apiClient.get<FetchRunRow[]>("/api/market/fetch-runs?limit=15"),
    apiClient.get<JobRow[]>("/api/jobs"),
    apiClient.get<FuturesListPayload>("/api/futures"),
  ]);
  instance.value = inst.ok ? inst.data : null;
  coverage.value = cov.ok ? cov.data : null;
  fetchRuns.value = fr.ok ? fr.data : [];
  jobs.value = jb.ok ? jb.data : [];
  futures.value = fut.ok ? fut.data : null;
  const failed = [inst, cov, fr, jb].find((item) => !item.ok);
  if (failed && !failed.ok) error.value = `${failed.message}（${failed.code}）`;
  loading.value = false;
}

onMounted(load);

function todayBeijing(): string {
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(new Date());
}

function beijingClock(): string {
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hour12: false,
  }).format(new Date());
}

export type DayState = "await_close" | "pending_collect" | "missing" | "gap" | "ok";

/** 与首页同口径：今天未收盘先标等待收盘；收盘后仍无数据才算待采集；历史缺数就是缺数。 */
function dayState(item: { target_date: string; valid_bars: number; valid_ratio: number }): DayState {
  const today = todayBeijing();
  if (item.target_date === today && beijingClock() < "15:10") return "await_close";
  if (item.valid_bars === 0) return item.target_date === today ? "pending_collect" : "missing";
  return item.valid_ratio >= (coverage.value?.threshold ?? 0.95) ? "ok" : "gap";
}

const DAY_STATE_LABEL: Record<DayState, string> = {
  await_close: "等待收盘",
  pending_collect: "待采集",
  missing: "缺数",
  gap: "覆盖不足",
  ok: "正常",
};

/** 最近已入库的股票日线日：取近 5 个开市日里最后一个有有效日线的。 */
const stockLatest = computed(() => {
  const items = coverage.value?.items ?? [];
  return [...items].reverse().find((item) => item.valid_bars > 0) ?? null;
});

const futuresCoverage = computed(() => {
  const rows = futures.value?.coverage ?? [];
  if (rows.length === 0) return null;
  const targetDate = rows[0]?.target_date ?? "";
  const byDataset = new Map<string, { ok: number; total: number; unsupported: number }>();
  for (const row of rows) {
    const entry = byDataset.get(row.dataset) ?? { ok: 0, total: 0, unsupported: 0 };
    entry.total += 1;
    if (row.status === "ok") entry.ok += 1;
    else if (row.status === "unsupported") entry.unsupported += 1;
    byDataset.set(row.dataset, entry);
  }
  const contracts = futures.value?.contracts ?? [];
  return {
    targetDate,
    datasets: [...byDataset.entries()].map(([dataset, value]) => ({ dataset, ...value })),
    contracts: contracts.length,
    fresh: contracts.filter((row) => row.latest_date === targetDate).length,
  };
});

const DATASET_LABEL: Record<string, string> = {
  catalog: "目录", continuous: "主连", daily: "日线",
  inventory: "库存", settlement: "结算", warehouse_warrant: "仓单",
};

const RUN_STATUS_LABEL: Record<string, string> = {
  success: "成功", partial: "部分完成", failed: "失败",
  queued: "排队", running: "运行中", missed: "错过", cancelled: "取消",
};

async function openRuns(job: JobRow): Promise<void> {
  if (runDetail.value?.code === job.code) {
    runDetail.value = null;
    return;
  }
  runDetail.value = { code: job.code, rows: [], loading: true };
  const result = await apiClient.get<JobRunRow[]>(`/api/jobs/${encodeURIComponent(job.code)}/runs?limit=5`);
  runDetail.value = { code: job.code, rows: result.ok ? result.data : [], loading: false };
}

function gapText(value: unknown): string {
  if (!value) return "—";
  if (Array.isArray(value)) return value.length === 0 ? "无" : `${value.length} 项`;
  if (typeof value === "object" && value !== null && "length" in value) {
    const length = (value as { length?: number }).length;
    return typeof length === "number" ? `${length} 项` : "—";
  }
  return "—";
}

function logFirstLine(log: string): string {
  const line = (log ?? "").trim().split("\n").pop() ?? "";
  return line.length > 120 ? `${line.slice(0, 120)}…` : line || "无日志";
}

const canWrite = computed(() => instance.value?.can_write === true);

/** 最近失败：采集留痕里带缺口的记录，只取最近几条。 */
const recentFailures = computed(() =>
  fetchRuns.value
    .filter((run) => Array.isArray(run.gaps) && (run.gaps as unknown[]).length > 0)
    .slice(0, 3),
);
</script>

<template>
  <div>
    <section class="card">
      <div class="card-head">
        <h2>数据与任务</h2>
        <span class="pill">只读</span>
        <span class="inline-hint">只展示已入库数据、采集审计和任务状态；不写库，也不触发任务。</span>
        <div class="tabs" role="tablist" aria-label="数据与任务分区">
          <button class="tab" role="tab" :aria-selected="tab === 'overview'" :class="{ active: tab === 'overview' }" @click="tab = 'overview'">数据概览</button>
          <button class="tab" role="tab" :aria-selected="tab === 'audit'" :class="{ active: tab === 'audit' }" @click="tab = 'audit'">采集记录</button>
          <button class="tab" role="tab" :aria-selected="tab === 'tasks'" :class="{ active: tab === 'tasks' }" @click="tab = 'tasks'">任务运行</button>
        </div>
      </div>
    </section>

    <div v-if="loading" class="card empty-box">正在读取…</div>
    <div v-else-if="error" class="card">
      <h2>读取失败</h2>
      <p class="card-sub">{{ error }}</p>
    </div>

    <template v-else>
      <section v-if="instance" class="card">
        <div class="card-head">
          <h2>实例与连接身份</h2>
          <span class="pill" :class="canWrite ? 'ok' : 'warn'">{{ canWrite ? "可写" : "只读" }}</span>
          <span v-if="instance.write_reason" class="inline-hint">{{ instance.write_reason }}</span>
        </div>
        <div class="metrics">
          <div class="metric">
            <div class="label">数据库</div>
            <div class="value">{{ instance.database }}</div>
            <div class="sub">库 oid {{ instance.database_oid ?? "未知" }}（仅同集群内唯一）</div>
          </div>
          <div class="metric">
            <div class="label">服务端</div>
            <div class="value" style="font-size: 15px">
              {{ instance.server_addr ?? "—" }}:{{ instance.server_port ?? "—" }}
            </div>
            <div class="sub">PostgreSQL {{ instance.server_version ?? "未知" }}</div>
          </div>
          <div class="metric">
            <div class="label">运行模式</div>
            <div class="value" style="font-size: 15px">{{ instance.mode ?? "readonly" }}</div>
            <div class="sub">
              <template v-if="(instance.mode ?? 'readonly') === 'takeover'">
                正式目标 {{ instance.takeover_declared ?? "未声明" }} · oid 固定 {{ instance.identity_pinned ?? "未声明" }}
              </template>
            </div>
          </div>
          <div class="metric">
            <div class="label">写操作</div>
            <div class="value" style="font-size: 15px">{{ canWrite ? "按能力开放" : "未开启" }}</div>
            <div class="sub">
              {{ canWrite ? `能力：${(instance.write_capabilities ?? []).join("、") || "按模式"}` : "页面不提供启停与触发按钮" }}
            </div>
          </div>
        </div>
        <p class="inline-hint">
          库 oid 只能区分同一集群内的同名库（同名新建的空库 oid 不同）；跨集群仍要核对服务器地址与现有挂载卷，不能只靠库名或 oid。
        </p>
      </section>

      <section v-show="tab === 'overview'" class="card">
        <div class="card-head"><h2>最近失败</h2>
          <span class="pill" :class="recentFailures.length ? 'bad' : 'ok'">{{ recentFailures.length ? `${recentFailures.length} 条` : "无" }}</span>
        </div>
        <ul v-if="recentFailures.length" class="list">
          <li v-for="run in recentFailures" :key="run.id">
            {{ beijingTime(run.finished_at ?? run.started_at) }} · {{ run.channel }} · {{ gapText(run.gaps) }} 缺口
          </li>
        </ul>
        <p v-else class="inline-hint">最近 15 次采集留痕没有带缺口的记录。</p>
      </section>

      <section v-show="tab === 'overview'" class="card">
        <div class="card-head">
          <h2>股票 / 指数数据日期</h2>
          <span v-if="stockLatest" class="pill ok">最新已入库 {{ stockLatest.target_date }}</span>
          <span v-else class="pill bad">近 {{ DAY_LIMIT }} 个开市日无有效日线</span>
        </div>
        <p class="card-sub">只取最近 {{ DAY_LIMIT }} 个开市日；全库覆盖概览很慢，不在首屏加载。</p>
        <table class="table">
          <thead>
            <tr><th>交易日</th><th>状态</th><th>标的数</th><th>有效日线</th><th>日线覆盖</th><th>成交额覆盖</th><th>成交额</th></tr>
          </thead>
          <tbody>
            <tr v-for="item in coverage?.items ?? []" :key="item.target_date">
              <td>{{ item.target_date }}</td>
              <td>
                <span
                  class="pill"
                  :class="dayState(item) === 'ok' ? 'ok' : dayState(item) === 'missing' ? 'bad' : 'warn'"
                >{{ DAY_STATE_LABEL[dayState(item)] }}</span>
              </td>
              <td>{{ num(item.universe) }}</td>
              <td>{{ dayState(item) === "await_close" ? "—" : num(item.valid_bars) }}</td>
              <td>
                <template v-if="dayState(item) === 'await_close' || dayState(item) === 'pending_collect'">
                  <span class="inline-hint">—</span>
                </template>
                <span v-else class="pill" :class="dayState(item) === 'ok' ? 'ok' : 'warn'">
                  {{ pct(item.valid_ratio) }}
                </span>
              </td>
              <td>
                <span v-if="dayState(item) === 'await_close' || dayState(item) === 'pending_collect'" class="inline-hint">—</span>
                <template v-else>{{ pct(item.turnover_ratio) }}</template>
              </td>
              <td>
                <span v-if="dayState(item) === 'await_close' || dayState(item) === 'pending_collect'" class="inline-hint">—</span>
                <template v-else>{{ yi(item.turnover_sum) }}</template>
              </td>
            </tr>
            <tr v-if="(coverage?.items ?? []).length === 0">
              <td colspan="7" class="inline-hint">没有可读的交易日覆盖记录。</td>
            </tr>
          </tbody>
        </table>
      </section>

      <section v-show="tab === 'overview'" class="card">
        <div class="card-head">
          <h2>期货数据日期</h2>
          <span v-if="futuresCoverage" class="pill ok">覆盖目标日 {{ futuresCoverage.targetDate }}</span>
          <span v-else class="pill warn">本实例无期货目录</span>
        </div>
        <template v-if="futuresCoverage">
          <div class="metrics">
            <div class="metric">
              <div class="label">合约</div>
              <div class="value">{{ futuresCoverage.contracts }}</div>
              <div class="sub">含主连与挂牌合约</div>
            </div>
            <div class="metric">
              <div class="label">已有当日日线</div>
              <div class="value">{{ futuresCoverage.fresh }}</div>
              <div class="sub">最新日线等于覆盖目标日</div>
            </div>
            <div class="metric">
              <div class="label">日线覆盖</div>
              <div class="value">
                {{ futuresCoverage.datasets.find((item) => item.dataset === "daily")?.ok ?? 0 }}/{{
                  futuresCoverage.datasets.find((item) => item.dataset === "daily")?.total ?? 0
                }}
              </div>
              <div class="sub">按品种统计</div>
            </div>
          </div>
          <p class="card-sub">
            <span v-for="item in futuresCoverage.datasets" :key="item.dataset" style="margin-right: 12px">
              {{ DATASET_LABEL[item.dataset] ?? item.dataset }}
              <template v-if="item.unsupported === item.total">未支持</template>
              <template v-else>{{ item.ok }}/{{ item.total }}</template>
            </span>
          </p>
        </template>
        <p v-else class="inline-hint">
          当前库没有期货合约目录；换到已接入原库的实例即可看到覆盖目标日与合约数。
        </p>
      </section>

      <section v-show="tab === 'audit'" class="card">
        <div class="card-head">
          <h2>采集审计</h2>
          <span class="pill">{{ fetchRuns.length }} 次</span>
          <span class="inline-hint">最近 15 次落库留痕（market_fetch_run）。</span>
        </div>
        <table class="table">
          <thead>
            <tr><th>完成时点</th><th>通道</th><th>写入行数</th><th>降级自</th><th>缺口</th><th>任务运行</th></tr>
          </thead>
          <tbody>
            <tr v-for="run in fetchRuns" :key="run.id">
              <td>{{ beijingTime(run.finished_at ?? run.started_at) }}</td>
              <td>{{ run.channel }}</td>
              <td>{{ num(run.rows_written) }}</td>
              <td>{{ run.degraded_from ?? "—" }}</td>
              <td>{{ gapText(run.gaps) }}</td>
              <td class="inline-hint">{{ run.job_run_id ?? "—" }}</td>
            </tr>
            <tr v-if="fetchRuns.length === 0">
              <td colspan="6" class="inline-hint">没有采集审计记录。</td>
            </tr>
          </tbody>
        </table>
      </section>

      <section v-show="tab === 'tasks'" class="card">
        <div class="card-head">
          <h2>任务范围与最近运行</h2>
          <span class="pill">{{ jobs.length }} 个定义</span>
          <span class="inline-hint">
            {{ canWrite ? "写模式下才可启停或触发；本页仍不触发。" : "未开启写入：只展示任务与运行状态。" }}
          </span>
        </div>
        <table class="table">
          <thead>
            <tr><th>任务</th><th>类型</th><th>启用</th><th>计划</th><th>工作台可运行</th><th></th></tr>
          </thead>
          <tbody>
            <tr v-for="job in jobs" :key="job.code">
              <td>
                {{ job.name }}
                <code class="chip">{{ job.code }}</code>
                <div v-if="job.purpose" class="inline-hint">{{ job.purpose }}</div>
              </td>
              <td>{{ job.job_type }}</td>
              <td>
                <span class="pill" :class="job.enabled ? 'ok' : ''">{{ job.enabled ? "启用" : "停用" }}</span>
              </td>
              <td class="inline-hint">{{ job.cron }}</td>
              <td>
                <span class="pill" :class="job.unsupported ? 'warn' : 'ok'">
                  {{ job.unsupported ? "未登记，不会被领取" : "已登记" }}
                </span>
              </td>
              <td>
                <button class="btn ghost" @click="openRuns(job)">
                  {{ runDetail?.code === job.code ? "收起" : "最近运行" }}
                </button>
              </td>
            </tr>
            <tr v-if="jobs.length === 0">
              <td colspan="6" class="inline-hint">没有任务定义。</td>
            </tr>
          </tbody>
        </table>

        <div v-if="runDetail" class="capability-note" style="display: block">
          <strong>{{ runDetail.code }} 最近 5 次运行</strong>
          <div v-if="runDetail.loading" class="inline-hint">正在读取…</div>
          <table v-else class="table" style="margin-top: 8px">
            <thead>
              <tr><th>目标日</th><th>状态</th><th>尝试</th><th>计划时间</th><th>结束</th><th>日志摘要</th></tr>
            </thead>
            <tbody>
              <tr v-for="run in runDetail.rows" :key="run.id">
                <td>{{ run.target_date ?? "—" }}</td>
                <td>
                  <span class="pill" :class="run.status === 'success' ? 'ok' : run.status === 'failed' ? 'bad' : 'warn'">
                    {{ RUN_STATUS_LABEL[run.status] ?? run.status }}
                  </span>
                </td>
                <td>{{ run.attempt_count }}</td>
                <td class="inline-hint">{{ beijingTime(run.scheduled_for) }}</td>
                <td class="inline-hint">{{ beijingTime(run.finished_at) }}</td>
                <td class="inline-hint">{{ logFirstLine(run.log) }}</td>
              </tr>
              <tr v-if="runDetail.rows.length === 0">
                <td colspan="6" class="inline-hint">该任务没有运行记录。</td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>
    </template>
  </div>
</template>
