// 六份参考身份直接预置成子 Agent：稳定预置键（文件名）、提示词原文、签名核验、工具范围固定。
// 幂等：同名身份已存在就跳过（保留用户修订），不认领、不改名、不覆盖。
import crypto from "node:crypto";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";
import { inServiceTransaction } from "../../db/transaction.js";
import { getActiveLlmConfig } from "../../agent/ai/repo.js";
import { getAgent, createAgent, updateAgent, renamePresetAgent } from "./service.js";
import { SUBAGENT_PROMPT_TEMPLATES } from "./prompt-templates.js";


/** 子 Agent 的工具范围：研究型身份只用行情、指标、板块、财报、估值和记忆。 */
export const SUBAGENT_PRESET_TOOLS = ["market", "indicator", "board", "financial", "valuation", "memory", "submit_sector_selection"] as const;

export interface SubagentPreset {
  /** 稳定预置键：提示词文件名（不含扩展名）。 */
  key: string;
  name: string;
  content: string;
  sha256: string;
  /** 研究立场：由预置键前缀归纳，只用于名录展示，不写入任何枚举。 */
  stance: string;
}

/** 固定六份预置：生产身份只由这张清单决定，不靠扫描目录。 */
export const FIXED_SUBAGENT_FILES = [
  { file: "价值一-便宜与预期派.md", name: "便宜与预期派" },
  { file: "价值二-企业质量派.md", name: "企业质量派" },
  { file: "交易一-趋势交易派.md", name: "趋势交易派" },
  { file: "交易二-筹码短线派.md", name: "筹码短线派" },
  { file: "A股-价值派.md", name: "A 股价值派" },
  { file: "A股-情绪接力派.md", name: "A 股情绪接力派" },
] as const;

function stanceOf(key: string): string {
  if (key.includes("价值")) return "价值";
  if (key.includes("情绪")) return "情绪";
  if (key.includes("交易") || key.includes("筹码")) return "交易";
  return "综合";
}

export function listSubagentPresets(): SubagentPreset[] {
  // 正文来自源码常量：运行与打包都不再依赖 docs 目录；清单顺序仍是固定六份。
  return FIXED_SUBAGENT_FILES.flatMap(({ file, name }) => {
    const key = file.replace(/\.md$/u, "");
    const template = SUBAGENT_PROMPT_TEMPLATES.find((item) => item.key === key);
    if (!template) return [];
    const content = template.content.trim();
    return [{
      key, name, content,
      sha256: crypto.createHash("sha256").update(content).digest("hex"),
      stance: stanceOf(key),
    }];
  });
}

export interface DefaultModelChoice {
  id: string | null;
  model_key: string | null;
  /** 未绑定的原因：没有可用的全局当前模型时集中提示，不按模型数量猜。 */
  reason: string | null;
}

/**
 * 业务默认模型 = 设置页选定的全局当前模型（llm_setting.active_model_id），
 * 与对话、自动流程共用同一入口；只校验它现在仍可用（厂商启用、模型启用、已配密钥）。
 * 没有选中就如实报缺，不按“启用模型只有一个”去猜，也不新增默认选择界面。
 */
export async function resolveBusinessDefaultModel(db: pg.Pool): Promise<DefaultModelChoice> {
  const config = await getActiveLlmConfig(db);
  if (!config) {
    return {
      id: null, model_key: null,
      reason: "系统设置里还没有选定当前模型（llm_setting.active_model_id）：预置子 Agent 先建为空模型版本",
    };
  }
  const problems: string[] = [];
  if (!config.provider.enabled) problems.push("模型厂商已停用");
  if (!config.model.enabled) problems.push("模型已停用");
  if (!config.provider.api_key_configured) problems.push("厂商未配置密钥");
  if (problems.length > 0) {
    return {
      id: null, model_key: config.model.model_key,
      reason: `设置页选定的当前模型暂不可用（${problems.join("、")}）：先修好再幂等补齐绑定`,
    };
  }
  return { id: config.model.id, model_key: config.model.model_key, reason: null };
}

export interface SubagentPresetResult {
  created: Array<{ key: string; id: string; name: string; version_no: number; model_key: string | null }>;
  upgraded: Array<{ key: string; id: string; version_no: number; model_key: string | null }>;
  renamed: Array<{ key: string; id: string; name: string }>;
  skipped: Array<{ key: string; id: string | null; reason: string }>;
  failed: Array<{ key: string; reason: string }>;
  model: DefaultModelChoice;
  total_keys: number;
}

const PRESET_LOCK_NAMESPACE = 0x70727374; // 'prst'

/** 同名手工身份占用了显示名时，预置改用带来源区分的显示名；身份仍由预置键识别。 */
function displayNameFor(key: string, taken: boolean): string {
  return taken ? `${key}（预置）` : key;
}

/**
 * 幂等初始化六个预置子 Agent：
 * - 身份由 agent_preset.preset_key 识别，同名手工身份保留、预置改显示名，六个仍然都存在；
 * - 并发用 advisory lock 串行同一预置键，部分失败可安全重跑；
 * - 业务默认模型就绪时，只给「系统预置、用户没改过、当前版本仍未绑模型」的身份追加绑定版本，历史保留。
 */
