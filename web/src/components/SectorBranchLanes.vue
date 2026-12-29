<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { apiClient } from "../api/client";
import { quoteTime } from "../api/manual-research";
import type { SectorAdoption, SectorAdoptionItem } from "../api/sector-actions";
import { selectable } from "../api/sector-actions";
import { friendlyBranchError, shanghaiClock, STATUS_LABELS } from "../utils/analysis-format";
import { signedPct, type Pulse } from "../utils/home-market";
import { dayQuotes, type StockQuote } from "../utils/home-stocks";
import { instrumentName, namedText } from "../utils/instrument-names";
import { openMarketDrawer } from "../utils/market-drawer";
import { studyFor } from "../utils/market-report";
import {
  referencePrice,
  summarizeSector,
  type BranchShortlist,
  type Pick as SectorPick,
  type SectorOpinion,
} from "../utils/sector-overview";
import RecomputedFacts from "./RecomputedFacts.vue";

export interface LaneCandidate extends SectorPick {
  evidence_refs: string[];
  submission_id: string;
  receipt_version_no: number;
}
export interface LaneBoard {
  board_code: string;
  name: string | null;
  reason: string;
  evidence_refs: string[];
}
export interface LaneBranch {
  opinions?: SectorOpinion[];
  shortlist?: BranchShortlist | null;
  branch_id: string;
  agent_id: string;
  agent_name: string | null;
  version_no: number;
  status: string;
  error: string | null;
  completed: boolean;
  empty_reason: string | null;
  boards: LaneBoard[];
  candidates: LaneCandidate[];
}

const props = defineProps<{
  branches: LaneBranch[];
  runId: string;
  applies: string;
  produced: string;
  live: boolean;
  published: boolean;
  simulation: boolean;
  canWrite: boolean;
  writeReason: string;
  liveCheck: boolean;
  pool: SectorAdoption | null;
  poolError: string;
  checking: boolean;
  poolBusy: boolean;
  verification: string;
  quotaLabel: string;
  feedback: Array<{ instrument_code: string; ok: boolean; message: string }>;
}>();

const emit = defineEmits<{
  reprice: [];
  adopt: [branchId: string, candidate?: LaneCandidate];
}>();

const showInitial = ref(false);
const activeBranch = ref("");
const quotes = ref(new Map<string, StockQuote>());
const pulse = ref<Pulse | null>(null);
const busy = ref(false);
const failed = ref(false);
const quoteDay = ref("");

const summary = computed(() => summarizeSector(props.branches));
const consensus = computed(() => summary.value.stocks.filter((s) => s.branches.size > 1));
const disputed = computed(() => summary.value.stocks.filter((s) => s.disputed));
const moves = computed(
  () => new Map([...(pulse.value?.industries ?? []), ...(pulse.value?.concepts ?? [])].map((b) => [b.code, b.change_pct])),
);
const codes = computed(() => summary.value.stocks.map((s) => s.code).join(","));
const at = computed(() => (pulse.value?.as_of ? quoteTime(pulse.value.as_of).slice(5, 16) : ""));

watch(
  () => [props.runId, props.branches.map((b) => b.branch_id).join(",")],
  () => {
    showInitial.value = false;
    if (!props.branches.some((b) => b.branch_id === activeBranch.value)) {
      activeBranch.value = props.branches[0]?.branch_id ?? "";
    }
  },
  { immediate: true },
);

let seq = 0;
async function readQuotes() {
  const id = ++seq;
  const clock = shanghaiClock(new Date());
  const day =
    props.applies && (props.applies < clock.date || (props.applies === clock.date && clock.minutes >= 570))
      ? props.applies
      : props.produced;
  if (day !== quoteDay.value) {
    pulse.value = null;
    quotes.value = new Map();
  }
  quoteDay.value = day;
  busy.value = false;
  failed.value = false;
  if (!day || day > clock.date || props.live || (day === clock.date && clock.minutes < 570)) return;
  busy.value = true;
  const [p, q] = await Promise.all([
    apiClient.get<Pulse>(`/api/workbench/home/pulse?date=${day}`),
    codes.value
      ? apiClient.get<{ items: StockQuote[] }>(`/api/workbench/home/quotes?date=${day}&codes=${encodeURIComponent(codes.value)}`)
      : null,
  ]);
  if (id !== seq) return;
  busy.value = false;
  failed.value = !p.ok || q?.ok === false;
  pulse.value = p.ok && p.data.date === day ? p.data : null;
  quotes.value = q?.ok ? dayQuotes(q.data.items ?? [], day) : new Map();
}

