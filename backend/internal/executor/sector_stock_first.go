package executor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/llm"
)

type sectorDiscoveryRow struct {
	Code, BoardCodes, VolumeUnit string
	Price, Change                float64
	Volume, Turnover             *float64
	Streak                       int
}

func (r sectorDiscoveryRow) field(name string) (float64, bool) {
	switch name {
	case "change_pct":
		return r.Change, true
	case "turnover":
		if r.Turnover != nil {
			return *r.Turnover, true
		}
	case "volume":
		if r.Volume != nil {
			return *r.Volume, true
		}
	default:
		return float64(r.Streak), r.Streak > 0
	}
	return 0, false
}

func (run sectorRun) discoveryAllowed() bool {
	if run.Replay || (run.Attempt != 1 && run.RetryBranch == "") || !run.requiresSectorPlan() || run.Live != nil {
		return false
	}
	at := run.Anchor.In(marketTZ)
	return at.Format(time.DateOnly) == run.Day && at.Format(time.TimeOnly) == "15:00:00" && at.Nanosecond() == 0 && run.Daily.AsOf.Equal(at) && !run.Daily.CapturedAt.Before(at) && !run.Daily.CapturedAt.After(run.Cutoff) && !run.Cutoff.After(time.Now())
}

// Focus is a lookup hint, not evidence. Check membership again on every read.
func (run sectorRun) focusedMembers(board string, codes []string) ([]sectorStock, error) {
	if !run.discoveryAllowed() || !run.Daily.Eligible[board] {
		return nil, llm.OutsideScope
	}
	if len(codes) == 0 || len(codes) > 10 {
		return nil, llm.InvalidQuery
	}
	rows := make([]sectorStock, 0, len(codes))
	for i, code := range codes {
		if code == "" || strings.TrimSpace(code) != code || slices.Contains(codes[:i], code) {
			return nil, llm.InvalidQuery
		}
		s, ok := run.Daily.Stocks[code]
		if !ok || run.Boards[board].Members[code] <= 0 || s.Code != code || s.Ref != "market_bar:"+code+":"+run.Day || !(s.Price > 0) || math.IsInf(s.Price, 0) {
			return nil, llm.OutsideScope
		}
		rows = append(rows, s)
	}
	return rows, nil
}

// Read only the daily capture; alphabetical screening is not submission evidence.
func (run sectorRun) stockFirstTool(branchCtx context.Context, opts *llm.LoopOptions) llm.RegisteredTool {
	spec := llm.ToolSpec{Name: "discover_sector_stocks", Description: "按需探索已授权板块中冻结的盘后个股，不要求已选板块，不是正式候选提交或成交依据。codes可选，最多10个精确代码；传入codes时额外返回冻结日线的high、low、prior_high、resistance标量列；只透传已有值，缺失返回null，不补零。order_by默认code，可按change_pct/turnover/volume/streak/code排序，descending控制方向（code默认升序，其余默认降序）。数值缺值始终在最后（streak为0视为null），同值按code升序；offset从0起，每页最多30只。仅返回授权股票代码、收盘价、涨跌幅、成交量与volume_unit、成交额、连板数（0为null）及所属已授权板块代码。"}
	spec.Parameters = marketObject(map[string]any{"codes": marketArray(marketJSONType("string")), "order_by": marketEnum("change_pct", "turnover", "volume", "streak", "code"), "descending": marketJSONType("boolean"), "offset": marketJSONType("integer")})
	// Never persist or send the whole input through the evidence JSON channel.
	// A cache hit must match the same deterministic frozen projection, too.
	universe := sync.OnceValues(func() (discoveryTable, error) {
		out, err := run.discoveryRows(branchCtx, json.RawMessage(`{"universe":true}`))
		if err != nil {
			return discoveryTable{}, err
		}
		return out.(discoveryTable), nil
	})
	invoke := opts.Invoke
	opts.Invoke = func(ctx context.Context, tool llm.RegisteredTool, args json.RawMessage) (any, error) {
		out, err := invoke(ctx, tool, args)
		if err != nil || tool.Spec.Name != spec.Name {
			return out, err
		}
		var req struct {
			Universe bool `json:"universe"`
		}
		if json.Unmarshal(args, &req) != nil {
			return nil, llm.InvalidQuery
		}
		if !req.Universe {
			return out, nil
		}
		if !slices.Contains(opts.PlanResearchTools, "analyze_native") || decodeMarketSubmission(args, &req) != nil {
			return nil, llm.InvalidQuery
		}
		var meta discoveryManifest
		if decodeMarketSubmission(mustNativeJSON(out), &meta) != nil || meta.Digest == "" {
			return nil, llm.OutsideScope
		}
		table, err := universe()
		if err != nil || table.meta != meta {
			return nil, llm.OutsideScope
		}
		return table, nil
	}
	return llm.RegisteredTool{Version: "sector-discovery.v3", Kind: llm.ToolKindEvidence, FrozenProjection: true, NativeSource: true, Spec: spec, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req struct {
			Universe bool `json:"universe"`
		}
		if json.Unmarshal(raw, &req) != nil {
			return nil, llm.InvalidQuery
		}
		if !req.Universe {
			return run.discoveryRows(ctx, raw)
		}
		if !slices.Contains(opts.PlanResearchTools, "analyze_native") || decodeMarketSubmission(raw, &req) != nil {
			return nil, llm.InvalidQuery
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, err := universe()
		if err != nil {
			return nil, err
		}
		return run.discoveryEvidence(table.meta), nil
	}}
}

