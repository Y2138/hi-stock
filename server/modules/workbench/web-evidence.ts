// 联网查证的受控来源账：只由工具真实返回的 URL 写入，绝不接受模型自填网址。
// 用途：分支证据里可回查"这一版结论用了哪些公开页面、什么时候抓的、页面标注的发布时间"。
import type { WebFetchResult } from "../../agent/web-fetch-provider.js";
import type { WebResearchResult } from "../../agent/web-research-provider.js";

export interface WebSourceRecord {
  url: string;
  domain: string;
  title: string | null;
  /** 页面/来源自己标注的发布时间：检索结果有就记，没有就是 null，不猜。 */
  published_at: string | null;
  /** 工具真实拿到这条内容的时刻（检索命中或抓取正文）。 */
  fetched_at: string;
  via: "web_search" | "web_fetch";
  /** 检索摘要 / 抓到的正文（>200 字符才算有正文）。 */
  kind: "search_result" | "fetched_body";
  has_body: boolean;
}

/** 分支证据里的受控结构：行情日与实际查证时点分开写，历史回放照原截止封闭。 */
export interface WebEvidence {
  /** 本次研究/复核依据的行情日（可能是上一收盘日）。 */
  market_date: string;
  /** 服务端记录的查证完成时刻：这一版结论实际联网的时间。 */
  checked_at: string;
  /** 实际用到的页面；顺序按首次命中。 */
  sources: WebSourceRecord[];
}

/** 一次工具循环内的来源账：同一 URL 多次命中只保留最早一次与"是否有正文"的并集。 */
export class WebSourceLedger {
  private readonly records = new Map<string, WebSourceRecord>();

  addSearch(results: WebResearchResult[]): void {
    for (const item of results) {
      // 检索摘要不算正文：已有正文记录时不降级
      this.merge({
        url: item.url, domain: item.domain, title: item.title || null,
        published_at: item.publishedAt ?? null, fetched_at: item.fetchedAt,
        via: "web_search", kind: "search_result", has_body: false,
      });
    }
  }

  addFetch(result: WebFetchResult): void {
    this.merge({
      url: result.url, domain: result.domain,
      title: result.title ?? null,
      published_at: null, fetched_at: result.fetchedAt,
      via: "web_fetch", kind: "fetched_body",
      has_body: result.text.length > 200,
    });
  }

  private merge(next: WebSourceRecord): void {
    if (!next.url.trim()) return;
    const current = this.records.get(next.url);
    if (!current) {
      this.records.set(next.url, next);
      return;
    }
    // 抓到正文时用"抓正文那一刻"当抓取时点；只有检索摘要才用检索命中时点
    const bodyNow = next.kind === "fetched_body" || current.kind === "fetched_body";
    const fetchedAt = next.kind === "fetched_body" ? next.fetched_at
      : current.kind === "fetched_body" ? current.fetched_at
        : (current.fetched_at <= next.fetched_at ? current.fetched_at : next.fetched_at);
    this.records.set(next.url, {
      ...current,
      title: current.title ?? next.title,
      published_at: current.published_at ?? next.published_at,
      fetched_at: fetchedAt,
      kind: bodyNow ? "fetched_body" : next.kind,
      via: bodyNow ? "web_fetch" : next.via,
      has_body: current.has_body || next.has_body,
    });
  }

  list(): WebSourceRecord[] {
    return [...this.records.values()];
  }

  get size(): number {
    return this.records.size;
  }
}

/**
 * 组装分支证据：只在"当前研究"里挂来源。
 * 回放/历史目标日不挂：今天抓到的网页不能算作过去那一版结论的证据。
 */
export function buildWebEvidence(input: {
  marketDate: string;
  ledger: WebSourceLedger;
  allow: boolean;
  now?: () => Date;
}): WebEvidence | null {
  if (!input.allow) return null;
  const sources = input.ledger.list();
  if (sources.length === 0) return null;
  return {
    market_date: input.marketDate,
    checked_at: (input.now?.() ?? new Date()).toISOString(),
    sources,
  };
}