watch(
  () => [props.runId, props.applies, codes.value, props.live],
  () => {
    pulse.value = null;
    quotes.value = new Map();
    void readQuotes();
  },
  { immediate: true },
);

const timer = setInterval(() => {
  const t = shanghaiClock(new Date());
  if (!document.hidden && !busy.value && props.applies === t.date && t.minutes >= 570 && t.minutes <= 901) {
    void readQuotes();
  }
}, 60000);
onBeforeUnmount(() => {
  seq++;
  clearInterval(timer);
});

function branchLabel(b: LaneBranch) {
  return b.agent_name || `Agent #${b.agent_id}`;
}
function boardName(b: LaneBranch, code: string | null) {
  if (!code) return "板块未记录";
  return b.boards?.find((item) => item.board_code === code)?.name || code;
}
function shortlisted(b: LaneBranch): LaneCandidate[] {
  return (b.candidates ?? [])
    .filter((c) => typeof c.shortlist_rank === "number" && c.shortlist_rank > 0)
    .sort((a, c) => (a.shortlist_rank ?? 99) - (c.shortlist_rank ?? 99));
}
function eliminated(b: LaneBranch): LaneCandidate[] {
  return (b.candidates ?? []).filter((c) => c.shortlist_rank === 0);
}
function unranked(b: LaneBranch): LaneCandidate[] {
  return (b.candidates ?? []).filter((c) => c.shortlist_rank == null);
}
function primaryPicks(b: LaneBranch): LaneCandidate[] {
  return b.shortlist ? shortlisted(b) : unranked(b);
}
function tone(v?: number | null) {
  return v == null || v === 0 ? "" : v > 0 ? "gain" : "loss";
}
function openStock(code: string, name: string | null) {
  openMarketDrawer({ code, name: instrumentName(code, name), kind: "stock" });
}
function openBoard(code: string, name: string | null) {
  openMarketDrawer({ code, name: name || code, kind: "board" });
}
function planZone(c: LaneCandidate): string {
  const p = c.shortlist_item?.plan;
  if (!p) return "";
  if (p.low && p.high) return `${p.window || "盘中"} ${p.low.toFixed(2)}–${p.high.toFixed(2)}`;
  return p.window || "";
}
function planStop(c: LaneCandidate): number | null {
  const stop = c.shortlist_item?.plan?.stop ?? c.entry?.stop_price;
  return typeof stop === "number" && stop > 0 ? stop : null;
}
function cleanCondition(c: LaneCandidate): string {
  const raw = namedText(c.shortlist_item?.condition || c.entry?.condition || "未记录介入条件");
  if (planZone(c) && raw.startsWith("次日")) {
    const idx = raw.indexOf("；");
    if (idx > 0 && idx < raw.length - 1) return raw.slice(idx + 1).trim();
  }
  return raw;
}
function cleanRisk(c: LaneCandidate): string {
  return namedText(c.shortlist_item?.risk || c.entry?.invalidation || c.invalidation || "未记录风险");
}
function branchPoolItems(branchId: string): SectorAdoptionItem[] {
  return (props.pool?.items ?? []).filter((item) => item.branch_id === branchId);
}
function poolItemFor(branchId: string, c: LaneCandidate): SectorAdoptionItem | undefined {
  return branchPoolItems(branchId).find(
    (item) => item.instrument_code === c.instrument_code && item.board_code === c.board_code,
  );
}
function branchAvailable(b: LaneBranch): SectorAdoptionItem[] {
  const all = branchPoolItems(b.branch_id).filter(selectable);
  const picks = shortlisted(b);
  if (!picks.length) return all;
  const pickCodes = new Set(picks.map((p) => p.instrument_code));
  const preferred = all.filter((item) => pickCodes.has(item.instrument_code));
  return preferred.length ? preferred : all;
}
function unavailableText(item?: SectorAdoptionItem): string {
  if (item?.pooled) return "已入池";
  if (!props.canWrite) return props.writeReason || "只读";
  if (!item) return props.poolError || (props.pool ? "不可入池" : "核验中…");
  return selectable(item) ? "" : item.reason || (item.remaining === 0 ? "额度已满" : "不可入池");
}
function ratioText(ratio: number, price: number, stop?: number) {
  const distance = stop && price > stop ? ` · 距止损 ${(price - stop).toFixed(2)} 元` : "";
  return `盈亏比 ${ratio.toFixed(2)}（未扣费）${distance}`;
}
function priceCheckText(c: LaneCandidate, item?: SectorAdoptionItem): string {
  if (!item?.quote_at || item.latest_price == null) return "";
  const stop = c.shortlist_item?.plan?.stop ?? c.entry?.stop_price;
  const ratio =
    item.risk_reward == null
      ? item.risk_reward_note || "缺少计算依据"
      : ratioText(item.risk_reward, item.latest_price, stop);
  return `核验 ${quoteTime(item.quote_at).slice(5, 16)} · 最新价 ${item.latest_price.toFixed(2)} 元 · ${item.zone_position || "入场区间未记录"} · ${ratio}`;
}
</script>

