// 05 · 大盘真实执行器接线：把冻结的主 Agent 版本、事实快照和消息交给模型，产出结构化判断。
// 只在显式配置 WORKBENCH_MARKET_EXECUTOR=llm 时装配；验证阶段不触发付费调用。
import type pg from "pg";
import { PUBLIC_TASK_INSTRUCTION, loadBranchWorkflow, loadFrozenWorkflow, taskDataInstruction } from "./task-prompt.js";
import { ApiError } from "../../http/router.js";
import { resolveActiveChatModel } from "../../agent/ai/runtime.js";
import { runToolLoop, requestOutputBudget, marketHistoryTool, marketSectorRowsTool } from "./agent-tool-loop.js";
import { MARKET_INDEX_CODES, marketSubmissionCoverage } from "./submission-service.js";
import { runWebAwareJsonTask } from "./llm-agent-executor.js";
import { historicalLevels, referenceLadder } from "./price-levels.js";
import { sectorHighlights } from "./market-structure-levels.js";
import { buildWebEvidence } from "./web-evidence.js";
import { EXPECTATION_SCHEMA, RULES_VERSION } from "./market-expectation-service.js";
import type {
  IndexFact, IntradaySegment, MarketAgentExecutor, MarketAgentOutput, MarketAgentRun, MessageEvidence,
} from "./market-expectation-service.js";

/**
 * 复盘整轮兜底：长推理 + 联网查证一次常常 8 分钟以上，120 秒会把正常执行判成超时。
 * 单次调用不再单独截断，只在这里按整轮 1 小时收口。
 */
export const DEFAULT_MARKET_TIMEOUT_MS = 60 * 60_000;

/**
 * 任务说明按《Agent 任务提示词与完成口径》装配：公共说明 + 阶段说明 + 工具契约。
 * 工具模式（运行器驱动）只认 submit_market_conclusion 回执；兼容输出模式才要求 JSON。
 */
const KIND_INSTRUCTION: Record<MarketAgentRun["kind"], string> = {
  intraday: [
    "任务：盘中实时分析，分两段交付，都在本次同一个上下文里完成。",
    "第一段「截至当时的盘面解读」：用 submit_market_commentary 交一份，说明截至本次冻结时点发生了什么、怎么解释、什么证据会改判。",
    "只用到手的实时快照、当日 30m、广度与涨跌停事实；没有拿到的数据集要写进 gaps，不要用昨收或推测冒充实时。",
    "第二段「当日剩余时段推演（截至 15:00）」：再用 submit_market_conclusion 逐指数交上证指数、沪深300、创业板指和科创50，各写当前状态、剩余时段三种情景（合计 100%）、盘中观察位与失效条件。",
    "第二段沿用第一段已经写下的判断和证据；盘中结论不是正式基线，不写面向下一交易日的内容。",
  ].join("\n"),
  postclose: [
    "任务：盘后，分两段交付，都在本次同一个上下文里完成。",
    "第一段「今日盘面解读」：先用 submit_market_commentary 交一份，回答今天发生了什么、怎么解释、什么证据会改判。",
    "自己挑当天最值得解释的现象——量价背离、趋势延续、缩量回调、日内反转、风格轮动都可以；不要逐根复述 K 线，也不要每个指数重复一遍市场总论。",
    "每条发现要能落到具体时段和可回查数据（哪一段成交额变化、哪个板块强弱、涨跌家数分布），并给出反证或可替代解释；最后写什么变化会让这个判断失效。材料不足就写进 gaps，不要用推测填满。",
    "第二段「下一交易日预期」：再用 submit_market_conclusion 逐指数交。上证指数、沪深300、创业板指和科创50 各一份，每份先写一句当天走势和最关键的分化，再给基准、偏强、偏弱三种情景，各指数三种情景合计 100%。",
    "每个情景说明预期路径、变化条件、失效条件和 B 点。B 点回答什么条件出现时值得考虑买入，状态填「有条件」「暂无」或「待核」；有条件的写可验证的触发及依据，暂无的写原因，待核的写缺什么。",
    "第二段要接着用第一段已经写下的判断和证据，不要另起一套说法；两段可以放在同一条回复里按顺序调用工具。",
    "缺少分时或广度时，按能证实的范围说明，不编造分钟级拐点。",
  ].join("\n"),
  preopen: [
    "任务：盘前调整，面向目标交易日。",
    "使用面向目标交易日的正式盘后版本及截止前已核消息，分别分析四个指数；每个指数三种情景各自合计 100%，并给出 B 点。",
    "明确说明维持还是调整、依据和变化；只能引用输入给出的消息与版本引用，没有可核消息就明确维持并说明。",
  ].join("\n"),
  recap: [
    "任务：盘后复盘。按当日五指数事实分别对照可用的正式版本，说明阶段走势、新证据和缺项。",
    "只有具备正式盘后基线、可复用且可验证的观察才提出记忆候选，说明适用条件和反证。",
  ].join("\n"),
};

