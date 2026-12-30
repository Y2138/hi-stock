package executor

import (
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
)

func marketSources(f marketFacts) []llm.RegisteredTool {
	return []llm.RegisteredTool{
		marketResearchTool(f, "query_events", "查询冻结的市场事件及出处，不传 code；缺事件不能推断原因。", []string{"events"}, func(_, code string) researchAnswer {
			if code != "" {
				return marketSourceGap("仅提供市场事件，不支持按代码查询")
			}
			// marketReadMessages checks source level, capture, fetch and expiry at freeze.
			rows := []marketMessage{}
			a := researchAnswer{Refs: []string{}}
			for _, m := range f.Messages {
				published, err := time.Parse(time.RFC3339Nano, m.PublishedAt)
				switch {
				case !strings.HasPrefix(m.Ref, "news:") || len(m.Ref) == len("news:") || !marketSourceURL(m.SourceURL) || strings.TrimSpace(m.Title) == "":
					a.Gaps = append(a.Gaps, "事件缺有效来源、标题或引用")
				case err != nil || published.After(f.Cutoff):
					a.Gaps = append(a.Gaps, "事件发布时间无效或晚于知识截止")
				case published.Before(f.Cutoff.Add(-36 * time.Hour)):
					a.Gaps = append(a.Gaps, "事件已超过36小时窗口")
				default:
					rows = append(rows, m)
					a.Refs = append(a.Refs, m.Ref)
				}
			}
			if len(f.Messages) == 0 {
				return marketSourceGap("无可核验的冻结事件，不能据此推断原因")
			}
			a.Rows = rows
			return a
		}),
		marketResearchTool(f, "query_fundamentals", "仅提供冻结截止时各系列最新已披露市场资金（funds），不传 code。按 trade_date 区分所属交易日，北向成交额不是净流入。财报与估值未冻结。", []string{"funds", "financials", "valuation"}, func(kind, code string) researchAnswer {
			if code != "" {
				return marketSourceGap("仅提供市场系列，不支持按代码查询")
			}
			if kind != "funds" {
				return marketSourceGap("未冻结财务披露与估值，不能用资金或行情推算")
			}
			return marketSourceFunds(f)
		}),
	}
}

func marketSourceGap(reason string) researchAnswer {
	return researchAnswer{Rows: []any{}, Refs: []string{}, Gaps: []string{reason}}
}

func marketSourceURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil
}

func marketSourceFunds(f marketFacts) researchAnswer {
	if len(f.Funds) == 0 {
		return marketSourceGap("未冻结市场资金数据")
	}
	rows := []map[string]any{}
	a := researchAnswer{Refs: []string{}}
	for _, r := range f.Funds {
		metric, _ := r["metric"].(string)
		series, _ := r["series"].(string)
		source, _ := r["source_url"].(string)
		date, _ := r["trade_date"].(string)
		value, ok := r["value"].(float64)
		available, live := r["available_at"].(time.Time)
		if !live { // JSON snapshot replay
			stamp, _ := r["available_at"].(string)
			available, _ = time.Parse(time.RFC3339Nano, stamp)
		}
		ref := "fund:" + metric + ":" + series + ":" + date
		market := (metric == "margin_balance" || metric == "northbound_turnover") && (series == "SH" || series == "SZ") && r["unit"] == "CNY"
		etf := metric == "etf_shares" && r["unit"] == "shares" && slices.Contains([]string{"510050.SH", "510300.SH", "510500.SH", "588000.SH", "159915.SZ", "159919.SZ"}, series)
		switch {
		case !market && !etf:
			a.Gaps = append(a.Gaps, "非授权市场系列或单位无效")
		case !marketSourceURL(source) || r["ref"] != ref:
			a.Gaps = append(a.Gaps, "资金缺有效来源或引用")
		case date == "" || date > f.TradeDate:
			a.Gaps = append(a.Gaps, "资金所属日无效或晚于事实日")
		case available.IsZero() || available.After(f.Cutoff) || available.In(marketTZ).Format(time.DateOnly) < date:
			a.Gaps = append(a.Gaps, "资金可用时间无效或晚于知识截止")
		case !ok || value < 0 || math.IsNaN(value) || math.IsInf(value, 0):
			a.Gaps = append(a.Gaps, "资金数值缺失或无效")
		default:
			// ReadMarketFunds orders each series newest first, including legacy snapshots.
			if slices.ContainsFunc(rows, func(row map[string]any) bool { return row["metric"] == metric && row["series"] == series }) {
				continue
			}
			rows = append(rows, map[string]any{"ref": ref, "metric": metric, "series": series, "trade_date": date, "value": value, "unit": r["unit"], "source_url": source, "available_at": available, "prior_observation_date": r["prior_observation_date"], "change_from_prior_observation": r["change_from_prior_observation"]})
			a.Refs = append(a.Refs, ref)
		}
	}
	a.Rows = rows
	a.Gaps = slices.Compact(a.Gaps)
	return a
}
