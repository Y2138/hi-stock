// 分析链路取"现在"的唯一入口：单测可以显式传时刻复现交易时段，
// 其它任何实例（takeover / 生产）都按真实时钟，环境变量不生效。

export function analysisNow(explicit?: Date): Date {
  // 正式实现只用真实时钟；需要确定时点的调用方显式传日期，不从环境变量回放假时间。
  if (explicit) return explicit;
  return new Date();
}