/** 行情日期以事实引用为准，不能拿 run.date 顶替（盘前 run.date 是适用日）。 */
export function barDateOfFact(fact: IndexFact, fallback: string): string {
  const matched = /^market_bar:[^:]+:(\d{4}-\d{2}-\d{2})$/u.exec(fact.ref ?? "");
  return matched?.[1] ?? fallback;
}

/**
 * withInstructions=false 时只输出运行时数据：任务工作流已由冻结版本提供，
 * 不再叠加代码里的公共段/阶段段，避免同一次请求出现两套互相冲突的交付要求。
 */
export function buildMarketPrompt(run: MarketAgentRun, withInstructions = true): string {
  const { facts, intraday, messages } = run;
  // 日期口径必须分开写：date 是本次 K 线所属日（盘后=分析日、盘前=目标交易日），
  // for_date 才是这份预期适用的开市日。两者混用会让"回踩不破前收"锚到分析日的开盘价。
  const asOfText = (() => {
    const raw = run.facts_pack_cutoff ?? null;
    if (!raw) return "未记录（缺项）";
    const at = new Date(raw);
    if (!Number.isFinite(at.getTime())) return raw;
    // 统一写成 YYYY-MM-DD HH:MM，和提示词其它日期口径一致
    return new Intl.DateTimeFormat("sv-SE", {
      timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
      hour: "2-digit", minute: "2-digit", hourCycle: "h23",
    }).format(at);
  })();
  const applyDate = run.kind === "recap"
    ? run.date
    : run.kind === "intraday"
      ? `${run.date}（当日盘中，行情截至 ${asOfText}；不是收盘数据）`
      : (run.for_date ?? "下一开市日");
  // 复盘行头不能写"预期适用日=复盘日"，那正是要用错的读法
  const headerDateLabel = run.kind === "recap" ? "复盘日" : "预期适用日";
  // 快照里的 K 线就是"预期适用日的前一开市日"（盘前=上一开市日、盘后=分析日），
  // 所以适用日前收一律取该根 K 线的 close；prev_close 是再前一交易日，只用于当天涨跌。
  const baselineOf = (fact: IndexFact): number | null => fact.close;
  // 缺 ref 时只能退到"基准日"（事实日）；盘前 run.date 是适用日，拿它兜底会把今天标成行情日。
  // 连基准日都没有就返回空，由调用方写成明确缺项，不猜。
  const barDateOf = (fact: IndexFact): string => barDateOfFact(fact, run.plan_date ?? "");
  const baselineSourceOf = (fact: IndexFact): string => (barDateOf(fact) ? `${barDateOf(fact)} 收盘` : "行情日期未记录（缺项）");
  return [
    taskDataInstruction(run.kind === "recap" ? "market_postclose_review" : run.kind === "preopen" ? "market_preopen_adjust" : "market_postclose_expectation"),
    ...(withInstructions ? (run.kind === "recap"
      ? [KIND_INSTRUCTION.recap]
      : [PUBLIC_TASK_INSTRUCTION, KIND_INSTRUCTION[run.kind]]) : []),
    // 运行器路径才谈工具提交；复盘等非运行路径只认 JSON，两种要求不能同时出现。
    ...(run.run === undefined
      ? []
      : run.kind === "preopen" ? [
        "仅通过 submit_market_conclusion 逐指数提交四个重点指数的盘前结论，每份包含维持或调整、调整理由、三种概率合计 100% 的情景和 B 点。盘前不提交盘面解读。",
      ] : [
        "结论只能通过工具提交。盘后先调 submit_market_commentary 交「今日盘面解读」（一次一份），再调 submit_market_conclusion 交四个指数（000001.SH 上证、000300.SH 沪深300、399006.SZ 创业板指、000688.SH 科创50）各一份；",
        "顺序由服务校验：盘后运行没有先交盘面解读就交预期，会被拒收并提示先补。每次三情景概率合计 100 且每种情景都要写 B 点（有条件/暂无/待核）。没有回执就等于没有结论，不要用结束语代替。",
        run.kind === "postclose"
          ? '盘面解读提交示例：{"summary":"两日急涨后的第一次分化，缩量与尾段局部放量同时存在",'
            + '"findings":[{"title":"早盘修复没有量能跟随","detail":"上证 10:00 到 11:00 收盘从 3653.40 抬到 3663.76，但两段成交额由 1164 亿降到 709 亿",'
            + '"evidence_refs":["market_bar:000001.SH:2026-12-01"],"counter":"若午后放量收复则属健康换手"}],'
            + '"invalidation":"次日成长端反抽仍缩量、再下探时成交放大","gaps":["缺市场广度：无法判断分化是否普遍"]}'
          : "",
      ]),
    "facts_refs 只能填事实里给出的 ref（形如 market_bar:CODE:DATE）；消息与复盘引用用输入给出的 ref，不得自造。",
    `规则版本：${RULES_VERSION}；行情日期（本次 K 线所属日）：${facts.length > 0 ? (barDateOf(facts[0]!) || "未记录（缺项）") : "法定事实缺失"}；${headerDateLabel}：${applyDate}；基准日：${run.plan_date}；本次输入冻结时点：${asOfText}（取本次冻结快照的 as_of，不是执行时钟）。`,
    // 用户明确要求：预期以「适用日」为主视角，所有点位相对适用日前收，历史结构位必须标日期与用途。
    // 复盘不是预测：当天已经收市，不能再说"当日还没有行情"，也不能把复盘日标成适用日。
    ...(run.kind === "recap"
      ? [
        "交易日视角（复盘，按已经发生的事实写）：",
        `  复盘日＝${facts.length > 0 ? barDateOf(facts[0]!) || "行情日期未记录（缺项）" : "（本次没有事实）"}（当天已收盘，日线就是事实）；`
          + "当天涨跌按当天的 prev_close 衡量，不要换成适用日的前收。",
        "不要把复盘日当成适用日。",
        (run.previous_versions ?? []).some((version) => version.kind === "postclose")
          ? "只使用输入给出的正式预期版本比较实际路径。"
          : "缺正式盘后预期。只描述已核实的当日走势，并说明哪些对照缺失。memory_candidates 给空数组。",
        "  引用更早的盘中价位时写明是哪一天、什么用途；日期或前收缺失就直接标缺，不拿任务日或上一根可见 K 线顶替。",
      ]
      : run.kind === "intraday"
      ? [
        "交易日视角（盘中，全文按已发生的事实写，不得混用）：",
        `  昨日＝上一开市日 ${facts.length > 0 ? barDateOf(facts[0]!) || "行情日期未记录（缺项）" : "（本次没有事实）"}（收盘已确认，前收取它的 close）；`
          + `当日＝今天 ${run.date}，行情截至 ${asOfText}。`,
        "  本轮拿到的 close 是「截至该冻结时点的最新价」，不是当日收盘价：不得写成收盘、不得据此判断全天涨跌，也不得写面向下一交易日的内容。盘中不写收盘数据。",
        "  开盘价只能引用事实里给出的当日实际开盘（open）；没有就写缺项，不拿昨收或昨开顶替。",
        "  推演范围只到今日 15:00 之前的剩余时段；盘中观察位与失效条件相对昨收和今日已发生的走势写。",
        "  价格口径以昨收为基准解释高低开与回踩幅度；昨日开盘/最高/最低是历史结构位，引用时写明日期与用途。",
      ]
      : [
        "交易日视角（全文按这个口径写，不得混用）：",
        `  昨日＝事实日 ${facts.length > 0 ? barDateOf(facts[0]!) || "行情日期未记录（缺项）" : "（本次没有事实）"}（这一天的日线已经收全，是唯一数字来源）；`
          + `当日＝本次预期适用的交易日 ${run.for_date ?? "下一开市日"}（还没有行情，预期就是对它做的）。`,
        "  「平开／小幅高开／低开／回踩」这些说法全部相对「适用日前收」＝昨日收盘价。"
          + "昨日的开盘价、最高、最低是历史结构位，不是当日的开盘价；引用时必须写明「昨日（YYYY-MM-DD）开盘价」并说明用途。",
        "  不要预设适用日实际开盘价；开盘后按实际开盘再调整。",
        "结构化价位（levels）：每个情景可选带 open／pullback／invalidation 三段，只填你真有把握的，没有就不给（页面会回落到正文，不扣分）。"
          + "价位只填数字，相对前收的幅度由系统计算，不要自己写 pct。示例："
          + '{"open":{"label":"平开或小幅高开","direction":"平开","price":3676},'
          + '"pullback":{"label":"回踩观察","low":3656,"high":3674},'
          + '"invalidation":{"label":"失效","price":3592.51,"source":"bar_low","source_date":"2026-11-30"}}'
          + "；open 用 direction 写明平开/高开/低开，且只能相对前收说，不能引用 bar_*。"
          + "引用昨日结构位要写 source=bar_* + source_date + 用途，且数值必须是那天的真实值。"
          + "采用上一日开盘价作为条件化的历史结构位时，必须解释来源和它相对前收的幅度；"
          + "禁止把它当作平开/小高开本身的参考价——平开、高开、低开都只看前收。"
          + "失效位要有依据：结构位（前高/前低/放量中枢）、分时破位或明确的事件条件，不能一律用 -1% 或某条均线当通用失效位。"
          + "系统会算出每个价位相对前收的幅度和回吐昨日涨幅的比例供你核对量级；比例高说明这段路径回吐得多，"
          + "要不要写成深回撤、要不要归入偏弱情景，由你按该指数实际走势判断，不是系统替你判深浅。",
      ]),
    run.missing_indexes && run.missing_indexes.length > 0
      ? `本次只需补交缺的指数：${run.missing_indexes.join("、")}；已收到回执的指数不要重复提交。`
      : "",
    run.messages_degraded ? "消息资料读取失败，影响事件归因。"
      : run.message_status === "none"
      ? "消息：当前窗口内没有可核消息。"
      : run.message_status === "unverified_only"
        ? `消息：截止时点前有 ${run.unverified_messages} 条消息未完成核验。`
        : run.unverified_messages > 0
          ? `消息：另有 ${run.unverified_messages} 条未核消息，未参与判断。`
          : "",
    "",
    // 续跑：已交的盘面解读原样回带，第二段接着用，不需要重写
    run.existing_commentary
      ? [
        "本次已提交的「今日盘面解读」（已落库，不要重写；第二段预期直接沿用这些判断和证据）：",
        JSON.stringify(run.existing_commentary),
      ].join("\n")
      : "",
    "五指数事实（唯一数字来源）：",
    JSON.stringify(facts.map((fact: IndexFact) => ({
      // ref 是提交时 facts_refs 唯一可引用的证据标识，必须随事实一起给出
      code: fact.code, name: fact.name,
      bar_date: barDateOf(fact) || null,
      ...(barDateOf(fact) ? {} : { bar_date_missing: "本次没有可用于该指数的行情日期（缺项），不要拿任务日或别的 K 线顶替" }),
      open: fact.open, high: fact.high, low: fact.low,
      close: fact.close, prev_close: fact.prev_close, return_pct: fact.return_pct, ref: fact.ref,
      // 适用日开盘前的参考价与来源：预期点位只能锚这个数
      for_date_baseline: baselineOf(fact), for_date_baseline_source: baselineSourceOf(fact),
      // 直接给相对前收的价位阶梯，省掉模型自己做除法，也避免把昨日开盘当近似价位
      for_date_reference_prices: referenceLadder(baselineOf(fact)),
      // 昨日结构位：历史参照，引用必须在 levels 里带 source_date
      bar_structure: historicalLevels(fact, barDateOf(fact), baselineOf(fact)),
    }))),
    "近一周同口径日线（含成交额与 MA5/10/20/60；判断量价配合与趋势位置用它）：",
    JSON.stringify((run.history ?? []).map((bars) => bars.map((bar) => ({
      code: bar.code, name: bar.name,
      date: bar.date, open: bar.open, high: bar.high, low: bar.low, close: bar.close,
      prev_close: bar.prev_close, return_pct: bar.return_pct,
      turnover: bar.turnover, volume: bar.volume,
      ma: { ma5: bar.ma5, ma10: bar.ma10, ma20: bar.ma20, ma60: bar.ma60 },
      ref: bar.ref,
    })))),
    // P0：服务端算好的分时摘要、市场总额与五日广度、结构位，模型只做解释
    "当日分时摘要（OHLC+量额、当日高低所在时段、早午盘成交额、30m 指标与金叉死叉）：",
    JSON.stringify(run.intraday_digest ?? []),
    "全市场不重复口径总成交额（只加股票，指数/板块/基金不计）与近五开市日广度序列：",
    JSON.stringify({
      turnover: run.market_turnover ?? null,
      days: run.breadth_history ?? [],
    }),
    "确定性结构位（前高/前低/放量中枢/盘中观察位/日线 MA；只作结构参照，不能当无条件失效位）：",
    JSON.stringify(run.structure_levels ?? []),
    // 观察指数：补风格盲区，明确不进正式回执
    // P2：近三日情绪与逐标的晋级率（分母写清，缺前日样本标缺）
    "近三日情绪（涨停/跌停/炸板、连板梯队、最高板与逐标的晋级率；缺项已标出，不要当 0）：",
    JSON.stringify(run.sentiment ?? "本次没有情绪数据（缺项）"),
    "观察指数（风格参照，只用于解释分化；不要为它们提交预期回执）：",
    JSON.stringify((run.observation_facts ?? []).map((fact) => ({
      code: fact.code, name: fact.name, close: fact.close, prev_close: fact.prev_close,
      return_pct: fact.return_pct, ref: fact.ref,
    }))),
    "市场广度（分母已写明；覆盖不足时结论要收窄）：",
    JSON.stringify(run.breadth ?? "本次没有广度数据（缺项）"),
    "当日市场结构（涨停/跌停/炸板/连板；null 是没采到，0 是采到且确无）：",
    JSON.stringify(run.structure ?? "本次没有结构数据（缺项）"),
    // 板块降噪：全量已冻结可回查，首轮只给代表与缩略排名，避免几百行挤掉核心价量
    "板块轮动代表（全量已冻结在本次事实包里，需要具体板块再按代码回查）：",
    JSON.stringify(run.sectors && run.sectors.length > 0 ? sectorHighlights(run.sectors) : "本次没有板块数据（缺项）"),
    "当日分时（30m 为主口径；出现 60m 即为降级，结论要说清粒度）：",
    intraday.length > 0
      ? JSON.stringify(intraday.map((segment: IntradaySegment) => ({
        code: segment.code, freq: segment.freq,
        points: segment.points.map((point) => ({
          time: point.time, open: point.open, high: point.high, low: point.low, close: point.close,
          volume: point.volume, turnover: point.turnover, ref: point.ref,
        })),
      })))
      : run.kind === "intraday" ? "本次没有已完成的当日 30m 区间：按取数时点的实时快照分析"
        : "本次缺对应行情日的分时数据：仅根据可核日线判断，把实际影响写进 gaps",
    "本次适用的全局记忆（已核、未过期；只能在此基础上补充，不得改写记忆原文）：",
    (run.memories ?? []).length === 0
      ? "本次没有适用记忆（不要编造记忆内容）。"
      : JSON.stringify((run.memories ?? []).map((memory) => ({
        id: memory.id, version: memory.memory_version, title: memory.title,
        scope: memory.scope, content: memory.content, verified_at: memory.last_verified_at,
      }))),
    "近月已核复盘正文：",
    JSON.stringify(run.recap.texts),
    "截止前可核消息（只能引用这些 ref）：",
    JSON.stringify(messages.map((message: MessageEvidence) => ({ ...message }))),
    // 复盘对照两版：盘后（面向目标日）+ 盘前（目标日调整）；盘前缺失要明说。
    (run.previous_versions ?? []).length > 0
      ? [
        "对照版本（逐版对照，不合并）：",
        ...(run.previous_versions ?? []).map((item) => `${item.kind === "preopen" ? "盘前调整" : "盘后预期"} ${item.version_id.slice(0, 8)}（${item.target_date}，${item.formal ? "正式" : "非正式"}）：${JSON.stringify(item.indices?.length ? item.indices : item.scenarios)}`),
        ...(run.previous_versions ?? []).some((item) => item.kind === "preopen")
          ? []
          : ["本次没有盘前调整版本，盘前阶段不得假装有对照。"],
      ].join("\n")
      : run.previous
        ? [
          `对照版本 ${run.previous.version_id} 的三档：${JSON.stringify(run.previous.scenarios)}`,
          ...((run.previous.indices ?? []).length > 0
            ? [
              "对照版本的逐指数点位（盘前维持概率时要按这些点位纠正，不沿用错标的点位）：",
              JSON.stringify(run.previous.indices),
            ]
            : ["对照版本没有逐指数点位：不要假装有逐指数对照，只能说明整体情景。"]),
        ].join("\n")
        : "对照版本：无。",
    "",
    // 运行器路径只接受工具提交：把"只输出 JSON"限定在非运行路径上，避免模型把结论写进正文
    run.run === undefined ? "只输出一个 JSON 对象，字段：generator 固定为 \"model\"，rationale 必填；" : "",
    run.kind === "recap"
      ? "复盘给 deviations（字符串数组，有对照时说明偏差，缺对照时写实盘路径）与 memory_candidates（可为空）。"
      : "盘后给 scenarios，盘前给 decision、adjust_reason 与 scenarios。",
    "gaps 是字符串数组，每项一句；不要写成对象，不要嵌套。",
    run.run === undefined ? "不要输出 JSON 以外的解释。" : "本次必须通过 submit_market_conclusion 工具提交四个指数；正文里不要写结论 JSON。",
    `产物 schema：${EXPECTATION_SCHEMA}`,
  ].filter((line) => line !== "").join("\n");
}

