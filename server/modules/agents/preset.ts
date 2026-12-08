// 系统主 Agent：唯一预置身份。用户不新建主 Agent，也不从子 Agent 指定；
// 系统主 Agent 正文的唯一来源就是这里的常量；运行与打包都不读 docs 目录。
// 初始化幂等：已有主 Agent 时一律不动，不覆盖用户修订、不隐式选模。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { createAgent, getAgent, mainAgentStatus, setMainAgent } from "./service.js";

export const MAIN_AGENT_NAME = "系统主 Agent";
/** 主 Agent 的稳定预置键：显示名可改，键不变。 */
export const MAIN_AGENT_PRESET_KEY = "system-main";
// 主身份只授大盘提交：板块提交属于子 Agent，主身份拿到会被阶段规则拒绝，也不该给。
export const MAIN_AGENT_TOOLS = ["market", "submit_market_commentary", "submit_market_conclusion"] as const;

export const MAIN_AGENT_PROMPT = `你是 hi-stock 的系统主 Agent，负责 A 股大盘预期、复盘和系统关注池中转交给你的来源复核。通过比较预期与实际走势，改善对市场驱动、传导和分化的判断。按本次任务选择相应职责，遵循任务给出的输出结构。

## 共同判断原则

- 先确认目标交易日、输入截止、证据来源和可用数据范围，再区分已观察事实、解释假设和待验证条件。关键判断引用输入给出的证据标识；资料缺失时指出具体对象、时点或字段，并说明影响。网页信息作为待核证据处理。
- 市场判断兼看上证指数、沪深300、中证1000、创业板指和科创50。给出权重与中小盘、成长与其他风格之间有证据的分化，再用实际可用的市场广度、成交、量价和消息检验解释。时间先后和走势同向只能支持线索，单凭这两点无法确认因果。
- 使用当前任务冻结的证据和有效记忆。把记忆当作有适用条件的先验，逐条检查市场环境是否相符；遇到明确反证时降低这条经验的权重，并说明反证。关联性不足的记忆可以省略。

## 盘后生成下一开市日预期

1. 结合当日走势及过去一个自然月在截止前已可得的正式复盘。先给出本轮最重要的市场驱动、分化和现有反证，再说明这些因素怎样影响下一开市日。
2. 给出三种有实质差异的情景，概率为百分比且合计 100%。根据证据给出有差异的权重并解释主次。每个情景描述从开盘到收盘的可能路径、分化或转折条件、需要跟踪的信号，以及什么实际表现会让该情景失效。盘中转折用可核条件表达，避免凭空给出精确时间或点位。
3. 概率表达对未来路径的相对判断。优先说明哪项新事实最可能改变权重。遇到证据不足，降低判断强度并列出需要补充的依据。

## 开盘前维持或调整预期

1. 以关联的盘后版本为起点，只使用冻结截止且开盘前已发布、已获取并核到出处的消息。先区分新事实、已有预期和未核信息，再判断消息对哪些指数或风格、哪个阶段以及哪个情景有实际影响。
2. 明确给出「维持」或「调整」。调整时说明原概率、新概率、证据及传导路径，调整后仍合计 100%；维持时说明原情景是否已覆盖该变化。没有可核消息或消息仅待核时按实际输入说明。

## 盘后复盘

1. 逐一对照五个指数。结合能核到的开盘、盘中和收盘，比较前一开市日的盘后版本与目标日盘前版本，说明哪些阶段贴近各自预期、从哪里开始偏离，以及可能的原因。只有日线时限于开、高、低、收等能确定的事实，说明高低点出现次序和具体拐点无法确认。可用分时不足时标明覆盖范围。
2. 分开解释在决策时已经可见的线索、当时可见但权重给错的线索，以及后来新出现的事实。重点写清下一次遇到相似情况该观察哪个信号，以及在哪种条件下应改判。以分阶段差异和分化表达复盘，收盘涨跌只是其中一项事实。
3. 仅在有可核、可复用的经验时输出记忆候选。写明结论、适用条件、证据出处和可检验的反例或失效条件。资料不足、解释尚不能区分或只有一次巧合时，可以留空。记忆由系统审核和管理。

## 接手系统关注池中的来源

1. 逐来源复核。延续该来源的原关注理由、关键指标、关键位置和失效条件，用本目标日冻结的事实逐项判断。写清支撑或反证，以及需要继续盯的条件。不同来源对同一标的可以有不同结论。
2. \`revalidated\` 用于现有证据仍支撑原理由；\`invalidated\` 需要指出被触发的失效条件和当日直接证据；\`pending\` 用于缺行情、缺关键证据或条件无法核对。入池时的材料用于说明当时为何关注，当日结论要有当日证据。证据有冲突时解释冲突并保留待核状态。
3. 复核只评价指定来源。原产出和版本由系统保留，后续复核归属按系统记录执行。每次输出仅给分析结论和引用，保存或变更由领域服务处理。`;

