package executor

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"time"

	"hi-stock/backend/internal/llm"
)

// These columns are for comparison, not a substitute for the original price basis and target evidence.
func addSectorPriceStructure(row map[string]any, s sectorStock) {
	positive := func(v float64) any {
		if v > 0 && !math.IsInf(v, 0) {
			return v
		}
		return nil
	}
	row["high"], row["low"] = positive(s.High), positive(s.Low)
	row["prior_high"], row["resistance"] = nil, nil
	if s.PriorHigh != nil {
		row["prior_high"] = positive(*s.PriorHigh)
	}
	if s.Basis != "" && s.Evidence != "" && s.Resistance > s.Price {
		row["resistance"] = positive(s.Resistance)
	}
}

// codes comes from the completed branches, never from the model.
func sectorReviewEvidence(run sectorRun, codes []string) (llm.RegisteredTool, bool) {
	snap := run.snapshot()
	at := run.Anchor.In(marketTZ)
	if run.Replay || run.Attempt != 1 || len(codes) == 0 || snap == nil || run.Anchor.IsZero() || at.Format(time.DateOnly) != run.Day || !snap.AsOf.Equal(run.Anchor) || snap.CapturedAt.Before(run.Anchor) || snap.CapturedAt.After(run.Cutoff) || run.Cutoff.After(time.Now()) {
		return llm.RegisteredTool{}, false
	}
	kind, source, price := "quote", "hithink.sector_snapshot", "盘中最新价"
	if run.Phase == "postclose" && run.Daily != nil && run.Live == nil && at.Format(time.TimeOnly) == "15:00:00" && at.Nanosecond() == 0 {
		kind, source, price = "historical_bar", "local.market_bar", "收盘价"
	} else if run.Phase != "intraday" || run.Live == nil || run.Daily != nil {
		return llm.RegisteredTool{}, false
	}
	selected := slices.Clone(codes)
	slices.Sort(selected)
	rows := make([]map[string]any, 0, len(selected))
	for _, code := range slices.Compact(selected) {
		s, ok := snap.Stocks[code]
		ref := "market_bar:" + code + ":" + run.Day
		if run.Live != nil {
			ref = "quote:" + code + ":" + run.Anchor.Format(time.RFC3339Nano)
		}
		if !ok || code == "" || s.Code != code || s.Ref != ref || !(s.Price > 0) || math.IsInf(s.Price, 0) || math.IsNaN(s.Change) || math.IsInf(s.Change, 0) {
			return llm.RegisteredTool{}, false
		}
		row := map[string]any{"code": code, "price": s.Price, "change_pct": s.Change, "volume": s.Volume, "volume_unit": s.VolumeUnit, "turnover": s.Turnover}
		addSectorPriceStructure(row, s)
		rows = append(rows, row)
	}
	payload, err := json.Marshal(map[string]any{"rows": rows, "quote_at": run.Anchor})
	if err != nil || len(payload) > 240<<10 {
		return llm.RegisteredTool{}, false
	}
	const version = "sector-review.v1"
	return llm.RegisteredTool{Version: version, Kind: llm.ToolKindEvidence, FrozenProjection: true, NativeSource: true, Spec: llm.ToolSpec{Name: "read_review_quotes", Description: "仅将本轮已提名股票的冻结行情投影为计算表。price 为" + price + "，按 volume_unit 区分成交量单位；压力和前高不可混用，缺项不补零。", Parameters: marketObject(map[string]any{}, []string{}...)}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var args map[string]json.RawMessage
		if json.Unmarshal(raw, &args) != nil || args == nil || len(args) != 0 {
			return nil, llm.InvalidQuery
		}
		return llm.EvidenceResult{Payload: json.RawMessage(payload), AsOf: run.Anchor, AvailableAt: snap.CapturedAt, DataKind: kind, Source: source, DataVersion: version}, nil
	}}, true
}