function extractJson(text: string): unknown {
  const fenced = /```(?:json)?\s*([\s\S]*?)```/u.exec(text);
  const body = (fenced?.[1] ?? text).trim();
  const start = body.indexOf("{");
  const end = body.lastIndexOf("}");
  if (start < 0 || end <= start) throw new ApiError(502, "AGENT_OUTPUT_INVALID", "模型输出不含 JSON 对象");
  try {
    return JSON.parse(body.slice(start, end + 1));
  } catch (error) {
    throw new ApiError(502, "AGENT_OUTPUT_INVALID", `模型输出 JSON 解析失败：${(error as Error).message}`);
  }
}

/** 归一化模型输出；结构性问题在这里显式失败，不靠调用方兜底。 */
export function parseMarketAgentOutput(text: string): MarketAgentOutput {
  const raw = extractJson(text) as Record<string, unknown>;
  // 模型偶尔把偏差/缺口写成对象：取一句式文本字段，再退回键值拼接，绝不落成 [object Object]
  const asText = (item: unknown): string => {
    if (typeof item === "string") return item.trim();
    if (item === null || item === undefined) return "";
    if (typeof item === "number" || typeof item === "boolean") return String(item);
    if (Array.isArray(item)) return item.map(asText).filter(Boolean).join("；");
    const row = item as Record<string, unknown>;
    for (const key of ["text", "note", "summary", "content", "reason", "detail", "description"]) {
      const value = row[key];
      if (typeof value === "string" && value.trim()) return value.trim();
    }
    return Object.entries(row)
      .filter(([, value]) => value !== null && value !== undefined && typeof value !== "object")
      .map(([key, value]) => `${key}：${String(value)}`)
      .join("；");
  };
  const asStrings = (input: unknown): string[] | undefined => Array.isArray(input)
    ? input.map(asText).filter((item) => item.length > 0)
    : undefined;
  const scenarios = Array.isArray(raw.scenarios)
    ? raw.scenarios.map((item) => {
      const row = item as Record<string, unknown>;
      return {
        key: String(row.key ?? ""),
        label: String(row.label ?? ""),
        probability: Number(row.probability),
        path_hint: String(row.path_hint ?? ""),
        invalidation: String(row.invalidation ?? ""),
      };
    })
    : undefined;
  const decision = raw.decision === "adjust" || raw.decision === "maintain" ? raw.decision : undefined;
  return {
    generator: "model",
    scenarios: scenarios as MarketAgentOutput["scenarios"],
    decision,
    adjust_reason: typeof raw.adjust_reason === "string" ? raw.adjust_reason : undefined,
    deviations: asStrings(raw.deviations),
    gaps: asStrings(raw.gaps),
    memory_candidates: Array.isArray(raw.memory_candidates)
      ? raw.memory_candidates.map((item) => {
        const row = item as Record<string, unknown>;
        const texts = (input: unknown): string[] | undefined => Array.isArray(input) ? input.map(String) : undefined;
        return {
          title: String(row.title ?? ""),
          scope: String(row.scope ?? ""),
          summary: typeof row.summary === "string" ? row.summary : undefined,
          content: typeof row.content === "string" ? row.content : undefined,
          invalidation: typeof row.invalidation === "string" ? row.invalidation : undefined,
          tags: texts(row.tags),
          invalidates: (() => {
            const claim = row.invalidates as Record<string, unknown> | undefined;
            if (!claim || typeof claim !== "object") return undefined;
            const memoryId = typeof claim.memory_id === "string" ? claim.memory_id : "";
            const counterRef = typeof claim.counterexample_ref === "string" ? claim.counterexample_ref : "";
            if (!memoryId || !counterRef) return undefined;
            return {
              memory_id: memoryId,
              counterexample_ref: counterRef,
              conflict: typeof claim.conflict === "string" ? claim.conflict : undefined,
              note: typeof claim.note === "string" ? claim.note : undefined,
            };
          })(),
        };
      }).filter((item) => item.title.length > 0)
      : [],
    rationale: typeof raw.rationale === "string" ? raw.rationale : "",
  };
}

