// 主题研究的纯格式化与图表计算：主题分组、归一化走势折线、进场推荐度折线、四面读数与缺项。
// 页面只负责取数与排版，这里的函数全部无副作用，单测直接覆盖。

/** 四档结论（与后端 TopicVerdictValues 一致）。 */
export type TopicVerdict = "worth_entry" | "small_try" | "watch" | "avoid";

export const TOPIC_VERDICT_ORDER: TopicVerdict[] = ["worth_entry", "small_try", "watch", "avoid"];

export const TOPIC_VERDICT_LABEL: Record<TopicVerdict, string> = {
  worth_entry: "值得入场",
  small_try: "可小仓试",
  watch: "观察",
  avoid: "不入场",
};

/** 结论徽章语气：值得入场 / 可小仓试用正向，观察用中性，不入场用弱化。 */
export type VerdictTone = "strong" | "soft" | "neutral" | "muted";

export function verdictTone(verdict: string): VerdictTone {
  switch (verdict) {
    case "worth_entry":
      return "strong";
    case "small_try":
      return "soft";
    case "avoid":
      return "muted";
    default:
      return "neutral";
  }
}

export function verdictLabel(verdict: string): string {
  return TOPIC_VERDICT_LABEL[verdict as TopicVerdict] ?? "未知结论";
}

/** 锚定类型徽章文案；none 表示无商品/行业锚。 */
export const ANCHOR_LABEL: Record<string, string> = {
  direct: "直锚",
  semi: "半锚",
  proxy: "代理",
  ref: "弱锚",
  none: "无锚",
};

export function anchorLabel(anchorType: string | null | undefined): string {
  const key = (anchorType ?? "").trim();
  return key ? ANCHOR_LABEL[key] ?? key : "无锚";
}

/** 周期分组与主题列表行：支持新版周期研究字段与旧版主题研究回退。 */
export interface CyclicalSignal {
  kind: string;
  severity: "high" | "medium" | "info" | string;
  label: string;
  detail: string;
}

export interface CyclicalMetricsSummary {
  trade_date: string;
  driver_mode: "futures" | "capacity" | string;
  commodity_code: string;
  commodity_close: number | null;
  commodity_ret_5d: number | null;
  commodity_ret_20d: number | null;
  commodity_ret_60d: number | null;
  commodity_pct_rank: number | null;
  window_days: number;
  term_structure: string;
  roll_yield_annual: number | null;
  spread_label: string;
  spread_value: number | null;
  spread_delta_20d: number | null;
  spread_pct_rank: number | null;
  spread_trend: string;
  divergence_state: string;
  divergence_20d: number | null;
  industry_ret_20d: number | null;
  signals: CyclicalSignal[];
  data_gaps: string[];
  computed_at: string;
}

export interface CyclicalReportSummary {
  topic_code: string;
  trade_date: string;
  run_id: string;
  revision_no: number;
  trigger_kind: string;
  cycle_stage: string;
  profit_transmission_md: string;
  weekly_delta_md: string;
  core_hypothesis: string;
  counter_evidence: string;
  falsification_triggers: string[];
  value_handoff: { recommended?: boolean; reason?: string; priority_codes?: string[] };
  symbols: Array<{
    symbol_code: string;
    symbol_name?: string;
    chain_role?: string;
    stance: string;
    recommend_score: number;
    valuation_note: string;
    cost_edge?: string;
    price_note: string;
    entry_trigger?: string;
    risk_note: string;
  }>;
  summary_md: string;
  data_gaps: string[];
  evidence_refs: string[];
  created_at: string;
}

export interface TopicListRow {
  topic_code: string;
  name: string;
  job_code: string;
  branch_id: string;
  category: string;
  driver_mode?: string;
  spread_formula?: string;
  commodity_codes?: string[];
  industry_index_code?: string;
  latest_date: string;
  symbol_count: number;
  top_score: number | null;
  verdict_counts: Record<string, number>;
  verdict_count: number;
  latest_run_id: string;
  run_status: string;
  latest_metrics?: CyclicalMetricsSummary | null;
  latest_report?: CyclicalReportSummary | null;
}

