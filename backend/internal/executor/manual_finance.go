package executor

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// The same stock may have several independent reviewers. Freeze once per
// symbol and dataset, but distribute only explicitly authorized datasets.
func manualFinance(ctx context.Context, s *storage.Store, f *manualFrozen) {
	cutoff := f.Request.Cutoff
	if f.StockCutoff != nil {
		cutoff = *f.StockCutoff
	}
	cache := map[string]any{}
	for i, t := range f.Targets {
		if t.AgentID <= 0 || t.Code == "" || f.Stocks[t.Code].Price <= 0 || !slices.Contains(t.Tools, "market") {
			continue
		}
		if canNews(t.Tools) {
			key := t.Code + ":news"
			if _, ok := cache[key]; !ok {
				cache[key] = nil
				out, e := ReadResearchNews(ctx, s, t.Code, "", cutoff, cutoff)
				if ev, ok := out.(llm.EvidenceResult); ok && e == nil {
					cache[key] = ev.Payload
				}
			}
			if cache[key] != nil {
				if f.Targets[i].Finance == nil {
					f.Targets[i].Finance = map[string]any{}
				}
				f.Targets[i].Finance["research_news"] = cache[key]
			}
		}
		if slices.Contains(t.Tools, "financial") {
			key := t.Code + ":disclosure"
			if _, ok := cache[key]; !ok {
				cache[key] = nil
				var id int64
				if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT d.id FROM company_disclosure d JOIN disclosure_text t ON t.disclosure_id=d.id WHERE d.code=? AND d.kind IN ('operating','report','correction') AND d.disclosure_day<=? AND t.fetched_at<=? ORDER BY d.disclosure_day DESC,d.id DESC LIMIT 1`, t.Code, f.Request.Day, cutoff.UTC().Format("2006-01-02T15:04:05.000000000Z")).Scan(&id); err == nil {
					out, err := DisclosureText(ctx, s, t.Code, id, "", 1, cutoff, cutoff)
					if ev, ok := out.(llm.EvidenceResult); err == nil && ok {
						cache[key] = ev.Payload
					}
				}
			}
			if cache[key] != nil {
				if f.Targets[i].Finance == nil {
					f.Targets[i].Finance = map[string]any{}
				}
				f.Targets[i].Finance["cached_disclosure_first_page"] = cache[key]
			}
		}
		for _, tool := range llm.DomainTools(s, llm.ToolScope{TradeDate: f.Request.Day, CutoffAt: cutoff, AuthorizedCodes: []string{t.Code}}) {
			var grant, label string
			switch tool.Spec.Name {
			case "read_financials":
				grant, label = "financial", "财务"
			case "read_valuation":
				grant, label = "valuation", "估值"
			default:
				continue
			}
			if !slices.Contains(t.Tools, grant) {
				continue
			}
			key := t.Code + ":" + grant
			if _, ok := cache[key]; !ok {
				cache[key] = nil
				out, err := tool.Handler(ctx, json.RawMessage(`{"limit":1}`))
				if ev, ok := out.(llm.EvidenceResult); ok && err == nil && !ev.AvailableAt.After(cutoff) {
					cache[key] = ev.Payload
				}
			}
			target := &f.Targets[i]
			if cache[key] == nil {
				target.Gaps = append(target.Gaps, "缺截止前可核"+label+"，不推算")
				continue
			}
			if target.Finance == nil {
				target.Finance = map[string]any{}
			}
			target.Finance[grant] = cache[key]
			if grant == "financial" {
				panelKey := t.Code + ":financial_panel"
				if _, found := cache[panelKey]; !found {
					cache[panelKey] = nil
					out, err := stockPanel(ctx, s, f.Request.Day, t.Code, cutoff)
					if ev, ok := out.(llm.EvidenceResult); ok && err == nil {
						cache[panelKey] = ev.Payload
					}
				}
				if cache[panelKey] != nil {
					target.Finance["financial_panel"] = cache[panelKey]
				}
			}
			payload, _ := cache[key].(map[string]any)
			rows, _ := payload["rows"].([]map[string]any)
			if len(rows) > 0 {
				if gap := financeAgeGap(grant, rows[0], f.Request.Day, cutoff); gap != "" {
					target.Gaps = append(target.Gaps, gap)
				}
			}
		}
	}
}

func stockPanel(ctx context.Context, s *storage.Store, day, code string, cutoff time.Time) (any, error) {
	codes := []string{code}
	return llm.FinancialPanel(ctx, s.OLAP.DB, llm.ToolScope{TradeDate: day, AuthorizedCodes: codes, CutoffAt: cutoff}, codes)
}

// Only before a new run freezes its evidence. Model tools and retries never call this.
func ensurePanelHistory(ctx context.Context, s *storage.Store, day string, targets []ResearchDataTarget) []ResearchDataGap {
	now := time.Now().In(marketTZ)
	if day != now.Format(time.DateOnly) || !slices.ContainsFunc(targets, func(t ResearchDataTarget) bool { return t.Financial }) {
		return nil
	}
	var open bool
	if err := s.OLAP.DB.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=?::DATE AND fetched_at<=?`, day, now).Scan(&open); err != nil || !open {
		return []ResearchDataGap{{"", "financial", "未确认开市日，仅用本地财报"}}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var gaps []ResearchDataGap
	ids := map[string]int64{}
	var codes []string
	for _, t := range targets {
		if !t.Financial || !manualShareCode.MatchString(t.Code) || ids[t.Code] != 0 {
			continue
		}
		var id int64
		if s.OLAP.DB.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE kind='stock' AND code=?`, t.Code).Scan(&id) != nil {
			gaps = append(gaps, ResearchDataGap{t.Code, "financial", "无法核实财报对象"})
			continue
		}
		ids[t.Code] = id
		out, err := stockPanel(ctx, s, day, t.Code, now)
		if err != nil {
			gaps = append(gaps, ResearchDataGap{t.Code, "financial", "多年财务检查失败"})
			continue
		}
		if ev, ok := out.(llm.EvidenceResult); ok && panelReady(ev, now) {
			continue
		}
		var attempted bool
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_fetch_run f,json_each(f.scope,'$.codes') c WHERE f.channel='hithink+eastmoney' AND julianday(f.started_at)>=julianday(?) AND c.value=?)`, now.Add(-time.Hour).UTC().Format(time.RFC3339Nano), t.Code).Scan(&attempted); err != nil || attempted {
			gaps = append(gaps, ResearchDataGap{t.Code, "financial", "多年财报仍有缺项，近期已尝试或无法核实补采记录"})
			continue
		}
		if len(codes) >= 5 {
			gaps = append(gaps, ResearchDataGap{t.Code, "financial", "本轮多年补采已达5只，仅用本地记录"})
			continue
		}
		codes = append(codes, t.Code)
	}
	if len(codes) == 0 {
		return gaps
	}
	result, err := SyncFinancialHistory(ctx, s, codes, ids)
	if err != nil {
		for _, code := range codes {
			gaps = append(gaps, ResearchDataGap{code, "financial", "多年财务补采未完成，仅用已核实记录"})
		}
	} else if missing, ok := result["gaps"].([]valueGap); ok {
		for _, g := range missing {
			gaps = append(gaps, ResearchDataGap{g.Code, "financial", "多年财务部分缺失，以已核实记录为准"})
		}
	}
	return gaps
}

func panelReady(ev llm.EvidenceResult, now time.Time) bool {
	p, _ := ev.Payload.(map[string]any)
	rows, _ := p["rows"].([]map[string]any)
	if len(rows) == 0 {
		return false
	}
	period, _ := rows[0]["report_period"].(string)
	if period < lastCompletedQuarter(now) && ev.AvailableAt.In(marketTZ).Format(time.DateOnly) != now.Format(time.DateOnly) {
		return false
	}
	for _, gap := range ev.Gaps {
		if !strings.HasSuffix(gap, ":QUARTER_BASE_NEWER_VERSION") {
			return false
		}
	}
	return true
}
