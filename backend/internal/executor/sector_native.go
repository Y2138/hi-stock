package executor

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

func sectorFeedback(ctx context.Context, store *storage.Store, run sectorRun, branch sectorIdentity, selected []sectorBoardPick) context.Context {
	snap := run.snapshot()
	if run.Replay || snap == nil || !slices.Contains(branch.Tools, "memory") || len(selected) == 0 || len(selected) > 30 {
		return ctx
	}
	codes := run.feedbackCodes(selected)
	if len(codes) == 0 {
		return ctx
	}
	scope := "sector"
	if branch.trendStyle() {
		scope = "trend"
	} else if strings.Contains(branch.Name, "筹码") {
		scope = "chip"
	} else if strings.Contains(branch.Name, "接力") {
		scope = "relay"
	}
	return WithNativeFeedback(ctx, NativeFeedbackState{AsOf: run.Cutoff, Scope: scope, Store: store, RunID: run.ID, ModelID: branch.Model, AgentVersion: branch.Version, Targets: codes, Subjects: codes})
}

func (run sectorRun) feedbackCodes(selected []sectorBoardPick) []string {
	snap := run.snapshot()
	if snap == nil || run.Replay {
		return nil
	}
	var codes []string
	focused := slices.ContainsFunc(selected, func(p sectorBoardPick) bool { return len(p.Focus) > 0 })
	for _, pick := range selected {
		if focused {
			if len(pick.Focus) == 0 {
				continue
			}
			if _, err := run.focusedMembers(pick.BoardCode, pick.Focus); err != nil {
				return nil
			}
			codes = append(codes, pick.Focus...)
			continue
		}
		board, ok := run.Boards[pick.BoardCode]
		if !ok || !snap.Eligible[pick.BoardCode] {
			continue
		}
		for code := range board.Members {
			stock, ok := snap.Stocks[code]
			if !ok || stock.Code != code || stock.Ref == "" || (run.Daily != nil && stock.Ref != "market_bar:"+code+":"+run.Day) || (run.Live != nil && stock.Ref != "quote:"+code+":"+run.Anchor.Format(time.RFC3339Nano)) {
				continue
			}
			if board.Members[code] > 0 {
				codes = append(codes, code)
			}
		}
	}
	codes = slices.Compact(slices.Sorted(slices.Values(codes)))
	if len(codes) > 128 {
		return nil
	}
	return codes
}

var nativeSectorMemberColumns = []string{"code", "price", "change_pct", "volume", "volume_unit", "turnover", "streak", "high", "low", "ref"}
var nativeFinancialColumns = []string{"code", "report_period", "as_of_date", "ref", "verified", "gap", "revenue", "net_profit", "operating_cashflow", "parent_net_profit", "deducted_parent_profit", "roe", "gross_margin", "debt_ratio", "accounts_receivable", "inventory", "contract_liabilities", "reported_fcf", "cash_to_profit", "quarter_revenue", "quarter_net_profit"}

func nativeScalarRows(raw json.RawMessage, columns []string) (json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil || string(object["rows"]) == "null" {
		return raw, false
	}
	var original []map[string]json.RawMessage
	if json.Unmarshal(object["rows"], &original) != nil {
		return raw, false
	}
	rows := make([]map[string]json.RawMessage, len(original))
	for i, row := range original {
		if row == nil {
			return raw, false
		}
		rows[i] = make(map[string]json.RawMessage, len(columns))
		for _, column := range columns {
			rows[i][column] = row[column]
		}
	}
	object["rows"] = json.RawMessage(mustNativeJSON(rows))
	out, err := json.Marshal(object)
	if err != nil {
		return raw, false
	}
	return out, true
}

// Project only the fresh model-facing capture, after Invoke and EvidenceHook.
// The source response, history, and published radar rows are not rewritten.
func nativeSectorMembers(raw json.RawMessage) (json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil || object["board_code"] == nil || object["rows"] == nil {
		return raw, false
	}
	return nativeScalarRows(raw, nativeSectorMemberColumns)
}