export interface TopicGroup {
  key: string;
  label: string;
  topics: TopicListRow[];
}

/** 有色金属分组键：同一任务下多条并行分支归为一组（旧版兼容）。 */
export const NONFERROUS_JOB = "topic_nonferrous";

export const CYCLICAL_CATEGORY_ORDER = ["metals", "energy", "agri", "capacity"] as const;

export const CYCLICAL_CATEGORY_LABEL: Record<string, string> = {
  metals: "有色与能源金属",
  energy: "能源与黑色",
  agri: "农化与农牧",
  capacity: "产能与运价周期",
};

/**
 * 分组规则：
 * - 新版周期研究按 category（metals/energy/agri/capacity）聚成 4 大分组；
 * - 旧版主题数据按 job_code 分组，保持向后兼容。
 * 组内顺序沿用接口顺序（sort_order），不重排。
 */
export function groupTopics(topics: TopicListRow[]): TopicGroup[] {
  const groups: TopicGroup[] = [];
  const index = new Map<string, TopicGroup>();
  for (const topic of topics) {
    const isCyclicalCat = topic.category in CYCLICAL_CATEGORY_LABEL;
    const key = isCyclicalCat ? topic.category : (topic.job_code || topic.topic_code);
    let group = index.get(key);
    if (!group) {
      group = {
        key,
        label: isCyclicalCat
          ? CYCLICAL_CATEGORY_LABEL[key]!
          : (key === NONFERROUS_JOB ? "有色金属" : topic.name),
        topics: [],
      };
      index.set(key, group);
      groups.push(group);
    }
    group.topics.push(topic);
  }
  return groups;
}

// ---------------------------------------------------------------------------
// 周期研究语义标签与格式化
// ---------------------------------------------------------------------------

export function driverModeLabel(mode: string | null | undefined): string {
  return mode === "capacity" ? "产能驱动" : "期货驱动";
}

export function cycleStageLabel(stage: string | null | undefined): string {
  switch ((stage ?? "").trim()) {
    case "clearing": return "出清期";
    case "bottoming": return "左侧筑底";
    case "recovery": return "右侧复苏";
    case "overheating": return "景气高点";
    case "uncertain": return "待核";
    default: return "未建档";
  }
}

export function cycleStageTone(stage: string | null | undefined): "ok" | "warn" | "danger" | "accent" | "muted" {
  switch ((stage ?? "").trim()) {
    case "bottoming": return "accent";
    case "recovery": return "ok";
    case "overheating": return "danger";
    case "clearing": return "warn";
    default: return "muted";
  }
}

export function termStructureLabel(structure: string | null | undefined): string {
  switch ((structure ?? "").trim()) {
    case "backwardation": return "Back 升水";
    case "contango": return "Contango 贴水";
    case "flat": return "平水";
    default: return "—";
  }
}

export function termStructureTone(structure: string | null | undefined): "ok" | "warn" | "danger" | "muted" {
  switch ((structure ?? "").trim()) {
    case "backwardation": return "danger";
    case "contango": return "ok";
    case "flat": return "muted";
    default: return "muted";
  }
}

export function divergenceLabel(state: string | null | undefined): string {
  switch ((state ?? "").trim()) {
    case "bottom_divergence": return "底部抗跌";
    case "top_divergence": return "高位滞涨";
    case "aligned": return "同向";
    default: return "—";
  }
}

export function divergenceTone(state: string | null | undefined): "accent" | "warn" | "muted" {
  switch ((state ?? "").trim()) {
    case "bottom_divergence": return "accent";
    case "top_divergence": return "warn";
    default: return "muted";
  }
}

export function spreadTrendLabel(trend: string | null | undefined): string {
  switch ((trend ?? "").trim()) {
    case "expanding": return "扩张";
    case "compressing": return "收窄";
    case "stable": return "平稳";
    default: return "—";
  }
}