export async function ensureSubagentPresets(db: pg.Pool): Promise<SubagentPresetResult> {
  await assertWorkbenchWriteAllowed(db, "settings");
  const presets = listSubagentPresets();
  if (presets.length !== FIXED_SUBAGENT_FILES.length) {
    throw new ApiError(409, "PRESET_FILES_MISSING", `固定六份预置文件不全：只找到 ${presets.length}/${FIXED_SUBAGENT_FILES.length}`);
  }
  const model = await resolveBusinessDefaultModel(db);
  const created: SubagentPresetResult["created"] = [];
  const upgraded: SubagentPresetResult["upgraded"] = [];
  const renamed: SubagentPresetResult["renamed"] = [];
  const skipped: SubagentPresetResult["skipped"] = [];
  const failed: SubagentPresetResult["failed"] = [];

  for (const preset of presets) {
    try {
      const outcome = await inServiceTransaction(db, async (client) => {
        await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [
          PRESET_LOCK_NAMESPACE, `preset:${preset.key}`,
        ]);
        const mapped = await client.query<{ agent_id: string }>(
          "SELECT agent_id::text FROM agent_preset WHERE preset_key = $1", [preset.key]);
        const mappedId = mapped.rows[0]?.agent_id;
        if (mappedId) {
          const agent = await getAgent(client as unknown as pg.Pool, mappedId);
          const current = agent.current;
          const isSystemVersion = (current?.change_summary ?? "").startsWith("系统预置");
          // 旧版预置拿文件名当显示名：仍是系统版本、名字没被用户改过的，同步成 PRD 短名
          let renamedTo: string | null = null;
          if (isSystemVersion) {
            const target = preset.name + (agent.name.endsWith("（预置）") ? "（预置）" : "");
            if ([preset.key, `${preset.key}（预置）`].includes(agent.name) && target !== agent.name) {
              await renamePresetAgent(client, { agent_id: mappedId, name: target });
              renamedTo = target;
            }
          }
          if (model.id && !current?.model_id && isSystemVersion) {
            const updated = await updateAgent(db, {
              agent_id: mappedId,
              expected_version_no: current!.version_no,
              version: {
                prompt_content: current!.prompt_content ?? preset.content,
                model_id: model.id,
                tools: current!.tools?.length ? current!.tools : [...SUBAGENT_PRESET_TOOLS],
                change_summary: `系统预置：补齐业务默认模型（sha256:${preset.sha256.slice(0, 12)}）`,
              },
            });
            return { kind: "upgraded" as const, agent: updated, renamed_to: renamedTo };
          }
          return {
            kind: "skipped" as const, agent, renamed_to: renamedTo,
            reason: renamedTo
              ? "预置键已存在：显示名同步为 PRD 短名，正文、模型与状态不变"
              : "预置键已存在：保留现有正文、模型与状态",
          };
        }
        const sameName = await client.query<{ id: string }>(
          "SELECT id::text FROM agent WHERE lower(name) = lower($1) LIMIT 1", [preset.name]);
        if (sameName.rows[0]) {
          const bound = await client.query<{ n: string }>(
            "SELECT count(*)::text AS n FROM agent_preset WHERE agent_id = $1::bigint", [sameName.rows[0].id]);
          if (Number(bound.rows[0]?.n ?? 0) > 0) {
            return { kind: "skipped" as const, agent: null, renamed_to: null, reason: "同名身份已被别的预置键占用，跳过不覆盖" };
          }
        }
        const name = displayNameFor(preset.name, Boolean(sameName.rows[0]));
        const agent = await createAgent(db, {
          name,
          version: {
            prompt_content: preset.content,
            model_id: model.id,
            tools: [...SUBAGENT_PRESET_TOOLS],
            change_summary: `系统预置 v1 · sha256:${preset.sha256.slice(0, 12)}`,
          },
        });
        await client.query(
          "INSERT INTO agent_preset (preset_key, agent_id, kind) VALUES ($1, $2::bigint, 'subagent')",
          [preset.key, agent.id],
        );
        return { kind: "created" as const, agent, renamed_to: null };
      });
      if (outcome.kind === "created") {
        created.push({
          key: preset.key, id: outcome.agent!.id, name: outcome.agent!.name,
          version_no: outcome.agent!.current?.version_no ?? 1,
          model_key: outcome.agent!.current?.model_key ?? null,
        });
      } else if (outcome.kind === "upgraded") {
        if (outcome.renamed_to) renamed.push({ key: preset.key, id: outcome.agent!.id, name: outcome.renamed_to });
        upgraded.push({
          key: preset.key, id: outcome.agent!.id,
          version_no: outcome.agent!.current?.version_no ?? 1,
          model_key: outcome.agent!.current?.model_key ?? null,
        });
      } else {
        if (outcome.renamed_to && outcome.agent) {
          renamed.push({ key: preset.key, id: outcome.agent.id, name: outcome.renamed_to });
        }
        skipped.push({ key: preset.key, id: outcome.agent?.id ?? null, reason: outcome.reason! });
      }
    } catch (error) {
      // 单个预置失败不影响其他五个，重跑只补这一条。
      failed.push({ key: preset.key, reason: (error as Error).message });
    }
  }
  return { created, upgraded, renamed, skipped, failed, model, total_keys: presets.length };
}
