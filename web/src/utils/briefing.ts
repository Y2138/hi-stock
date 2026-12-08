export const PRIMARY_INDICES = [
  { code: '000001.SH', name: '上证指数', color: '#326397' }, { code: '000300.SH', name: '沪深300', color: '#775698' },
  { code: '399006.SZ', name: '创业板指', color: '#317681' }, { code: '000688.SH', name: '科创50', color: '#906124' },
];

export const NEWS_BIAS: Record<string, string> = {
  positive: "利好", neutral: "中性", negative: "利空", mixed: "多空并存",
  mixed_positive: "多空并存偏多", mixed_negative: "多空并存偏空", unknown: "证据不足",
};

export function linkedDay(value:unknown){return typeof value==='string' && /^\d{4}-\d{2}-\d{2}$/.test(value) && !Number.isNaN(Date.parse(value)) && new Date(value).toISOString().slice(0,10)===value ? value : '';}