export function chainRoleLabel(role: string | null | undefined): string {
  switch ((role ?? "").trim()) {
    case "upstream_resource": return "上游资源";
    case "integrated_leader": return "一体化龙头";
    case "cost_leader": return "低成本龙头";
    case "midstream_smelting": return "中游冶炼加工";
    case "wind_turbine": return "风电整机";
    case "wind_component": return "风电零部件";
    default: return "产业链标的";
  }
}

export function stanceLabel(stance: string | null | undefined): string {
  switch ((stance ?? "").trim()) {
    case "left_watch": return "左侧跟踪";
    case "right_entry": return "右侧关注";
    case "hold_watch": return "中性观察";
    case "avoid": return "回避";
    default: return "待评估";
  }
}

export function stanceTone(stance: string | null | undefined): "accent" | "strong" | "neutral" | "muted" {
  switch ((stance ?? "").trim()) {
    case "right_entry": return "strong";
    case "left_watch": return "accent";
    case "avoid": return "muted";
    default: return "neutral";
  }
}

export function triggerKindLabel(kind: string | null | undefined): string {
  switch ((kind ?? "").trim()) {
    case "weekly": return "周度研究";
    case "event": return "异动复核";
    case "manual": return "手动运行";
    default: return kind ? kind : "研究";
  }
}

export function formatSignedPct(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  const sign = value > 0 ? "+" : value < 0 ? "" : "";
  const arrow = value > 0 ? "▲" : value < 0 ? "▼" : "";
  return `${arrow}${arrow ? " " : ""}${sign}${value.toFixed(2)}%`;
}

/** 在途状态：只有 running / prechecking 视为在途，其余（成功、失败、无运行）都不标点。 */
export function isRunActive(status: string | null | undefined): boolean {
  const s = (status ?? "").trim().toLowerCase();
  return s === "running" || s === "prechecking" || s === "queued" || s === "pending";
}

/** 运行状态中文标签；空状态给「未运行」。 */
export const RUN_STATUS_LABEL: Record<string, string> = {
  running: "执行中",
  prechecking: "预检中",
  queued: "排队中",
  pending: "待执行",
  success: "已完成",
  failed: "失败",
  partial: "部分完成",
  skipped: "已跳过",
};

export function runStatusLabel(status: string | null | undefined): string {
  const key = (status ?? "").trim().toLowerCase();
  if (!key) return "未运行";
  return RUN_STATUS_LABEL[key] ?? key;
}

// ---------------------------------------------------------------------------
// 折线图几何：统一在 0–1 的归一化坐标里算点，再由调用方乘宽高转 SVG。
// ---------------------------------------------------------------------------

export interface Box {
  width: number;
  height: number;
  /** 绘图区内边距（左上右下），默认 0。 */
  padTop?: number;
  padRight?: number;
  padBottom?: number;
  padLeft?: number;
}

export interface PlotPoint {
  x: number;
  y: number;
}

/** 价格序列的起点归一化：首日 = 0%，其余按 (v/base - 1) * 100。空序列或基准非正给空数组。 */
export function normalizeSeries(values: number[]): number[] {
  const base: number | undefined = values[0];
  if (base === undefined || !Number.isFinite(base) || base <= 0) return [];
  return values.map((value) => (Number.isFinite(value) ? round2((value / base - 1) * 100) : Number.NaN));
}

/** 序列最新一日相对起点的涨跌幅（%）；不足两个点或基准非法时给 null，不补零。 */
export function latestChangePct(values: number[]): number | null {
  const norm = normalizeSeries(values);
  if (norm.length < 2) return null;
  const last = norm[norm.length - 1];
  return last === undefined || Number.isNaN(last) ? null : last;
}

/**
 * 折线路径：按 x 位置映射到像素坐标。
 * - 纵轴按给定 [min, max] 固定（推荐度用 0–100），空区间给中心线；
 * - 缺数（NaN / null）处断开，不连线段，返回多段子路径。
 */