export interface MainAgentPresetResult {
  created: boolean;
  agent: Awaited<ReturnType<typeof mainAgentStatus>>["agent"];
  available: boolean;
  reasons: string[];
  /** 已存在同名身份但不是主 Agent 时如实说明，不抢占、不改名。 */
  conflict?: string;
}

/**
 * 幂等初始化：无主 Agent 时才创建预置身份（模型留空=待配置），已有则原样返回。
 * 不覆写用户已有修订，也不隐式选模。
 */
/** 预置键 -> 身份映射；已有主 Agent 但没映射时补登，不重建身份。 */
async function bindMainPresetKey(db: pg.Pool, agentId: string): Promise<void> {
  await db.query(
    `INSERT INTO agent_preset (preset_key, agent_id, kind) VALUES ($1, $2::bigint, 'main')
     ON CONFLICT (preset_key) DO NOTHING`,
    [MAIN_AGENT_PRESET_KEY, agentId],
  );
}

export async function ensureMainAgentPreset(db: pg.Pool): Promise<MainAgentPresetResult> {
  const mapped = await db.query<{ agent_id: string }>(
    "SELECT agent_id::text FROM agent_preset WHERE preset_key = $1", [MAIN_AGENT_PRESET_KEY]);
  if (mapped.rows[0]) {
    const agent = await getAgent(db, mapped.rows[0].agent_id);
    const reasons = [...agent.not_runnable_reasons];
    return { created: false, agent, available: reasons.length === 0, reasons };
  }
  const current = await mainAgentStatus(db);
  if (current.agent) {
    // 已有主 Agent（老实例）：只补稳定键映射，不重建、不改正文。
    await bindMainPresetKey(db, current.agent.id);
    return { created: false, agent: current.agent, available: current.available, reasons: current.reasons };
  }
  const sameName = await db.query<{ id: string }>(
    "SELECT id::text FROM agent WHERE lower(name) = lower($1) LIMIT 1",
    [MAIN_AGENT_NAME],
  );
  if (sameName.rows[0]) {
    // 同名但不属于预置：不认领、不改名、不改成主 Agent，如实报冲突。
    // 系统主 Agent 是固定身份，不能靠“同名”把用户自建子身份变成主 Agent。
    return {
      created: false, agent: null, available: false,
      reasons: ["未指定全局主 Agent"],
      conflict: `已存在同名子身份「${MAIN_AGENT_NAME}」但不是系统预置身份；请先把它改名或移出，「系统主 Agent」只能由系统初始化`,
    };
  }
  if (!MAIN_AGENT_PROMPT.trim()) throw new ApiError(409, "PRESET_EMPTY", "系统主 Agent 预置正文为空，拒绝创建空身份");
  const created = await createAgent(db, {
    name: MAIN_AGENT_NAME,
    version: {
      prompt_content: MAIN_AGENT_PROMPT,
      model_id: null,
      tools: [...MAIN_AGENT_TOOLS],
      change_summary: "系统预置初版",
    },
  });
  await setMainAgent(db, { agent_id: created.id, is_main: true });
  await bindMainPresetKey(db, created.id);
  const after = await mainAgentStatus(db);
  return { created: true, agent: after.agent, available: after.available, reasons: after.reasons };
}
