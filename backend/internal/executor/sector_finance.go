package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func sectorFinanceTool(store *storage.Store, run sectorRun, branch sectorIdentity, visible map[string]bool) (llm.RegisteredTool, bool) {
	kinds := []string{}
	if slices.Contains(branch.Tools, "financial") {
		kinds = append(kinds, "financials", "financial_panel")
	}
	if slices.Contains(branch.Tools, "valuation") {
		kinds = append(kinds, "valuation")
	}
	if len(kinds) == 0 || run.snapshot() == nil {
		return llm.RegisteredTool{}, false
	}
	params := sectorSchema(`{"type":"object","properties":{"kind":{"type":"string"},"codes":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":5,"uniqueItems":true}},"required":["kind","codes"],"additionalProperties":false}`)
	params["properties"].(map[string]any)["kind"] = marketEnum(kinds...)
	return llm.RegisteredTool{Version: "sector-finance.v2", NativeSource: true, Spec: llm.ToolSpec{Name: "query_fundamentals", Description: "只读已展开的重点股票，financial_panel 对照三年年报与最新同期，financials 或 valuation 取最近一期。日期精度，非实时，缺数不推断。", Parameters: params}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Kind  string   `json:"kind"`
			Codes []string `json:"codes"`
		}
		denied := llm.OutsideScope
		if decodeMarketSubmission(raw, &args) != nil || len(args.Codes) == 0 || len(args.Codes) > 5 {
			return nil, llm.InvalidQuery
		}
		if !slices.Contains(kinds, args.Kind) {
			return nil, denied
		}
		for i, code := range args.Codes {
			stock, ok := run.snapshot().Stocks[code]
			if !ok || stock.Ref == "" || !visible[stock.Ref] || slices.Contains(args.Codes[:i], code) {
				return nil, denied
			}
		}
		scope := llm.ToolScope{TradeDate: run.Day, CutoffAt: run.Cutoff, AuthorizedCodes: args.Codes}
		if args.Kind == "financial_panel" {
			result, err := llm.SectorFinancialPanel(ctx, store.OLAP.DB, scope, args.Codes)
			if err != nil {
				return nil, err
			}
			if _, ok := result.(llm.EvidenceResult); !ok {
				if p, ok := result.(map[string]any); ok {
					if rows, ok := p["rows"].([]map[string]any); ok {
						for _, row := range rows {
							if row["gap"] == "UNVERIFIED_REPORT_DATE" {
								return nil, llm.UnverifiedReport
							}
						}
					}
				}
				return nil, llm.NoQualifiedData
			}
			ev := result.(llm.EvidenceResult)
			payload := ev.Payload.(map[string]any)
			// Keep per-stock coverage visible even in the short preview of a compacted turn.
			coverage := map[string]int{}
			for _, code := range args.Codes {
				coverage[code] = 0
			}
			for _, row := range payload["rows"].([]map[string]any) {
				if code, ok := row["code"].(string); ok && row["ref"] != nil {
					coverage[code]++
				}
			}
			payload["available_periods_by_code"] = coverage
			var hints []map[string]any
			for _, code := range args.Codes {
				var id int64
				var title, stamp string
				err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT d.id,d.title,t.fetched_at FROM company_disclosure d JOIN disclosure_text t ON t.disclosure_id=d.id WHERE d.code=? AND d.disclosure_day<=? AND d.fetched_at<=t.fetched_at AND t.fetched_at<=? ORDER BY d.disclosure_day DESC,d.id DESC LIMIT 1`, code, run.Day, run.Cutoff.UTC().Format("2006-01-02T15:04:05.000000000Z")).Scan(&id, &title, &stamp)
				if err != nil {
					continue
				}
				available, err := time.Parse(time.RFC3339Nano, stamp)
				if err != nil || available.After(run.Cutoff) {
					continue
				}
				if available.After(ev.AvailableAt) {
					ev.AvailableAt = available
				}
				hints = append(hints, map[string]any{"code": code, "id": id, "title": title, "available_at": available, "read": "query_disclosures 用此 code、id 和 page=1 核对原文后再引用"})
			}
			if len(hints) > 0 {
				payload["cached_disclosures"] = hints
			}
			ev.DataVersion = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(marketJSONString(payload))))
			return ev, nil
		}
		for _, t := range llm.DomainTools(store, scope) {
			if t.Spec.Name != "read_"+args.Kind {
				continue
			}
			request, _ := json.Marshal(map[string]any{"codes": args.Codes, "limit": 1})
			out, err := t.Handler(ctx, request)
			if err != nil {
				return nil, err
			}
			ev, ok := out.(llm.EvidenceResult)
			if !ok {
				return nil, llm.NoQualifiedData
			}
			payload, _ := ev.Payload.(map[string]any)
			rows, ok := payload["rows"].([]map[string]any)
			if !ok {
				return nil, errors.New("INVALID_FINANCE_EVIDENCE")
			}
			refs := []string{}
			for _, row := range rows {
				if ref, ok := row["ref"].(string); ok {
					refs = append(refs, ref)
				}
			}
			payload["refs"] = refs
			return ev, nil
		}
		return nil, denied
	}}, true
}

// Use the same cutoff, grants and audited evidence hook as initial screening.
// Retry can only read a previously bound payload, never a newer local snapshot.
func shortlistFinance(ctx context.Context, store *storage.Store, run sectorRun, branch sectorIdentity, codes []string) map[string]any {
	if !run.requiresSectorPlan() || len(codes) == 0 {
		return nil
	}
	visible := map[string]bool{}
	for _, code := range codes {
		visible[run.Daily.Stocks[code].Ref] = true
	}
	tool, ok := sectorFinanceTool(store, run, branch, visible)
	if !ok {
		return nil
	}
	invoke := llm.EvidenceHook(store, llm.EvidenceScope{RunID: run.ID, BranchID: branch.Branch, ScopeKey: run.Scope, Attempt: run.Attempt, AnchorAt: run.Anchor, CutoffAt: run.Cutoff, ReplayOnly: run.Replay}, sectorSubmit)
	out := map[string]any{}
	for _, kind := range []string{"financial_panel", "valuation"} {
		if kind == "financial_panel" && !slices.Contains(branch.Tools, "financial") || kind == "valuation" && !slices.Contains(branch.Tools, "valuation") {
			continue
		}
		rows := map[string]any{}
		for batch := range slices.Chunk(codes, 5) {
			request, _ := json.Marshal(map[string]any{"kind": kind, "codes": batch})
			v, err := invoke(ctx, tool, request)
			var data struct {
				Rows []map[string]any `json:"rows"`
			}
			raw, _ := v.(json.RawMessage)
			if err != nil || json.Unmarshal(raw, &data) != nil {
				for _, code := range batch {
					rows[code] = "缺截止前可核证据"
				}
				continue
			}
			for _, r := range data.Rows {
				code, _ := r["code"].(string)
				if !slices.Contains(batch, code) || rows[code] != nil {
					continue
				}
				// The panel is newest first. Never replace a missing latest
				// period with an older annual row and present it as current.
				compact := map[string]any{}
				for _, k := range []string{"gap", "report_period", "as_of_date", "available_at", "ref", "prior_ref", "revenue", "revenue_yoy_pct", "net_profit", "parent_net_profit", "parent_net_profit_yoy_pct", "operating_cashflow", "debt_ratio", "pe_ttm", "pb", "ps_ttm"} {
					if r[k] != nil {
						compact[k] = r[k]
					}
				}
				rows[code] = compact
			}
		}
		out[kind] = rows
	}
	return out
}