export function buildPolyline(
  points: Array<PlotPoint | null>,
  box: Box,
  range: { min: number; max: number },
): string[] {
  const { innerWidth, innerHeight, left, top } = innerBox(box);
  const span = range.max - range.min;
  const segments: string[] = [];
  let current: string[] = [];
  for (const point of points) {
    if (!point || !Number.isFinite(point.x) || !Number.isFinite(point.y)) {
      if (current.length) segments.push(current.join(" "));
      current = [];
      continue;
    }
    const x = round2(left + point.x * innerWidth);
    const y = round2(top + (span > 0 ? (range.max - point.y) / span : 0.5) * innerHeight);
    current.push(`${x},${y}`);
  }
  if (current.length) segments.push(current.join(" "));
  return segments;
}

/** 单点系列也要能画出来：把只有一个点的子路径转成 [x, y]，调用方画圆点。 */
export function singlePoints(points: Array<PlotPoint | null>, box: Box, range: { min: number; max: number }): Array<PlotPoint> {
  const { innerWidth, innerHeight, left, top } = innerBox(box);
  const span = range.max - range.min;
  const out: Array<PlotPoint> = [];
  points.forEach((point, index) => {
    if (!point || !Number.isFinite(point.x) || !Number.isFinite(point.y)) return;
    const prev = points[index - 1];
    const next = points[index + 1];
    if (prev && next) return;
    out.push({
      x: round2(left + point.x * innerWidth),
      y: round2(top + (span > 0 ? (range.max - point.y) / span : 0.5) * innerHeight),
    });
  });
  return out;
}



/** 定点横坐标：第 i 天落在 [0,1]；只有一天时居中。 */
export function stepX(index: number, total: number): number {
  if (total <= 1) return 0.5;
  return index / (total - 1);
}

/** 线的数值域：给定数据或固定域，两端留 4% 呼吸位；全平序列给 ±1 的最小跨度。 */
export function valueRange(values: Array<number | null>, fixed?: { min: number; max: number }): { min: number; max: number } {
  if (fixed) return fixed;
  const finite = values.filter((v): v is number => typeof v === "number" && Number.isFinite(v));
  if (finite.length === 0) return { min: -1, max: 1 };
  let min = Math.min(...finite);
  let max = Math.max(...finite);
  if (min === max) {
    min -= 1;
    max += 1;
  }
  const pad = (max - min) * 0.04;
  return { min: round2(min - pad), max: round2(max + pad) };
}

/** 纵轴刻度：固定 0–100 时每 25 一档；自适应域按 4 档取整。 */
export function axisTicks(range: { min: number; max: number }, count = 4): number[] {
  const ticks: number[] = [];
  for (let i = 0; i <= count; i += 1) ticks.push(round2(range.min + ((range.max - range.min) * i) / count));
  return ticks;
}

/**
 * 成交/走势线的主题色：按最后一日涨跌给 tone。
 * 归一化走势里没有昨收，用相对起点的正负作为指示色。
 */
export function toneOf(value: number | null | undefined): "up" | "down" | "flat" {
  if (typeof value !== "number" || !Number.isFinite(value)) return "flat";
  if (value > 0) return "up";
  if (value < 0) return "down";
  return "flat";
}

/**
 * 折线配色池：按序列顺序取色，超出后循环。
 * 只用主信号色、涨跌双色与两个中性灰，不用 --hs-status-ok（与 --hs-market-down 同为绿色，
 * 两条线会撞色）与 --hs-status-warn（已与危险色系接近），保证同一张图里每线可分辨。
 */
export const SERIES_TONE_CLASS = ["series-a", "series-b", "series-c", "series-d", "series-e", "series-f"] as const;

export function seriesToneClass(index: number): string {
  return SERIES_TONE_CLASS[index % SERIES_TONE_CLASS.length]!;
}

// ---------------------------------------------------------------------------
// 数值格式化：所有数字走 .num；缺数统一给破折号，不补零。
// ---------------------------------------------------------------------------

export const DASH = "—";

function round2(value: number): number {
  return Math.round(value * 100) / 100;
}

export function formatPrice(value: number | null | undefined): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return DASH;
  return value.toFixed(2);
}

/** 带符号的百分比：`+1.23% / -0.45% / —`。 */
export function formatPct(value: number | null | undefined, digits = 2): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return DASH;
  const sign = value > 0 ? "+" : value < 0 ? "-" : "";
  return `${sign}${Math.abs(value).toFixed(digits)}%`;
}