<template>
  <section class="branch-lanes" aria-label="各派自对比精选" :key="runId">
    <header class="lanes-bar">
      <div class="bar-stats num">
        <span><b>{{ summary.completed }}/{{ branches.length }}</b> 派完成</span>
        <span class="sep">·</span>
        <span><b>{{ summary.shortlisted }}</b> 只精选</span>
        <span class="muted">/ {{ summary.stocks.length }} 只初选</span>
        <span v-if="consensus.length" class="tag accent">多派共振 {{ consensus.length }}</span>
        <span v-if="disputed.length" class="tag warn">有分歧 {{ disputed.length }}</span>
        <span class="bar-quote muted">
          <template v-if="at">{{ at }} {{ quoteDay === applies ? "适用日" : "分析日" }}行情</template>
          <template v-else-if="busy">正在核对行情…</template>
          <template v-else-if="applies && !live">暂无可核行情</template>
          <button v-if="failed" type="button" class="link-btn" @click="readQuotes">重试</button>
        </span>
      </div>
      <div class="bar-controls">
        <button v-if="liveCheck && published && !simulation" type="button" class="btn small" :disabled="checking || poolBusy" @click="emit('reprice')">重新核价</button>
        <div class="seg" role="group" aria-label="展示范围">
          <button type="button" :aria-pressed="!showInitial" @click="showInitial = false">只看精选</button>
          <button type="button" :aria-pressed="showInitial" @click="showInitial = true">含初选对照</button>
        </div>
      </div>
    </header>

    <ul v-if="feedback.length" class="feedback-list" role="status">
      <li v-for="res in feedback" :key="res.instrument_code" :class="{ bad: !res.ok }">
        {{ res.instrument_code }} · {{ res.message }}
      </li>
    </ul>

    <nav class="mobile-tabs" aria-label="切换研究流派">
      <button
        v-for="b in branches"
        :key="b.branch_id"
        type="button"
        :aria-pressed="activeBranch === b.branch_id"
        @click="activeBranch = b.branch_id"
      >
        <span>{{ branchLabel(b) }}</span>
        <small class="num">{{ primaryPicks(b).length }}/{{ b.candidates?.length ?? 0 }}</small>
      </button>
    </nav>

    <div class="lanes-grid">
      <article
        v-for="b in branches"
        :key="b.branch_id"
        class="lane"
        :class="{ 'is-active': activeBranch === b.branch_id }"
        data-testid="branch-lane"
      >
        <header class="lane-head">
          <div class="lane-title">
            <h2>{{ branchLabel(b) }}</h2>
            <span class="muted num">v{{ b.version_no }}</span>
            <span v-if="b.status === 'success'" class="tag accent num">
              精选 {{ primaryPicks(b).length }}/{{ b.candidates?.length ?? 0 }}
            </span>
            <span v-else class="tag" :class="b.status === 'failed' ? 'danger' : 'warn'">
              {{ STATUS_LABELS[b.status] ?? b.status }}
            </span>
          </div>
          <div v-if="published && b.completed && !simulation && b.candidates?.length" class="lane-actions">
            <span v-if="branchPoolItems(b.branch_id).length" class="muted num">
              {{ quotaLabel }}剩 {{ branchPoolItems(b.branch_id)[0]?.remaining }}
            </span>
            <button
              type="button"
              class="btn small"
              data-testid="pool-batch"
              :disabled="!canWrite || poolBusy || !branchAvailable(b).length"
              @click="emit('adopt', b.branch_id)"
            >
              一键入池
            </button>
          </div>
        </header>

        <div v-if="b.error" class="lane-alert" role="alert">
          <p class="bad">{{ friendlyBranchError(b.error)?.headline || b.error }}</p>
          <details v-if="friendlyBranchError(b.error)?.technical && friendlyBranchError(b.error)?.technical !== friendlyBranchError(b.error)?.headline">
            <summary>查看技术报错明细</summary>
            <code>{{ friendlyBranchError(b.error)?.technical }}</code>
          </details>
        </div>

        <template v-else-if="!b.completed">
          <p class="lane-empty muted">该流派尚未完成，完成后自动展示本派精选与初选对比。</p>
        </template>

        <template v-else>
          <div v-if="b.boards?.length" class="lane-boards">
            <div class="board-pills">
              <button
                v-for="bd in b.boards"
                :key="bd.board_code"
                type="button"
                class="board-pill num"
                @click="openBoard(bd.board_code, bd.name)"
              >
                <span>{{ bd.name || bd.board_code }}</span>
                <b v-if="moves.get(bd.board_code) != null" :class="tone(moves.get(bd.board_code))">
                  {{ signedPct(moves.get(bd.board_code)) }}
                </b>
              </button>
            </div>
            <details class="board-reasons">
              <summary>本派选板理由 · {{ b.boards.length }} 个方向</summary>
              <p v-for="bd in b.boards" :key="bd.board_code">
                <button type="button" class="link-btn" @click="openBoard(bd.board_code, bd.name)">{{ bd.name || bd.board_code }}</button>
                · {{ namedText(bd.reason) }}
              </p>
            </details>
          </div>

          <div v-if="primaryPicks(b).length" class="picks">
            <section
              v-for="c in primaryPicks(b)"
              :key="`${c.board_code}:${c.instrument_code}`"
              class="pick-card"
              :class="{ 'is-top': c.shortlist_rank === 1 }"
              data-testid="candidate-row"
            >
              <div class="pick-top">
                <div class="pick-id">
                  <span v-if="c.shortlist_rank" class="rank-chip num">#{{ c.shortlist_rank }}</span>
                  <div class="stock-title">
                    <button type="button" class="stock-name" @click="openStock(c.instrument_code, c.name)">
                      {{ instrumentName(c.instrument_code, c.name) }}
                    </button>
                    <code class="stock-code num">{{ c.instrument_code }}</code>
                  </div>
                </div>
                <span v-if="quotes.get(c.instrument_code)" class="quote num">
                  {{ quotes.get(c.instrument_code)?.price.toFixed(2) }}
                  <b :class="tone(quotes.get(c.instrument_code)?.change_pct)">
                    {{ signedPct(quotes.get(c.instrument_code)?.change_pct) }}
                  </b>
                </span>
                <span v-else-if="referencePrice(c)" class="quote muted num">原价 {{ referencePrice(c) }}</span>
              </div>

              <div class="plan-strip num">
                <span v-if="c.shortlist_item?.plan?.entry_score" class="metric accent">
                  推荐 {{ c.shortlist_item.plan.entry_score }}
                </span>
                <span v-if="planZone(c)" class="metric">{{ planZone(c) }}</span>
                <span v-if="planStop(c)" class="metric">止损 {{ planStop(c)?.toFixed(2) }}</span>
                <span class="metric muted">{{ boardName(b, c.board_code) }}</span>
              </div>

              <div class="pick-rules">
                <p class="rule"><b class="rule-k">介入</b><span class="clamp">{{ cleanCondition(c) }}</span></p>
                <p class="rule"><b class="rule-k risk-k">风控</b><span class="clamp muted">{{ cleanRisk(c) }}</span></p>
              </div>

              <div class="pick-foot">
                <details class="pick-detail" :key="`${runId}:${b.branch_id}:${c.instrument_code}`">
                  <summary>
                    对比、依据与反证{{ c.counter_evidence?.length ? ` (${c.counter_evidence.length})` : "" }}
                  </summary>
                  <div class="detail-body">
                    <p v-if="c.shortlist_item?.reason"><strong>派内对比：</strong>{{ namedText(c.shortlist_item.reason) }}</p>
                    <p><strong>完整介入：</strong>{{ namedText(c.shortlist_item?.condition || c.entry?.condition || "未记录") }}</p>
                    <p><strong>完整风控：</strong>{{ cleanRisk(c) }}</p>
                    <p><strong>初选理由：</strong>{{ namedText(c.reason || "未记录") }}</p>
                    <RecomputedFacts
                      :label="branchLabel(b)"
                      :items="c.recomputed"
                      :impact="c.case_impact"
                      :study="studyFor(c.study, c.instrument_code, '个股前复权日线')"
                    />
                    <p v-for="ce in c.counter_evidence" :key="ce">本派反证 · {{ namedText(ce) }}</p>
                    <p v-if="!c.counter_evidence?.length" class="muted">本派未记录反证，不代表没有风险。</p>
                    <div v-if="c.indicators?.length" class="ind-list num">
                      <span v-for="(m, idx) in c.indicators" :key="idx">{{ m.name }} {{ m.value ?? "—" }}{{ m.unit || "" }}</span>
                    </div>
                    <p v-if="published && priceCheckText(c, poolItemFor(b.branch_id, c))" class="check-note num">
                      {{ priceCheckText(c, poolItemFor(b.branch_id, c)) }}
                    </p>
                  </div>
                </details>

                <div class="pick-op">
                  <span v-if="!published || simulation" class="muted">仅供查阅</span>
                  <span
                    v-else-if="unavailableText(poolItemFor(b.branch_id, c))"
                    class="muted op-note"
                    :title="unavailableText(poolItemFor(b.branch_id, c))"
                  >
                    {{ poolItemFor(b.branch_id, c)?.pooled ? "已入池" : !canWrite ? "只读" : "不可入池" }}
                  </span>
                  <button
                    v-else
                    type="button"
                    class="btn small"
                    data-testid="pool-add"
                    :disabled="poolBusy"
                    @click="emit('adopt', b.branch_id, c)"
                  >
                    入池
                  </button>
                </div>
              </div>
            </section>
          </div>

          <p v-else class="lane-empty muted" data-testid="branch-empty">
            {{ b.empty_reason ? `本派空名单：${namedText(b.empty_reason)}` : "本派对比后暂无精选标的。" }}
          </p>

          <p v-if="b.shortlist && primaryPicks(b).length < 2 && b.shortlist.shortfall" class="shortfall">
            {{ namedText(b.shortlist.shortfall) }}
          </p>

          <details v-if="eliminated(b).length" class="elim-fold" :open="showInitial">
            <summary>
              初选未入选 · {{ eliminated(b).length }} 只（{{ eliminated(b).map((c) => instrumentName(c.instrument_code, c.name)).join("、") }}）
            </summary>
            <div v-for="c in eliminated(b)" :key="`${c.board_code}:${c.instrument_code}`" class="elim-item" data-testid="candidate-row">
              <div class="pick-top">
                <button type="button" class="stock-name" @click="openStock(c.instrument_code, c.name)">
                  {{ instrumentName(c.instrument_code, c.name) }}
                </button>
                <code class="stock-code num">{{ c.instrument_code }}</code>
                <span v-if="c.shortlist_item?.plan?.entry_score" class="metric muted num">推荐 {{ c.shortlist_item.plan.entry_score }}</span>
                <span v-if="quotes.get(c.instrument_code)" class="quote num">
                  {{ quotes.get(c.instrument_code)?.price.toFixed(2) }}
                  <b :class="tone(quotes.get(c.instrument_code)?.change_pct)">
                    {{ signedPct(quotes.get(c.instrument_code)?.change_pct) }}
                  </b>
                </span>
              </div>
              <p class="elim-reason">{{ namedText(c.shortlist_item?.reason || c.reason || "初选对比未入选") }}</p>
              <div class="pick-foot">
                <details class="pick-detail">
                  <summary>查看初选与风控明细</summary>
                  <div class="detail-body">
                    <p><strong>观察条件：</strong>{{ namedText(c.shortlist_item?.condition || c.entry?.condition || "仅观察") }}</p>
                    <p><strong>风险排雷：</strong>{{ cleanRisk(c) }}</p>
                    <p><strong>初选理由：</strong>{{ namedText(c.reason || "未记录") }}</p>
                    <p v-for="ce in c.counter_evidence" :key="ce">本派反证 · {{ namedText(ce) }}</p>
                  </div>
                </details>
                <div class="pick-op">
                  <span v-if="!published || simulation" class="muted">仅供查阅</span>
                  <span v-else-if="unavailableText(poolItemFor(b.branch_id, c))" class="muted">
                    {{ unavailableText(poolItemFor(b.branch_id, c)) }}
                  </span>
                  <button v-else type="button" class="btn small" :disabled="poolBusy" @click="emit('adopt', b.branch_id, c)">
                    入池
                  </button>
                </div>
              </div>
            </div>
          </details>

          <details v-if="b.opinions?.length" class="opinions-fold">
            <summary>未提名意见 · {{ b.opinions.length }} 只</summary>
            <p v-for="op in b.opinions" :key="op.code">
              <strong class="num">{{ op.code }}</strong> · {{ boardName(b, op.board_code) }} ·
              {{ op.decision === "oppose" ? "反对当前介入" : "证据不足" }}：{{ namedText(op.reason) }}
            </p>
          </details>
        </template>
      </article>
    </div>

    <p v-if="verification" class="muted verify-foot">{{ verification }}</p>
  </section>
