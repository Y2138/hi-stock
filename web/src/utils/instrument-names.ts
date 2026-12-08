import { reactive } from 'vue';
import { apiClient } from '../api/client';

const names = reactive(new Map<string,string>());
const pending = new Map<string,Promise<void>>();
export function instrumentName(code: string, supplied?: string | null) {
  return supplied && supplied !== code ? supplied : names.get(code) || '名称待核';
}
const CODE = /\b\d{6}\.(?:SH|SZ|BJ|TI)\b/g;
export function namedText(text: string) {
  // 「名称（代码）」已经点了名，只留名称，别变成「上证指数（上证指数）」
  return text
    .replace(/([\u4e00-\u9fa5A-Za-z0-9]{2,12})（(\d{6}\.(?:SH|SZ|BJ|TI))）/g, (whole, _label, code: string) => names.get(code) || whole)
    .replace(CODE, code => names.get(code) || code);
}
export async function resolveNames(value: unknown) {
  const codes = new Set(JSON.stringify(value ?? '').match(/\b\d{6}\.(?:SH|SZ|BJ|TI)\b/g) || []);
  await Promise.all([...codes].map(code => {
    if (names.has(code)) return;
    const existing = pending.get(code);
    if (existing) return existing;
    const request = apiClient.get<{ code:string; name:string }[]>(`/api/instruments?q=${encodeURIComponent(code)}&limit=5`).then(result => {
      const name = result.ok && result.data.find(item => item.code === code)?.name;
      if (name && name !== code) names.set(code,name);
    }).finally(() => pending.delete(code));
    pending.set(code,request);
    return request;
  }));
}

/**
 * 历史记录的显示兜底：早期产物把对象用 String() 落成了字面量 "[object Object]"。
 * 存下来的原文已经无法还原，就如实说这次缺项没记下详情，不把占位符甩给用户。
 * 真存成可读结构（对象里带文本字段）的照常渲染。
 */
const PLACEHOLDER = /\[object Object\]/g;
export function recordedText(value: unknown, fallback = '当次缺项未记录详情（早期产物未保存明细）'): string {
  if (typeof value === 'string') {
    const text = value.trim();
    if (!text) return fallback;
    if (/^\[object Object\]$/.test(text)) return fallback;
    return namedText(text).replace(PLACEHOLDER, '（内容未记录）');
  }
  if (Array.isArray(value)) {
    const parts: string[] = value.map(item => recordedText(item, '')).filter((item): item is string => !!item);
    return parts.length ? parts.join('；') : fallback;
  }
  if (value && typeof value === 'object') {
    const row = value as Record<string, unknown>;
    for (const key of ['text', 'summary', 'note', 'content', 'reason', 'detail', 'description']) {
      const inner = row[key];
      if (typeof inner === 'string' && inner.trim()) return namedText(inner.trim());
    }
    const pairs = Object.entries(row)
      .filter(([, v]) => v !== null && v !== undefined && typeof v !== 'object')
      .map(([k, v]) => `${k}：${String(v)}`);
    return pairs.length ? pairs.join('；') : fallback;
  }
  return fallback;
}