/** 涨跌双编码：`▲ +1.23% / ▼ -0.45% / — 0.00%`。 */
export function signedArrow(value: number | null | undefined, digits = 2): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return DASH;
  if (value > 0) return `▲ ${formatPct(value, digits)}`;
  if (value < 0) return `▼ ${formatPct(value, digits)}`;
  return `— ${formatPct(value, digits)}`;
}

/** 进场推荐度（1–100）展示；空值给破折号。 */
export function formatScore(value: number | null | undefined): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return DASH;
  return String(Math.round(value));
}

/** 推荐度分档：用于进度条宽度与语气。 */
export function scoreBand(value: number | null | undefined): "high" | "mid" | "low" | "none" {
  if (typeof value !== "number" || !Number.isFinite(value)) return "none";
  if (value >= 70) return "high";
  if (value >= 45) return "mid";
  return "low";
}

/** 均线位置文案：接口给的是人读描述，空值写缺项。 */
export function maPositionText(value: string | null | undefined): string {
  const text = (value ?? "").trim();
  return text || "均线位置缺项";
}

/** 盈亏比摘要：接口给自由文本，空值写「盈亏比待算」。 */
export function rrText(value: string | null | undefined): string {
  const text = (value ?? "").trim();
  return text || "盈亏比待算";
}

// ---------------------------------------------------------------------------
// 四面读数：four_dims 由 Agent 提交，键名不完全固定；按常见中文键与英文键归一。
// ---------------------------------------------------------------------------

export interface FourDimReading {
  key: "fundamental" | "technical" | "news" | "rr";
  label: string;
  /** 一句话读数（可能是纯文本或结构化对象的摘要）。 */
  reading: string;
  /** 该面的证据列表。 */
  evidence: string[];
}

export const FOUR_DIM_LABEL: Record<FourDimReading["key"], string> = {
  fundamental: "基本面",
  technical: "技术面",
  news: "消息面",
  rr: "盈亏比",
};

const FOUR_DIM_ALIASES: Array<{ key: FourDimReading["key"]; names: string[] }> = [
  { key: "fundamental", names: ["fundamental", "fundamentals", "basic", "基本面", "fundamental_view"] },
  { key: "technical", names: ["technical", "technicals", "tech", "技术面", "技术"] },
  { key: "news", names: ["news", "message", "sentiment", "消息面", "消息"] },
  { key: "rr", names: ["rr", "reward_risk", "risk_reward", "riskreward", "盈亏比", "risk"] },
];

function dimTextOf(value: unknown): string {
  if (value === null || value === undefined) return "";
  if (typeof value === "string") return value.trim();
  if (typeof value === "number") return String(value);
  if (Array.isArray(value)) {
    return value.map(dimTextOf).filter(Boolean).join("；");
  }
  if (typeof value === "object") {
    const rec = value as Record<string, unknown>;
    for (const key of ["reading", "summary", "view", "conclusion", "text", "desc"]) {
      const text = dimTextOf(rec[key]);
      if (text) return text;
    }
  }
  return "";
}

function dimEvidenceOf(value: unknown): string[] {
  if (!value || typeof value !== "object" || Array.isArray(value)) return [];
  const rec = value as Record<string, unknown>;
  for (const key of ["evidence", "evidences", "points", "items", "facts", "details"]) {
    const raw = rec[key];
    if (Array.isArray(raw)) return raw.map(dimTextOf).filter(Boolean);
  }
  return [];
}

/**
 * 把 four_dims 解析成固定顺序的四条读数。
 * 未提交的面显示为空读数（页面标「该面未提交读数」），不编造内容。
 */
export function parseFourDims(raw: unknown): FourDimReading[] {
  const dims = raw && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>) : {};
  return FOUR_DIM_ALIASES.map(({ key, names }) => {
    let matched: unknown = undefined;
    for (const name of names) {
      if (dims[name] !== undefined) {
        matched = dims[name];
        break;
      }
    }
    return {
      key,
      label: FOUR_DIM_LABEL[key],
      reading: dimTextOf(matched),
      evidence: dimEvidenceOf(matched),
    };
  });
}

