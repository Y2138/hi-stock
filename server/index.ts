// 服务入口：建池、只读表契约检查、起 HTTP。
// 启动依赖既有数据库结构。工作台迁移由维护者单独执行。
// 本机默认只绑定 127.0.0.1；容器内可绑定 0.0.0.0，但宿主端口仍只映射到 127.0.0.1。
import { loadConfig } from "./config.js";
import { closePool, getPool } from "./db/client.js";
import { createApiServer } from "./http/router.js";
import { JobScheduler, readDispatchScope } from "./scheduler/service.js";
import { IndicatorWorker } from "./indicators/worker.js";
import { assertStartupSafe } from "./startup-guard.js";
import { readGuardEnv } from "./modules/workbench/write-guard.js";
import { analysisNow } from "./modules/analysis/clock.js";

/** 工作台首期必需表：缺表直接显式报缺项，不在启动时补建。 */
const REQUIRED_TABLES = [
  "market_instrument",
  "market_bar",
  "market_trading_day",
  "market_board",
  "market_board_membership",
  "job_definition",
  "job_run",
  "job_run_output",
  "market_news_snapshot",
  "market_news_item",
  "system_setting",
  "llm_provider",
  "llm_model",
  "volume_snapshot",
] as const;

async function checkTableContract(pool: ReturnType<typeof getPool>): Promise<void> {
  const { rows } = await pool.query<{ name: string; present: boolean }>(
    `SELECT name, to_regclass('public.' || name) IS NOT NULL AS present
       FROM unnest($1::text[]) AS name`,
    [[...REQUIRED_TABLES]],
  );
  const missing = rows.filter((row) => !row.present).map((row) => row.name);
  if (missing.length > 0) {
    throw new Error(
      `数据库缺少工作台必需表：${missing.join("、")}。请检查既有 stock 库及其迁移状态。`,
    );
  }
}

/** 现有约束是否已支持「每业务键唯一正式产物」；缺失只记录，不阻塞只读阶段。 */
async function checkFormalOutputContract(pool: ReturnType<typeof getPool>): Promise<string | null> {
  const { rows } = await pool.query<{ indexname: string }>(
    `SELECT indexname FROM pg_indexes
      WHERE tablename = 'job_run_output' AND indexdef ILIKE '%UNIQUE%'`,
  );
  const uniqueColumns = rows
    .map((row) => row.indexname)
    .filter((name) => /job_run_output_/u.test(name) && /unique/iu.test(name));
  return uniqueColumns.length > 0 ? null : "job_run_output 缺少每业务键唯一正式产物的唯一约束";
}

