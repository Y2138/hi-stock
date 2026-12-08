// 限流与重试：串行间隔限流器 + 指数退避
// 设计契约：docs/product/Stock_策略演进系统_产品方案_v2.0.md §5.2
// 批量请求串行且间隔不小于 3 秒；仅瞬时错误按调用方判定执行有界指数退避。

export type SleepFn = (ms: number, signal?: AbortSignal) => Promise<void>;

export const defaultSleep: SleepFn = (ms, signal) => new Promise((resolve, reject) => {
  signal?.throwIfAborted();
  const timer = setTimeout(() => {
    signal?.removeEventListener("abort", onAbort);
    resolve();
  }, ms);
  const onAbort = () => {
    clearTimeout(timer);
    reject(signal!.reason);
  };
  signal?.addEventListener("abort", onAbort, { once: true });
});

/**
 * 串行间隔限流器：相邻两次放行的间隔不小于 minIntervalMs。
 * 所有调用方共享同一实例即形成全局串行队列（acquire 按注册顺序逐个放行）。
 * sleep 可注入，测试用记录型假函数避免真实等待。
 */
export class RateLimiter {
  private lastRelease = 0;
  private chain: Promise<void> = Promise.resolve();

  constructor(
    private readonly minIntervalMs = 3000,
    private readonly sleep: SleepFn = defaultSleep,
  ) {}

  /** 获取一个令牌；返回的 Promise 在放行后 resolve */
  acquire(signal?: AbortSignal): Promise<void> {
    const turn = this.chain.then(async () => {
      signal?.throwIfAborted();
      const wait = this.minIntervalMs - (Date.now() - this.lastRelease);
      if (wait > 0) await this.sleep(wait, signal);
      signal?.throwIfAborted();
      this.lastRelease = Date.now();
    });
    // 排队链本身不因单个等待失败而中断
    this.chain = turn.catch(() => {});
    return turn;
  }
}

export interface BackoffOptions {
  /** 最大重试次数（不含首次），缺省 2 */
  maxRetries?: number;
  /** 退避基数毫秒，缺省 2000；第 n 次重试等待 base * 2^(n-1)，封顶 maxDelayMs */
  baseDelayMs?: number;
  maxDelayMs?: number;
  /** 服务端 Retry-After 的上限，缺省 60000：供应商给出超长等待时不能把整条队列挂住 */
  maxRetryAfterMs?: number;
  sleep?: SleepFn;
  /** 判断错误是否可重试；缺省全部可重试 */
  shouldRetry?: (err: unknown) => boolean;
  /** 从错误中提取服务端要求的等待毫秒（如 Retry-After），优先于指数退避 */
  retryAfterMs?: (err: unknown) => number | null;
  signal?: AbortSignal;
}

/** 指数退避重试包装：仅对 shouldRetry 判为可重试的错误退避，其余直接抛出 */
export async function withBackoff<T>(fn: () => Promise<T>, opts: BackoffOptions = {}): Promise<T> {
  const maxRetries = opts.maxRetries ?? 2;
  const base = opts.baseDelayMs ?? 2000;
  const cap = opts.maxDelayMs ?? 8000;
  const sleep = opts.sleep ?? defaultSleep;
  let attempt = 0;
  for (;;) {
    try {
      opts.signal?.throwIfAborted();
      return await fn();
    } catch (err) {
      if (attempt >= maxRetries || !(opts.shouldRetry ? opts.shouldRetry(err) : true)) {
        throw err;
      }
      attempt += 1;
      const hint = opts.retryAfterMs?.(err);
      // Retry-After 必须封顶：供应商偶发返回超长等待时，不能让单条请求把整条队列挂住数十分钟。
      const maxHint = opts.maxRetryAfterMs ?? 60_000;
      const delay = hint != null && hint > 0 ? Math.min(hint, maxHint) : Math.min(base * 2 ** (attempt - 1), cap);
      await sleep(delay, opts.signal);
    }
  }
}