/** 缺项列表：接口给字符串数组，但历史数据可能给对象数组；统一成可读文本。 */
export function parseGaps(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  return raw
    .map((item) => {
      if (typeof item === "string") return item.trim();
      if (item && typeof item === "object") {
        const rec = item as Record<string, unknown>;
        return String(rec.message ?? rec.reason ?? rec.detail ?? "").trim();
      }
      return "";
    })
    .filter(Boolean);
}

// ---------------------------------------------------------------------------
// 技术面与盈亏比明细：metrics 是 calc_topic_metrics 的回读，字段可能缺。
// ---------------------------------------------------------------------------

export interface SupportRow {
  label: string;
  price: string;
  rr: string;
  note: string;
}

export interface MetricsView {
  tradeDate: string;
  ma20: string;
  ma60: string;
  atr14: string;
  high20: string;
  low20: string;
  volumeRatio: string;
  resistance: string;
  resistanceKind: string;
  targetOpen: boolean;
  overRange: boolean;
  resonance: boolean;
  supports: SupportRow[];
}

function numOrDash(value: unknown, digits = 2): string {
  const n = typeof value === "number" ? value : Number(value);
  return Number.isFinite(n) && typeof value !== "boolean" && value !== null && value !== undefined
    ? n.toFixed(digits)
    : DASH;
}

function strOf(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

/** 把主题结论里的 metrics JSON 抽成详情抽屉用的可读行。 */
export function parseMetrics(raw: unknown): MetricsView {
  const metrics = raw && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>) : {};
  const supportsRaw = Array.isArray(metrics.support_levels) ? metrics.support_levels : [];
  const supports = supportsRaw
    .map((item) => {
      if (!item || typeof item !== "object") return null;
      const rec = item as Record<string, unknown>;
      const label = strOf(rec.label) || strOf(rec.kind);
      if (!label) return null;
      return {
        label,
        price: numOrDash(rec.price),
        rr: numOrDash(rec.rr),
        note: strOf(rec.kind),
      };
    })
    .filter((row): row is SupportRow => row !== null);
  return {
    tradeDate: strOf(metrics.trade_date),
    ma20: numOrDash(metrics.ma20),
    ma60: numOrDash(metrics.ma60),
    atr14: numOrDash(metrics.atr14),
    high20: numOrDash(metrics.high20),
    low20: numOrDash(metrics.low20),
    volumeRatio: typeof metrics.volume_ratio === "number" ? `${metrics.volume_ratio.toFixed(2)}×` : DASH,
    resistance: numOrDash(metrics.resistance_target),
    resistanceKind: strOf(metrics.resistance_kind),
    targetOpen: Boolean(metrics.target_open),
    overRange: Boolean(metrics.over_range),
    resonance: Boolean(metrics.resonance),
    supports,
  };
}

/** 强压力位的来源说明：前高 / 放量密集区，取不到时写缺项。 */
export function resistanceKindText(kind: string): string {
  switch (kind) {
    case "prior_high":
    case "high_250":
    case "prev_high":
      return "250 日确认前高";
    case "dense_vwap":
    case "volume_cluster":
      return "连续放量密集区中枢";
    default:
      return kind ? kind : "来源未标注";
  }
}

// ---------------------------------------------------------------------------
// 日期与简报状态
// ---------------------------------------------------------------------------

/** 邮件发送状态徽章：sent / failed / pending 等。 */
export function mailBadge(status: string | null | undefined): { label: string; tone: "ok" | "warn" | "danger" | "muted" } {
  switch ((status ?? "").trim().toLowerCase()) {
    case "sent":
      return { label: "邮件已发送", tone: "ok" };
    case "failed":
      return { label: "邮件发送失败", tone: "danger" };
    case "skipped":
      return { label: "邮件未发送", tone: "muted" };
    case "pending":
      return { label: "邮件待发送", tone: "warn" };
    default:
      return { label: "邮件状态未记录", tone: "muted" };
  }
}