/**
 * 盘前维持/调整：各指数回执必须一致；缺字段在提交服务就被拒，这里只防"四份说法不同"。
 */
export function preopenDecisionOf(
  submissions: ReadonlyArray<{ decision?: string | null; adjust_reason?: string | null }>,
): { decision: "maintain" | "adjust"; adjustReason?: string } {
  const decisions = new Set(submissions.map((item) => item.decision ?? null).filter((item) => item !== null));
  if (decisions.size !== 1) {
    throw new ApiError(502, "PREOPEN_DECISION_CONFLICT",
      `盘前各指数提交的维持/调整不一致：${[...decisions].join("、") || "缺失"}`);
  }
  const decision = [...decisions][0] as "maintain" | "adjust";
  const adjustReason = submissions.map((item) => item.adjust_reason ?? "").find((text) => text.trim().length > 0) ?? undefined;
  return { decision, ...(adjustReason ? { adjustReason } : {}) };
}

/** 真实模型执行器：冻结的模型配置决定上限，密钥只在调用时从设置表读取，不落产物。 */
export function createLlmMarketExecutor(pool: pg.Pool, options: { timeoutMs?: number } = {}): MarketAgentExecutor {
  const run = async (input: MarketAgentRun): Promise<MarketAgentOutput> => {
    if (input.run) {
      // 运行器驱动：结论只走提交工具，四个指数分别提交；完成与否由提交回执判定。
      // 任务工作流正文按本次运行冻结的版本读取；旧运行没有冻结就用现有装配
      const branchWorkflow = await loadBranchWorkflow(pool, { runId: input.run.run_id, branchId: input.run.branch_id });
      const workflow = branchWorkflow
        ?? await loadFrozenWorkflow(pool, input.run.run_id);
      const marketRuntime = await resolveActiveChatModel(pool, input.agent.model_id);
      // 首请求前只记录"缺哪一段/哪些指数"，不写正文：超时后才能按阶段回查，而不是靠猜。
      const receipts = input.received_receipts ?? [];
      const receivedStages = new Set(receipts.map((receipt) => receipt.stage));
      const receivedIndexCodes = new Set(receipts.map((receipt) => receipt.index_code).filter(Boolean));
      const missingReceipts: string[] = [];
      if (input.kind === "postclose" || input.kind === "intraday") {
        if (!receivedStages.has("market_commentary")) missingReceipts.push("market_commentary");
      }
      if (input.run && (input.kind === "postclose" || input.kind === "intraday" || input.kind === "preopen")) {
        for (const code of MARKET_INDEX_CODES) {
          if (!receivedIndexCodes.has(code)) missingReceipts.push(`market_conclusion:${code}`);
        }
      }
      const loop = await runToolLoop({
        diagnostics: {
          market_kind: input.kind,
          missing_receipts: missingReceipts,
          received_receipts: receipts.length,
          frozen_facts: input.facts.length,
          messages: input.messages.length,
          facts_pack: input.facts_pack_cutoff ?? null,
        },
        pool,
        run: { run_id: input.run.run_id, branch_id: input.run.branch_id, stage: "market", tools: input.agent.tools },
        runtime: marketRuntime,
        systemPrompt: input.agent.prompt_content,
        // 有冻结工作流：可信正文 + 只含运行时事实的输入，代码里的旧指令不再叠加
        userPrompt: workflow
          ? [workflow.content, buildMarketPrompt(input, false)].join("\n\n")
          : buildMarketPrompt(input),
        modelSnapshot: input.agent.model_snapshot,
        maxSteps: 10,
        timeoutMs: options.timeoutMs,
        // 输出额度不在这里另设上限：按本次运行冻结的模型配置和真实上下文余量走
        // （requestOutputBudget），供应商上限与上下文是唯一边界。
        // 提交时按冻结事实核对点位口径：把昨日开盘当适用日开盘/浅回踩会被拒收，带回给模型改
        marketScope: {
          facts: input.facts,
          index_series: input.index_series,
          allowWeb: input.date === new Date(input.now).toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" }),
          sectors: input.sectors,
          bar_date: input.facts.length > 0 ? barDateOfFact(input.facts[0]!, input.date) : null,
          for_date: input.for_date ?? null,
          // 真实截止来自本次冻结事实包，历史回放不读更晚的数据
          cutoff_at: input.facts_pack_cutoff ?? null,
        },
        // 盘后双段：盘面解读 + 四个指数回执齐了才算完成；盘前没有盘面段
        // 盘中同样先盘面后指数：不能因为没有盘前/复盘语义就绕过盘面回执
        expect: input.kind === "postclose" || input.kind === "intraday"
          ? { kind: "market_postclose" }
          : { kind: "market_indices" },
        // 续跑：把已接受的盘面与指数回执带进循环，不重做已交的部分
        initialReceipts: input.received_receipts ?? [],
      });
      // 盘后双段：盘面一份 + 四指数各一份，缺一段都算没完成。
      // 只报“一份都没有”会把 1/5 当成完成，进而让 commit 用空情景报出误导性的格式错误。
      const stages = new Set(loop.submissions.map((item) => item.stage));
      // 逐指数齐不齐以提交账本为准：回执本身不带正文，不能靠条数猜
      const coverage = input.run && input.kind === "postclose"
        ? await marketSubmissionCoverage(pool, input.run.run_id)
        : null;
      const missing: string[] = [];
      if (loop.submissions.length === 0) missing.push("任何提交");
      if ((input.kind === "postclose" || input.kind === "intraday") && !stages.has("market_commentary")) {
        missing.push("盘面解读");
      }
      if (coverage && !coverage.complete) {
        missing.push(`指数结论（缺 ${coverage.missing.join("、") || "未提交"}）`);
      }
      if (missing.length > 0) {
        throw new ApiError(502, "SUBMISSION_INCOMPLETE",
          `本次未完成：缺${missing.join("、")}（${loop.stopReason}）；已收到的回执保留，可续跑补齐`);
      }
      // 盘前的维持/调整随回执一起带出：提交服务已校验必填，这里只做一致性判定
      const { decision, adjustReason } = input.kind === "preopen"
        ? preopenDecisionOf(loop.submissions as unknown as Array<{ decision?: string | null; adjust_reason?: string | null }>)
        : { decision: undefined, adjustReason: undefined };
      return {
        generator: "model", scenarios: [], gaps: [],
        ...(decision ? { decision, ...(adjustReason ? { adjust_reason: adjustReason } : {}) } : {}),
        rationale: `本次提交 ${loop.submissions.length} 份：${loop.submissions.map((item) => item.branch_id).join(",")}`,
      };
    }
    const runtime = await resolveActiveChatModel(pool, input.agent.model_id);
    const workflow = input.run_context
      ? await loadBranchWorkflow(pool, { runId: input.run_context.run_id, branchId: input.run_context.branch_id })
        ?? await loadFrozenWorkflow(pool, input.run_context.run_id)
      : null;
    const prompt = [workflow?.content, buildMarketPrompt(input, true)].filter(Boolean).join("\n\n");
    const scope = { facts: input.facts, sectors: input.sectors, index_series: input.index_series,
      bar_date: input.date, for_date: input.for_date, cutoff_at: input.facts_pack_cutoff };
    const live = input.date === new Date(input.now).toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" });
    // 复盘是长推理 + 联网查证：不按单次调用截断，只在整轮兜底到点后停止。
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), options.timeoutMs ?? DEFAULT_MARKET_TIMEOUT_MS);
    try {
      // 只回正文而没有 JSON 时补一次显式要求：模型偶尔把结论写成长文，
      // 复盘这类非工具路径没有回执兜底，直接失败会让当天没有复盘产物。
      // 超时同样纳入重试：中止后整轮截止已经过去，重试会立刻按整轮时限结束，
      // 不会把同一份请求再打满一遍。
      let lastError: unknown = null;
      for (let attempt = 1; attempt <= 2; attempt += 1) {
        if (controller.signal.aborted) break;
        // 有运行上下文：先按冻结授权联网查证，再按同一 JSON 契约出结论；
        // 复盘不套用大盘提交工具，完成与否由这里的解析校验决定。
        if (input.run_context) {
          const task = await runWebAwareJsonTask(pool, {
            run: input.run_context, stage: "recap", tools: input.agent.tools,
            modelId: input.agent.model_id, modelSnapshot: input.agent.model_snapshot ?? null,
            live, readTools: input.agent.tools.includes("market") ? [marketHistoryTool(pool, scope), marketSectorRowsTool(scope)] : [],
            systemPrompt: input.agent.prompt_content,
            userPrompt: attempt === 1
              ? prompt
              : `${prompt}\n\n上一次回答没有返回 JSON。现在只输出一个 JSON 对象：不要解释、不要客套。`,
            maxSteps: 6,
            singleCallTimeout: "disabled",
          });
          try {
            const output = parseMarketAgentOutput(task.text);
            // 受控来源：只来自工具真实返回，写进复盘产物供回查
            const web = buildWebEvidence({ marketDate: input.date, ledger: task.ledger, allow: live });
            return web ? { ...output, web_evidence: web } : output;
          } catch (error) {
            lastError = error;
            continue;
          }
        }
        const context = {
          systemPrompt: input.agent.prompt_content,
          messages: [{
            role: "user" as const,
            content: [{
              type: "text" as const,
              text: attempt === 1
                ? prompt
                : `${prompt}\n\n上一次回答没有返回 JSON。现在只输出一个 JSON 对象：不要解释、不要客套、不要 Markdown 文案以外的东西。`,
            }],
            timestamp: Date.now(),
          }],
        };
        const maxTokens = requestOutputBudget(input.agent.model_snapshot, runtime.model, context);
        const message = await runtime.models.completeSimple(runtime.model, context, { signal: controller.signal, maxRetries: 0, maxTokens });
        const text = message.content
          .filter((part): part is { type: "text"; text: string } => part.type === "text")
          .map((part) => part.text)
          .join("\n");
        try {
          return parseMarketAgentOutput(text);
        } catch (error) {
          lastError = error;
        }
      }
      throw lastError ?? new ApiError(502, "AGENT_OUTPUT_INVALID", "模型没有给出可解析的 JSON");
    } catch (error) {
      if (controller.signal.aborted) throw new ApiError(504, "AGENT_TIMEOUT", "模型执行超时");
      throw error instanceof ApiError ? error : new ApiError(502, "AGENT_EXECUTION_FAILED", (error as Error).message);
    } finally {
      clearTimeout(timer);
    }
  };
  return Object.assign(run, { generator: "model" as const });
}
