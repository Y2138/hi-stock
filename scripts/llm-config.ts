// 模型配置入口（不含凭据的文件/输出）。API Key 只通过环境变量传入，脚本从不打印。
// 用法：
//   npx tsx scripts/llm-config.ts status
//   WORKBENCH_LLM_API_KEY=... npx tsx scripts/llm-config.ts provider <provider_key> <name> <api_protocol> <base_url>
//   npx tsx scripts/llm-config.ts model <provider_id> <model_key> <name> [context_window] [max_tokens]
//   npx tsx scripts/llm-config.ts activate <model_id>
// 所有写操作都过工作台写守卫：需要接管身份、确认标记与 settings 能力。
import pg from "pg";
import {
  activateLlmModel,
  createLlmModel,
  createLlmProvider,
  getActiveModelId,
} from "../server/agent/ai/repo.js";
import { assertWorkbenchWriteAllowed } from "../server/modules/workbench/write-guard.js";

const url = process.env.DATABASE_URL;
if (!url) {
  console.error("缺少 DATABASE_URL。");
  process.exit(1);
}

async function status(pool: pg.Pool): Promise<void> {
  const { rows } = await pool.query<{
    database: string;
    providers: string;
    models: string;
    enabled_models: string;
    active_model_id: string | null;
  }>(
    `SELECT current_database() AS database,
            (SELECT count(*) FROM llm_provider)::text AS providers,
            (SELECT count(*) FROM llm_model)::text AS models,
            (SELECT count(*) FROM llm_model WHERE enabled)::text AS enabled_models,
            (SELECT active_model_id::text FROM llm_setting WHERE singleton) AS active_model_id`,
  );
  const row = rows[0]!;
  console.log(JSON.stringify({
    database: row.database,
    write_enabled: process.env.WORKBENCH_WRITE_ENABLED === "1",
    providers: Number(row.providers),
    models: Number(row.models),
    enabled_models: Number(row.enabled_models),
    active_model_id: row.active_model_id,
    ready: row.active_model_id !== null,
  }, null, 2));
  const active = await getActiveModelId(pool);
  if (active) console.log(`active_model_id=${active}`);
}

async function main(): Promise<void> {
  const [command, ...args] = process.argv.slice(2);
  const pool = new pg.Pool({ connectionString: url });
  try {
    if (command === "status") {
      await status(pool);
      return;
    }

    const target = await assertWorkbenchWriteAllowed(pool, "settings");
    console.log(`目标数据库：${target.database}（已通过隔离校验）`);

    if (command === "provider") {
      const [providerKey, name, apiProtocol, baseUrl] = args;
      if (!providerKey || !name || !apiProtocol || !baseUrl) {
        throw new Error("用法：provider <provider_key> <name> <api_protocol> <base_url>");
      }
      const apiKey = process.env.WORKBENCH_LLM_API_KEY;
      if (!apiKey) throw new Error("缺少 WORKBENCH_LLM_API_KEY 环境变量（值不会被打印）");
      const id = await createLlmProvider(pool, {
        provider_key: providerKey,
        name,
        api_protocol: apiProtocol,
        base_url: baseUrl,
        api_key: apiKey,
      });
      console.log(`provider_id=${id}（API Key 未输出）`);
    } else if (command === "model") {
      const [providerId, modelKey, name, contextWindow, maxTokens] = args;
      if (!providerId || !modelKey || !name) {
        throw new Error("用法：model <provider_id> <model_key> <name> [context_window] [max_tokens]");
      }
      const id = await createLlmModel(pool, providerId, {
        model_key: modelKey,
        name,
        input_modalities: ["text"],
        reasoning: false,
        context_window: Number(contextWindow ?? 128000),
        max_tokens: Number(maxTokens ?? 8192),
      });
      console.log(`model_id=${id ?? "插入失败"}`);
    } else if (command === "activate") {
      const [modelId] = args;
      if (!modelId) throw new Error("用法：activate <model_id>");
      const ok = await activateLlmModel(pool, modelId);
      console.log(`activated=${ok}`);
    } else {
      throw new Error("命令必须是 status / provider / model / activate");
    }
  } finally {
    await pool.end();
  }
}

main().catch((error) => {
  console.error(`执行失败：${(error as Error).message}`);
  process.exitCode = 1;
});