/** 北京时间截断到分钟：`2026-12-10 21:05`；不可解析给破折号。 */
export function formatBeijingMinute(value: string | null | undefined): string {
  if (!value) return DASH;
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return DASH;
  return new Intl.DateTimeFormat("sv-SE", {
    timeZone: "Asia/Shanghai",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
  }).format(at);
}

/** 从 Markdown 摘要里取纯文本首段（详情抽屉的引导句），保留换行。 */
export function markdownPlainText(md: string | null | undefined): string {
  const text = (md ?? "").replace(/\r\n?/g, "\n").trim();
  if (!text) return "";
  return text
    .replace(/^#{1,6}\s+/gm, "")
    .replace(/\*\*([^*]+)\*\*/g, "$1")
    .replace(/`([^`]+)`/g, "$1")
    .replace(/^\s*[-*+]\s+/gm, "· ")
    .trim();
}

/** Markdown 摘要按空行切成段落，供正文排版。 */
export function markdownBlocks(md: string | null | undefined): Array<{ kind: "heading" | "bullet" | "text"; text: string }> {
  const lines = (md ?? "").replace(/\r\n?/g, "\n").split("\n");
  const blocks: Array<{ kind: "heading" | "bullet" | "text"; text: string }> = [];
  for (const raw of lines) {
    const line = raw.trim();
    if (!line) continue;
    const heading = /^#{1,6}\s+(.*)$/.exec(line);
    if (heading) {
      blocks.push({ kind: "heading", text: heading[1]!.replace(/\*\*/g, "").trim() });
      continue;
    }
    const bullet = /^[-*+]\s+(.*)$/.exec(line);
    if (bullet) {
      blocks.push({ kind: "bullet", text: stripInline(bullet[1]!) });
      continue;
    }
    blocks.push({ kind: "text", text: stripInline(line) });
  }
  return blocks;
}

function stripInline(text: string): string {
  return text.replace(/\*\*([^*]+)\*\*/g, "$1").replace(/`([^`]+)`/g, "$1").trim();
}

/** 简报里取几条要点（highlights）：数组元素可能是字符串或 {text|title} 对象。 */
export function parseHighlights(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  return raw
    .map((item) => {
      if (typeof item === "string") return item.trim();
      if (item && typeof item === "object") {
        const rec = item as Record<string, unknown>;
        return String(rec.text ?? rec.title ?? rec.summary ?? "").trim();
      }
      return "";
    })
    .filter(Boolean);
}

/** 走势图统一日期轴：取所有序列日期的并集并升序，保证缺数日仍是断点而不是错位。 */
export function unionDates(series: Array<{ dates: string[] }>): string[] {
  const set = new Set<string>();
  for (const item of series) for (const date of item.dates) set.add(date);
  return [...set].sort();
}

/** 把某序列按统一日期轴对齐成 点数组（缺日给 null）。 */
export function alignSeriesToAxis(dates: string[], seriesDates: string[], values: number[]): Array<number | null> {
  const byDate = new Map<string, number>();
  seriesDates.forEach((date, i) => {
    const value = values[i];
    if (typeof value === "number") byDate.set(date, value);
  });
  return dates.map((date) => (byDate.has(date) ? byDate.get(date)! : null));
}

/** 走势折线的归一化点（值为 %）：起点归一化按序列自身首个非空值。 */
export function normalizedPoints(dates: string[], seriesDates: string[], closes: number[]): Array<number | null> {
  const aligned = alignSeriesToAxis(dates, seriesDates, closes);
  const first = aligned.find((value): value is number => typeof value === "number");
  if (typeof first !== "number" || first <= 0) return aligned.map(() => null);
  return aligned.map((value) => (typeof value === "number" ? round2((value / first - 1) * 100) : null));
}

function innerBox(box: Box) {
  const left = box.padLeft ?? 0;
  const top = box.padTop ?? 0;
  const innerWidth = Math.max(box.width - left - (box.padRight ?? 0), 0);
  const innerHeight = Math.max(box.height - top - (box.padBottom ?? 0), 0);
  return { left, top, innerWidth, innerHeight };
}