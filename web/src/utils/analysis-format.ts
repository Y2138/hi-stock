import { PRIMARY_INDICES } from "./briefing";
import { namedText } from "./instrument-names";

export const PHASE_LABELS: Record<string, string> = {
  preopen: "盘前",
  intraday: "盘中",
  postclose: "盘后",
  recap: "复盘",
};

// 状态口径与 utils/task-status.ts 一致：queued（排队中）已随调度器重做移除，
// prechecking（前置检查中）是 Agent 任务在等待前置数据时的在途状态。
export const STATUS_LABELS: Record<string, string> = {
  planned: "待执行",
  prechecking: "前置检查中",
  acquiring: "取数与处理中",
  running: "分析中",
  committing: "发布中",
  success: "成功",
  partial: "部分完成",
  failed: "失败",
  missed: "未执行",
  cancelled: "已取消",
};

export interface AnalysisTimePoint {
  run_id: string;
  analysis_at: string;
  session_phase: string | null;
  status: string;
  formal: boolean;
  published: boolean;
  awaiting_data: boolean;
  job_code?: string;
  task_run_id?: string;
}

export interface AnalysisTimeline {
  date: string;
  items: AnalysisTimePoint[];
  default_run_id: string | null;
}

/**
 * 旧协议运行：服务端给每个冻结身份各给一个占位分支（状态 unknown、未完成、无候选），
 * 正文在旧工件的槽里。只按这个可证的特征识别，不按「有没有快照」猜；
 * 新协议分支的状态取自运行结果，不会是 unknown。旧链的 data_mode 可能是 snapshot 也可能是空。
 */
export function isLegacyBranchPlaceholders(
  run: { pipeline_protocol?: string | null; data_mode?: string | null } | null | undefined,
  branches: Array<{ status: string; completed: boolean }>,
): boolean {
  if (!run || run.data_mode === "tool_evidence" || !Array.isArray(branches) || branches.length === 0) return false;
  return branches.every((item) => item.status === "unknown" && !item.completed);
}

export const PART_LABELS: Record<string, string> = {
  breadth: "市场广度",
  breadth_history: "市场广度历史",
  history: "指数日线历史",
  indices: "核心指数行情",
  intraday: "盘中分时行情",
  intraday_digest: "盘中分时摘要",
  market_turnover: "全市场成交额",
  observation_facts: "盘面观察事实",
  sentiment: "市场情绪",
  sectors: "板块行情排行",
  members: "板块成分股",
  tool_quotes: "标的实时行情",
  tool_bars: "标的日线行情",
  tool_fundamentals: "标的基本面",
  news: "市场消息",
  messages: "市场消息",
  recaps: "历史复盘参考",
  macro: "宏观与关联市场",
  valuation: "估值指标",
  capital_flow: "资金流向",
};

export const DATA_SOURCE_LABELS: Record<string, string> = {
  stored_db: "本地行情库",
  computed: "实时计算",
  live: "实时行情接口",
  external: "外部行情接口",
  fuyao: "外部行情接口",
  cache: "共享短缓存",
};

const FREQ_LABELS: Record<string, string> = {
  day: "日线",
  "1d": "日线",
  "30m": "30分钟线",
  "5m": "5分钟线",
  "1m": "分钟线",
  tick: "分笔",
  quote: "实时行情",
};

const INDEX_NAME_MAP = new Map(PRIMARY_INDICES.map((item) => [item.code, item.name]));

export function partLabel(key: string): string {
  return PART_LABELS[key] ?? key;
}

export function dataSourceLabel(source: string): string {
  return DATA_SOURCE_LABELS[source] ?? source;
}

export interface ParsedGap {
  raw: string;
  code?: string;
  freq?: string;
  reason: string;
  summary: string;
}

export function parseGapItem(raw: string): ParsedGap {
  const trimmed = raw.trim();
  if (trimmed.startsWith("{") && trimmed.endsWith("}")) {
    try {
      const obj = JSON.parse(trimmed) as Record<string, unknown>;
      const code = typeof obj.code === "string" ? obj.code : undefined;
      const freqRaw = typeof obj.freq === "string" ? obj.freq : undefined;
      const freq = freqRaw ? (FREQ_LABELS[freqRaw] ?? freqRaw) : undefined;
      const reason = typeof obj.reason === "string"
        ? obj.reason.replace(/OHLC/g, "开高低收价格")
        : "数据异常或缺失";
      const target = code ? namedText(code) : "行情项";
      const prefix = freq ? `${target}（${freq}）` : target;
      return { raw, code, freq, reason, summary: `${prefix}：${reason}` };
    } catch {
      // ignore invalid json
    }
  }
  const clean = namedText(trimmed).replace(/\[object Object\]/g, "未记录代码");
  return { raw, reason: clean, summary: clean };
}