async function main(): Promise<void> {
  let config;
  try {
    config = loadConfig();
  } catch (err) {
    console.error((err as Error).message);
    process.exitCode = 1;
    return;
  }

  const pool = getPool(config.databaseUrl);
  try {
    await checkTableContract(pool);
  } catch (err) {
    console.error("数据库表契约检查失败");
    console.error((err as Error).message);
    process.exitCode = 1;
    await closePool();
    return;
  }

  // 启动身份与安全检查：日志写清进程、目录、库与模式，正式库未确认时拒绝启调度。
  const startupEnv = readGuardEnv();
  const { rows: identityRows } = await pool.query<{ database: string }>("SELECT current_database() AS database");
  const startupDatabase = identityRows[0]?.database ?? "";
  try {
    assertStartupSafe({
      database: startupDatabase,
      readOnly: config.readOnly,
      mode: startupEnv.mode,
      takeoverConfirmed: startupEnv.takeoverConfirmed,
      log: (message) => console.log(message),
    });
  } catch (err) {
    console.error((err as Error).message);
    process.exitCode = 1;
    await closePool();
    return;
  }
  console.log(
    `[entry] pid=${process.pid} cwd=${process.cwd()} database=${startupDatabase} mode=${startupEnv.mode} scheduler=${
      config.schedulerEnabled ? "on" : "off"
    } scope=${(process.env.WORKBENCH_DISPATCH_SCOPE ?? "both").trim() || "both"}${config.readOnly ? ` readonly_by=${config.readOnlySources.join("+") || "default"}` : ""}${
      process.env.WORKBENCH_WRITE_ENABLED === "1"
        ? ` write_capabilities=${(process.env.WORKBENCH_WRITE_CAPABILITIES ?? "").trim() || "none"}`
        : ""
    }`,
  );

  const formalOutputGap = await checkFormalOutputContract(pool);
  if (formalOutputGap) {
    console.warn(`[contract] ${formalOutputGap}：本次只开启只读路径，不写正式产物。`);
  }

  // 统一分析流水线的域 Handler 在启动时注册：未注册的域在触发入口被明确拒绝。
  const { registerAnalysisHandlers } = await import("./modules/analysis/bootstrap.js");
  registerAnalysisHandlers(pool);
  // 任务装配收进工厂：入口和单测共用同一份装配，测试只替换执行器。
  const { createWorkbenchTask } = await import("./scheduler/workbench-task.js");
  const workbenchTask = await createWorkbenchTask(pool);
  const scheduler = new JobScheduler({
    pool,
    databaseUrl: config.databaseUrl,
    // 进程时钟与触发准入共用同一套口径
    now: () => analysisNow(),
    dailyFullMarket: config.dailyFullMarket,
    workbenchTask,
    // 结论入队与投递解耦：入队不发送；是否真的发出由通知工作器的显式开关决定
    notifyConclusion: async (input) => {
      const { enqueueRunConclusion } = await import("./modules/notifications/task-conclusion.js");
      return enqueueRunConclusion(pool, input);
    },
    notifyAlert: async (input) => {
      const { enqueueRunAlert } = await import("./modules/notifications/task-conclusion.js");
      return enqueueRunAlert(pool, input);
    },
  });
  const indicatorWorker = new IndicatorWorker(pool, config.indicatorIntervalMs);
  // 通知投递工作器默认不启动：只有显式 WORKBENCH_NOTIFY_WORKER=1 才发消息，
  // 避免开发/走查期间误发真实飞书或邮件。
  const notifyWorker = process.env.WORKBENCH_NOTIFY_WORKER === "1"
    ? new (await import("./modules/notifications/service.js")).NotificationWorker(pool)
    : null;
  // 邮件通道独立工作器：同样只在显式开关下启动，未启动时邮件只入队不发送
  const emailWorker = process.env.WORKBENCH_NOTIFY_WORKER === "1"
    ? new (await import("./modules/notifications/email-service.js")).EmailNotificationWorker(pool)
    : null;
  const server = createApiServer({ pool });
  let shuttingDown = false;
  let keepAlive: NodeJS.Timeout | null = null;
  const shutdown = async () => {
    if (shuttingDown) return;
    shuttingDown = true;
    console.log("正在停止指标工作器和调度器，并等待当前任务安全退出…");
    await notifyWorker?.stop().catch((error) => {
      console.error(`通知工作器停止失败：${(error as Error).message}`);
      process.exitCode = 1;
    });
    await emailWorker?.stop().catch((error) => {
      console.error(`邮件工作器停止失败：${(error as Error).message}`);
      process.exitCode = 1;
    });
    await indicatorWorker.stop().catch((error) => {
      console.error(`指标工作器停止失败：${(error as Error).message}`);
      process.exitCode = 1;
    });
    await scheduler.stop().catch((error) => {
      console.error(`调度器停止失败：${(error as Error).message}`);
      process.exitCode = 1;
    });
    if (keepAlive) clearInterval(keepAlive);
    if (listening) await new Promise<void>((resolve) => server.close(() => resolve()));
    await closePool();
  };
  process.once("SIGINT", () => void shutdown());
  process.once("SIGTERM", () => void shutdown());

  // WORKBENCH_HTTP=off：调度专用进程不监听任何端口。
  // Agent 侧调度只需要领任务，多余的可写 API 入口等于多开一个没有认证的写面。
  const httpDisabled = (process.env.WORKBENCH_HTTP ?? "").trim().toLowerCase() === "off";
  let listening = false;
  if (httpDisabled) {
    console.log("本进程不监听 HTTP（WORKBENCH_HTTP=off）：只做调度，不提供任何入口。");
  } else {
    await new Promise<void>((resolve, reject) => {
      server.once("error", reject);
      server.listen(config.port, config.host, () => {
        server.off("error", reject);
        listening = true;
        console.log(`资产配置与投资研究工作台已启动：http://${config.host}:${config.port}/`);
        console.log("服务无认证；仅允许通过宿主机 127.0.0.1 访问，请勿暴露到局域网或公网。");
        resolve();
      });
    });
  }
  if (shuttingDown) return;
  if (config.readOnly) {
    console.log(httpDisabled
      ? "只读模式：本进程不监听 HTTP，也不启动调度器，直接退出职责。"
      : "只读模式：不启动调度器与指标工作器，仅提供读接口。");
    return;
  }
  if (!config.schedulerEnabled) {
    // 联调形态：页面与设置可写，但不自动领取任务、不发通知；定时任务由人工单次触发。
    console.log("调度已关闭（WORKBENCH_SCHEDULER=off）：不启动作业调度器与后台工作器，写入按能力位放行。");
    return;
  }
  try {
    await scheduler.start();
    // 无 HTTP 入口时没有监听句柄：调度器的 tick 定时器是 unref 的，
    // 不额外留一个引用，进程会在第一次 tick 之后直接退出。
    if (httpDisabled) keepAlive = setInterval(() => {}, 1 << 30);
    // 指标工作器只吃数据侧队列：Agent 侧进程跑它只会抢数据任务的账
    const scope = readDispatchScope();
    if (scope !== "agent") indicatorWorker.start();
    notifyWorker?.start();
    emailWorker?.start();
    console.log("作业调度器已启动：仅执行工作台白名单数据任务。");
    if (scope !== "agent") console.log("指标工作器已启动。");
    if (notifyWorker || emailWorker) console.log("通知与邮件投递工作器已启动（WORKBENCH_NOTIFY_WORKER=1）。");
  } catch (error) {
    console.error(`作业调度器启动失败：${(error as Error).message}`);
    process.exitCode = 1;
    await shutdown();
  }
}

void main();
