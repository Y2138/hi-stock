package executor

import (
	"context"
	"encoding/json"
	"hi-stock/backend/internal/llm"
)

// Restrict the discovery projection before building it, not after serializing the market.
func (run sectorRun) peerTool() llm.RegisteredTool {
	const version = "sector-peers.v1"
	spec := llm.ToolSpec{Name: "read_sector_peers", Description: "按 board_code 比较一个授权板块的盘后同行。member_count 为本板有效成员总数，covered 为有合格行情的成员数。无正式成分引用；成交量按 volume_unit 分组。", Parameters: marketObject(map[string]any{"board_code": marketJSONType("string")}, "board_code")}
	return llm.RegisteredTool{Version: version, Kind: llm.ToolKindEvidence, FrozenProjection: true, NativeSource: true, Spec: spec, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req struct {
			Board string `json:"board_code"`
		}
		if decodeMarketSubmission(raw, &req) != nil || req.Board == "" {
			return nil, llm.InvalidQuery
		}
		board, ok := run.Boards[req.Board]
		if !ok || run.Daily == nil || !run.Daily.Eligible[req.Board] {
			return nil, llm.OutsideScope
		}
		members := 0
		for _, id := range board.Members {
			if id > 0 {
				members++
			}
		}
		if members == 0 {
			return nil, llm.NoQualifiedData
		}
		scoped := run
		scoped.Boards = map[string]sectorBoard{req.Board: board}
		out, err := scoped.discoveryRows(ctx, json.RawMessage(`{"universe":true}`))
		if err != nil {
			return nil, err
		}
		table := out.(discoveryTable)
		payload := map[string]any{"board_code": req.Board, "rows": table.rows, "covered": table.meta.Total, "member_count": members}
		if len(table.rows) > 240<<10 {
			return nil, llm.InvalidQuery
		}
		ev := run.discoveryEvidence(payload)
		ev.DataVersion = version
		return ev, nil
	}}
}