export function formatEvidenceRef(raw: string, boardNameOf?: (code: string) => string): string {
  const trimmed = raw.trim();
  if (!trimmed) return "";
  const parts = trimmed.split(":");
  const prefix = parts[0] ?? "";
  const target = parts[1] ?? "";
  const day = parts[2] ?? "";

  if (target === "[object Object]" || trimmed.includes("[object Object]")) {
    const kindName = prefix === "market_bar" ? "标的行情"
      : prefix === "sector" ? "板块行情"
        : "行情证据";
    return day ? `${kindName}（${day}，原始引用未附标的号）` : `${kindName}（原始引用未附标的号）`;
  }

  if (prefix === "market_bar" && target) {
    const label = INDEX_NAME_MAP.get(target) ?? namedText(target);
    return day ? `${label} 日线（${day}）` : `${label} 日线`;
  }
  if (prefix === "sector" && target) {
    const label = boardNameOf ? boardNameOf(target) : namedText(target);
    return day ? `${label} 板块（${day}）` : `${label} 板块`;
  }
  if (prefix === "breadth") {
    return target ? `市场广度（${target}）` : "市场广度";
  }
  if (prefix === "intraday" && target) {
    const label = INDEX_NAME_MAP.get(target) ?? namedText(target);
    return day ? `${label} 分时（${day}）` : `${label} 分时`;
  }
  return namedText(trimmed);
}

export function formatEvidenceList(refs: string[], boardNameOf?: (code: string) => string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const ref of refs) {
    const label = formatEvidenceRef(ref, boardNameOf);
    if (label && !seen.has(label)) {
      seen.add(label);
      out.push(label);
    }
  }
  return out;
}

export function friendlyBranchError(raw: string | null): { headline: string; technical: string } | null {
  if (!raw || !raw.trim()) return null;
  const text = raw.trim();
  if (/EMPTY_COMPLETION_BLOCKED|BRANCH_TECH_BLOCKED/i.test(text)) {
    return {
      headline: "该流派因工具熔断、上下文压缩或校验受阻被拦截，未按空名单完成（其余已完成流派不受影响，可点击「重跑本派」或「续未完成分支」单独补跑）。",
      technical: text,
    };
  }
  if (/max_steps|sector_complete|stage=complete/i.test(text)) {
    return {
      headline: "该流派在限定推理步数内未提交最终完成结论，本分支结果未生效（其余已完成流派不受影响，可点击「只重试失败分支」单独补跑）。",
      technical: text,
    };
  }
  if (/timeout|超时/i.test(text)) {
    return {
      headline: "该流派分析超时，未产出完整结论，可稍后单独重试失败分支。",
      technical: text,
    };
  }
  return {
    headline: namedText(text),
    technical: text,
  };
}

/** 北京时间当前日期、分钟数与是否工作日，用于按钮主次与时段提示（最终门禁仍以服务端为准）。 */
export function shanghaiClock(now = new Date()): { date: string; minutes: number; isWeekday: boolean } {
  const parts = new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    weekday: "short",
    hourCycle: "h23",
  }).formatToParts(now);
  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? "";
  const date = `${get("year")}-${get("month")}-${get("day")}`;
  const minutes = Number(get("hour")) * 60 + Number(get("minute"));
  const wd = get("weekday");
  const isWeekday = !["Sat", "Sun"].includes(wd);
  return { date, minutes, isWeekday };
}

export function sessionOfClock({ minutes, isWeekday }: ReturnType<typeof shanghaiClock>) {
  if (!isWeekday) return '休市';
  if (minutes < 570) return '盘前';
  if (minutes >= 900) return '已收盘';
  if (minutes >= 690 && minutes < 780) return '午休';
  return '交易中';
}

/** 北京时间同一交易日内的有效行情年龄，午休期间停表，不能把昨收标成刚更新。 */
export function intradayAge(asOf: string | null | undefined, now: Date) {
  const at = Date.parse(asOf ?? "");
  if (!Number.isFinite(at) || at > now.getTime()) return { text: "行情时效待核实", warn: true };
  const clock = shanghaiClock(now);
  if (shanghaiClock(new Date(at)).date !== clock.date || clock.minutes >= 15 * 60) {
    return { text: "历史行情 · 原判断仅供参考", warn: true };
  }
  const morningEnd = Date.parse(`${clock.date}T11:30:00+08:00`);
  const afternoonStart = Date.parse(`${clock.date}T13:00:00+08:00`);
  const lunch = Math.max(0, Math.min(now.getTime(), afternoonStart) - Math.max(at, morningEnd));
  const age = Math.floor((now.getTime() - at - lunch) / 60_000);
  const note = age >= 20 ? " · 原判断仅供参考" : age >= 10 ? " · 入场条件待核价" : age >= 3 ? " · 行情可能已变化" : "";
  return { text: `已过 ${age} 个交易分钟${note}`, warn: age >= 3 };
}