</template>

<style scoped>
.branch-lanes {
  margin: 12px 0 16px;
  font-size: 13px;
  line-height: 1.55;
  overflow-wrap: anywhere;
}
.lanes-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px 14px;
  padding: 10px 14px;
  margin-bottom: 12px;
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
}
.bar-stats,
.bar-controls,
.lane-head,
.lane-title,
.lane-actions,
.board-pills,
.pick-top,
.plan-strip,
.pick-foot {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 8px;
}
.bar-stats b {
  color: var(--hs-text-primary);
  font-size: 15px;
}
.sep {
  color: var(--hs-border-strong);
}
.bar-quote {
  margin-left: 4px;
  font-size: 12px;
}
.seg {
  display: inline-flex;
  padding: 2px;
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
}
.seg button {
  border: 0;
  background: none;
  color: var(--hs-text-secondary);
  padding: 4px 10px;
  border-radius: 5px;
  cursor: pointer;
  font: inherit;
  font-size: 12px;
}
.seg button[aria-pressed="true"] {
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
  font-weight: 600;
}
.feedback-list {
  margin: 0 0 10px;
  padding-left: 18px;
  font-size: 12px;
}
.mobile-tabs {
  display: none;
  gap: 6px;
  margin-bottom: 10px;
}
.mobile-tabs button {
  flex: 1;
  min-width: 0;
  min-height: 44px;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 2px;
  padding: 6px 8px;
  border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-inset);
  color: var(--hs-text-secondary);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.mobile-tabs button[aria-pressed="true"] {
  border-color: var(--hs-accent-border);
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
  font-weight: 600;
}
.lanes-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
  align-items: start;
}
.lane {
  min-width: 0;
  padding: 12px;
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.lane-head {
  justify-content: space-between;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--hs-border-subtle);
}
.lane-title h2 {
  margin: 0;
  font-size: 15px;
  color: var(--hs-text-primary);
}
.tag {
  font-size: 11px;
  font-weight: 600;
  padding: 2px 6px;
  border-radius: 5px;
  background: var(--hs-bg-inset);
  color: var(--hs-text-secondary);
}
.tag.accent {
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
}
.tag.warn {
  background: var(--hs-warn-soft);
  color: var(--hs-status-warn);
}
.tag.danger {
  background: var(--hs-danger-soft);
  color: var(--hs-status-danger);
}
.lane-boards {
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.board-pill {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 3px 8px;
  border-radius: 999px;
  border: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-inset);
  color: var(--hs-text-primary);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.board-pill:hover {
  border-color: var(--hs-accent-border);
  color: var(--hs-accent-text);
}
.board-reasons summary,
.pick-detail summary,
.elim-fold summary,
.opinions-fold summary {
  cursor: pointer;
  font-size: 12px;
  color: var(--hs-text-secondary);
}
.board-reasons summary:hover,
.pick-detail summary:hover,
.elim-fold summary:hover,
.opinions-fold summary:hover,
.link-btn {
  color: var(--hs-accent-text);
}
.board-reasons p,
.opinions-fold p {
  margin: 5px 0 0;
  font-size: 12px;
  color: var(--hs-text-secondary);
}
.link-btn,
.stock-name {
  border: 0;
  background: none;
  padding: 0;
  font: inherit;
  cursor: pointer;
  text-align: left;
}
.picks {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.pick-card {
  padding: 10px 12px;
  border-radius: var(--hs-radius-inset);
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  display: flex;
  flex-direction: column;
  gap: 7px;
}
.pick-card.is-top {
  border-color: var(--hs-accent-border);
}
.pick-top {
  justify-content: space-between;
  flex-wrap: nowrap;
  gap: 6px;
}
.pick-id {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.stock-title {
  display: flex;
  flex-direction: column;
  line-height: 1.25;
  min-width: 0;
}
.rank-chip {
  font-size: 11px;
  font-weight: 700;
  padding: 1px 6px;
  border-radius: 5px;
  background: var(--hs-accent);
  color: var(--hs-on-accent);
  flex-shrink: 0;
}
.stock-name {
  font-size: 14.5px;
  font-weight: 650;
  color: var(--hs-text-primary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.stock-name:hover {
  color: var(--hs-accent-text);
}
.stock-code {
  font-size: 11px;
  color: var(--hs-text-muted);
}
.quote {
  margin-left: auto;
  flex-shrink: 0;
  white-space: nowrap;
  font-size: 13px;
  font-weight: 600;
  color: var(--hs-text-primary);
}
.gain {
  color: var(--hs-market-up);
}
.loss {
  color: var(--hs-market-down);
}
.plan-strip {
  gap: 5px 6px;
}
.metric {
  font-size: 12px;
  padding: 2px 7px;
  border-radius: 5px;
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  color: var(--hs-text-primary);
}
.metric.accent {
  background: var(--hs-accent-soft);
  border-color: var(--hs-accent-border);
  color: var(--hs-accent-text);
  font-weight: 600;
}
.pick-rules {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.rule {
  margin: 0;
  display: grid;
  grid-template-columns: 30px minmax(0, 1fr);
  gap: 4px;
  font-size: 12.5px;
}
.rule-k {
  color: var(--hs-accent-text);
  font-weight: 600;
}
.risk-k {
  color: var(--hs-status-danger);
}
.clamp {
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.pick-foot {
  justify-content: space-between;
  align-items: flex-start;
  padding-top: 4px;
  border-top: 1px dashed var(--hs-border-subtle);
}
.pick-detail {
  flex: 1;
  min-width: 0;
}
.detail-body {
  margin-top: 8px;
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 12px;
  color: var(--hs-text-secondary);
}
.detail-body p {
  margin: 0;
}
.detail-body strong {
  color: var(--hs-text-primary);
}
.ind-list {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 10px;
  font-size: 11.5px;
  color: var(--hs-text-muted);
}
.check-note {
  color: var(--hs-accent-text);
}
.pick-op {
  flex-shrink: 0;
  font-size: 12px;
}
.shortfall {
  margin: 0;
  font-size: 12px;
  color: var(--hs-status-warn);
}
.lane-empty,
.lane-alert {
  margin: 4px 0;
  font-size: 12.5px;
}
.lane-alert p {
  margin: 0;
}
.elim-fold,
.opinions-fold {
  padding-top: 6px;
  border-top: 1px solid var(--hs-border-subtle);
}
.elim-item {
  margin-top: 8px;
  padding-top: 8px;
  border-top: 1px dashed var(--hs-border-subtle);
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.elim-reason {
  margin: 0;
  font-size: 12px;
  color: var(--hs-text-secondary);
}
.muted {
  color: var(--hs-text-secondary);
}
.bad {
  color: var(--hs-status-danger);
}
.verify-foot {
  margin: 8px 0 0;
  font-size: 12px;
}

@media (max-width: 1180px) {
  .lanes-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
@media (max-width: 960px) {
  .mobile-tabs {
    display: flex;
  }
  .lanes-grid {
    grid-template-columns: minmax(0, 1fr);
  }
  .lane {
    display: none;
  }
  .lane.is-active {
    display: flex;
  }
  .seg button,
  .board-pill,
  .pick-foot button,
  .lane-actions button {
    min-height: 36px;
  }
}
</style>