type discoveryManifest struct {
	Total  int    `json:"total"`
	Digest string `json:"digest"`
}
type discoveryTable struct {
	meta discoveryManifest
	rows json.RawMessage
}

func (run sectorRun) discoveryEvidence(payload any) llm.EvidenceResult {
	return llm.EvidenceResult{Payload: payload, AsOf: run.Daily.AsOf, AvailableAt: run.Daily.CapturedAt, DataKind: "historical_bar", Source: "frozen.sector_daily", DataVersion: "sector-discovery.v3"}
}

func (run sectorRun) discoveryRows(ctx context.Context, raw json.RawMessage) (any, error) {
	var req struct {
		Universe   bool     `json:"universe"`
		Codes      []string `json:"codes"`
		OrderBy    *string  `json:"order_by"`
		Descending *bool    `json:"descending"`
		Offset     *int     `json:"offset"`
	}
	field, offset := "code", 0
	fields := []string{"change_pct", "turnover", "volume", "streak", "code"}
	if decodeMarketSubmission(raw, &req) != nil || len(req.Codes) > 10 || req.Offset != nil && *req.Offset < 0 || req.OrderBy != nil && !slices.Contains(fields, *req.OrderBy) {
		return nil, llm.InvalidQuery
	}
	if req.OrderBy != nil {
		field = *req.OrderBy
	}
	if req.Offset != nil {
		offset = *req.Offset
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap := run.Daily
	if !run.discoveryAllowed() {
		return nil, llm.OutsideScope
	}
	boards := map[string][]string{}
	for code, board := range run.Boards {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !snap.Eligible[code] {
			continue
		}
		for stock, id := range board.Members {
			if id > 0 {
				boards[stock] = append(boards[stock], code)
			}
		}
	}
	known := func(code string) bool { return len(boards[code]) > 0 }
	selected := map[string]bool{}
	for _, code := range req.Codes {
		if !known(code) && known(strings.TrimSpace(code)) || selected[code] {
			return nil, llm.InvalidQuery
		}
		if !known(code) {
			return nil, llm.OutsideScope
		}
		selected[code] = true
	}
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	rows := []sectorDiscoveryRow{}
	for code, bs := range boards {
		if len(selected) > 0 && !selected[code] {
			continue
		}
		s, ok := snap.Stocks[code]
		if !ok || s.Code != code || s.Ref != "market_bar:"+code+":"+run.Day || !(s.Price > 0) || !finite(s.Price) || !finite(s.Change) || s.Streak < 0 || s.Turnover != nil && !finite(*s.Turnover) || s.Volume != nil && !finite(*s.Volume) {
			continue
		}
		slices.Sort(bs)
		rows = append(rows, sectorDiscoveryRow{Code: code, Price: s.Price, Change: s.Change, Volume: s.Volume, Turnover: s.Turnover, VolumeUnit: s.VolumeUnit, Streak: s.Streak, BoardCodes: strings.Join(slices.Compact(bs), ",")})
	}
	desc := field != "code"
	if req.Descending != nil {
		desc = *req.Descending
	}
	slices.SortFunc(rows, func(a, b sectorDiscoveryRow) int {
		n := cmp.Compare(a.Code, b.Code)
		if field != "code" {
			x, xok := a.field(field)
			y, yok := b.field(field)
			if xok != yok {
				if xok {
					return -1
				}
				return 1
			}
			if x == y {
				return n
			}
			n = cmp.Compare(x, y)
		}
		if desc {
			return -n
		}
		return n
	})
	total, start := len(rows), min(offset, len(rows))
	end := start + min(30, total-start)
	if req.Universe {
		end = total
	}
	paged := make([]map[string]any, 0, end-start)
	for _, r := range rows[start:end] {
		var streak any
		if r.Streak > 0 {
			streak = r.Streak
		}
		row := map[string]any{"code": r.Code, "price": r.Price, "change_pct": r.Change, "volume": r.Volume, "volume_unit": r.VolumeUnit, "turnover": r.Turnover, "streak": streak, "board_codes": r.BoardCodes}
		if len(selected) > 0 {
			addSectorPriceStructure(row, snap.Stocks[r.Code])
		}
		paged = append(paged, row)
	}
	if req.Universe {
		if total == 0 {
			return nil, llm.NoQualifiedData
		}
		raw, err := json.Marshal(paged)
		if err != nil {
			return nil, err
		}
		return discoveryTable{discoveryManifest{total, fmt.Sprintf("%x", sha256.Sum256(raw))}, raw}, nil
	}
	return run.discoveryEvidence(map[string]any{"rows": paged, "total": total, "offset": offset}), nil
}