export interface EvidenceHighlight {
  summary: string;
  fields: Array<{ label: string; value: string }>;
  rawPreview: string;
}

const FIELD_LABELS: Record<string, string> = {
  code: "代码",
  instrument_code: "代码",
  name: "名称",
  close: "收盘价",
  price: "最新价",
  open: "开盘价",
  high: "最高价",
  low: "最低价",
  prev_close: "昨收",
  return_pct: "涨跌幅",
  change_pct: "涨跌幅",
  pct_chg: "涨跌幅",
  amount: "成交额",
  volume: "成交量",
  turnover_rate: "换手率",
  pe_ttm: "市盈率(TTM)",
  pb: "市净率(PB)",
  trade_date: "交易日",
  as_of: "时点",
};

function formatFieldVal(key: string, val: unknown): string {
  if (val === null || val === undefined || val === "") return "—";
  if (typeof val === "number") {
    if (key === "amount" && Math.abs(val) >= 1e8) return `${(val / 1e8).toFixed(2)} 亿元`;
    if (key.includes("pct") || key === "turnover_rate") return `${val > 0 ? "+" : ""}${val.toFixed(2)}%`;
    return Number.isInteger(val) ? String(val) : val.toFixed(2);
  }
  return String(val);
}

function pickReadableFields(row: Record<string, unknown>): Array<{ label: string; value: string }> {
  const keys = Object.keys(FIELD_LABELS);
  const out: Array<{ label: string; value: string }> = [];
  for (const key of keys) {
    if (key in row && row[key] !== null && row[key] !== undefined && row[key] !== "") {
      out.push({ label: FIELD_LABELS[key]!, value: formatFieldVal(key, row[key]) });
    }
  }
  return out;
}

export function extractCandidateEvidence(
  partKey: string,
  payload: unknown,
  candidateCode: string,
  boardCode: string | null,
): EvidenceHighlight {
  const rawPreview = JSON.stringify(payload, null, 2)?.slice(0, 1200) ?? "";
  if (!payload || typeof payload !== "object") {
    return { summary: "当次快照无该分段内容", fields: [], rawPreview };
  }

  if (partKey === "members") {
    const obj = payload as Record<string, unknown>;
    const list = Array.isArray(obj.members)
      ? obj.members
      : (boardCode && Array.isArray(obj[boardCode]) ? obj[boardCode] as unknown[] : []);
    const matched = list.find(
      (item): item is Record<string, unknown> =>
        Boolean(item && typeof item === "object")
        && ((item as Record<string, unknown>).code === candidateCode
          || (item as Record<string, unknown>).instrument_code === candidateCode),
    );
    if (matched) {
      return {
        summary: `所属板块共冻结 ${list.length} 只成分股，已定位到本标的记录`,
        fields: pickReadableFields(matched),
        rawPreview: JSON.stringify(matched, null, 2),
      };
    }
    return {
      summary: list.length
        ? `所属板块共冻结 ${list.length} 只成分股（列表未直接包含 ${candidateCode}）`
        : "本次未记录该板块成分明细",
      fields: [],
      rawPreview,
    };
  }

  if (Array.isArray(payload)) {
    const matched = payload.filter(
      (item): item is Record<string, unknown> =>
        Boolean(item && typeof item === "object")
        && JSON.stringify(item).includes(candidateCode),
    );
    if (matched.length > 0) {
      const latest = matched[matched.length - 1]!;
      return {
        summary: `匹配到 ${matched.length} 条与本标的相关的冻结记录`,
        fields: pickReadableFields(latest),
        rawPreview: JSON.stringify(matched.slice(-3), null, 2).slice(0, 1200),
      };
    }
    return { summary: `该分段共 ${payload.length} 条记录，无本标的直接命中项`, fields: [], rawPreview };
  }

  const obj = payload as Record<string, unknown>;
  const direct = obj[candidateCode];
  if (direct && typeof direct === "object") {
    const row = Array.isArray(direct) ? direct[direct.length - 1] : direct;
    return {
      summary: "已命中本标的冻结记录",
      fields: row && typeof row === "object" ? pickReadableFields(row as Record<string, unknown>) : [],
      rawPreview: JSON.stringify(direct, null, 2).slice(0, 1200),
    };
  }
  const fields = pickReadableFields(obj);
  return {
    summary: fields.length ? "已读取分段摘要" : "分段不含本标的专属记录（见原始数据）",
    fields,
    rawPreview,
  };
}
