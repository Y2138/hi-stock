package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

type sectorBoard struct {
	ID      int64            `json:"id"`
	Name    string           `json:"name"`
	Kind    string           `json:"kind"`
	Members map[string]int64 `json:"members"`
}

func freezeSectorBoards(ctx context.Context, store *storage.Store, run sectorRun) (map[string]sectorBoard, error) {
	out := map[string]sectorBoard{}
	day := run.Anchor.Format(time.DateOnly)
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT i.code,COALESCE(i.name,i.code),b.instrument_id,b.board_type,COALESCE((SELECT s.id FROM market_concept c JOIN market_concept_snapshot s ON s.concept_id=c.id WHERE c.instrument_id=b.instrument_id AND julianday(s.available_at)<=julianday(?) AND (s.effective_date IS NULL OR s.effective_date<=?) ORDER BY julianday(s.available_at) DESC,s.id DESC LIMIT 1),0) FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active AND b.board_type IN ('industry','concept') AND (b.created_at IS NULL OR julianday(b.created_at)<=julianday(?)) ORDER BY i.code`, run.Cutoff.Format(time.RFC3339Nano), day, run.Cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]string{}
	concepts := map[int64]string{}
	for rows.Next() {
		var code string
		var b sectorBoard
		var snapshot int64
		if err := rows.Scan(&code, &b.Name, &b.ID, &b.Kind, &snapshot); err != nil {
			return nil, err
		}
		b.Members = map[string]int64{}
		out[code] = b
		if b.Kind == "industry" {
			byID[b.ID] = code
		} else if snapshot != 0 {
			concepts[snapshot] = code
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	marketRows, err := store.OLAP.DB.QueryContext(ctx, `SELECT m.board_instrument_id,i.code,i.id FROM market_board_membership m JOIN market_instrument i ON i.id=m.member_instrument_id WHERE m.effective_from<=CAST(? AS DATE) AND (m.effective_to IS NULL OR m.effective_to>CAST(? AS DATE)) AND m.created_at<=CAST(? AS TIMESTAMPTZ) UNION ALL SELECT -m.snapshot_id,i.code,i.id FROM market_concept_snapshot_member m JOIN market_instrument i ON i.id=m.member_instrument_id`, day, day, run.Cutoff)
	if err != nil {
		return nil, err
	}
	defer marketRows.Close()
	for marketRows.Next() {
		var id, member int64
		var code string
		if err := marketRows.Scan(&id, &code, &member); err != nil {
			return nil, err
		}
		board := byID[id]
		if id < 0 {
			board = concepts[-id]
		}
		if b, ok := out[board]; ok {
			b.Members[code] = member
		}
	}
	if err := marketRows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type sectorBar struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Close    float64  `json:"close"`
	Change   *float64 `json:"change_pct"`
	Volume   *float64 `json:"volume"`
	Turnover *float64 `json:"turnover"`
	Ref      string   `json:"ref"`
}

type sectorReadPayload struct {
	AsOf      string      `json:"as_of"`
	BoardCode string      `json:"board_code,omitempty"`
	Rows      []sectorBar `json:"rows"`
	Refs      []string    `json:"refs"`
	Gaps      []string    `json:"gaps"`
	Total     int         `json:"total"`
}

func sectorReadTools(store *storage.Store, run sectorRun, state *sectorState) []llm.RegisteredTool {
	if run.snapshot() != nil {
		return []llm.RegisteredTool{run.frozenMemberTool(state)}
	}
	return []llm.RegisteredTool{
		{Version: "v1", NativeSource: true, Spec: llm.ToolSpec{Name: "read_sector_boards", Description: "读取本次锚点行业/概念指数日线，按涨跌幅排序；使用 offset 翻页。", Parameters: sectorSchema(`{"type":"object","properties":{"kind":{"type":"string","enum":["industry","concept"]},"offset":{"type":"integer","minimum":0}},"additionalProperties":false}`)}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var arg struct {
				Kind   string `json:"kind"`
				Offset int    `json:"offset"`
			}
			if json.Unmarshal(raw, &arg) != nil || arg.Offset < 0 || (arg.Kind != "" && arg.Kind != "industry" && arg.Kind != "concept") {
				return nil, errors.New("SECTOR_ARGUMENT_INVALID")
			}
			ids, names := map[string]int64{}, map[string]string{}
			for code, b := range run.Boards {
				if arg.Kind == "" || arg.Kind == b.Kind {
					ids[code] = b.ID
					names[code] = b.Name
				}
			}
			return readSectorBars(ctx, store, run, ids, names, "", arg.Offset)
		}},
		{Version: "v1", NativeSource: true, Spec: llm.ToolSpec{Name: "read_board_members", Description: "读取冻结板块的 A 股成分与对应日线；按涨跌幅排序，offset 翻页。", Parameters: sectorSchema(`{"type":"object","properties":{"board_code":{"type":"string"},"offset":{"type":"integer","minimum":0}},"required":["board_code"],"additionalProperties":false}`)}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var arg struct {
				Board  string `json:"board_code"`
				Offset int    `json:"offset"`
			}
			if json.Unmarshal(raw, &arg) != nil || arg.Offset < 0 {
				return nil, errors.New("SECTOR_ARGUMENT_INVALID")
			}
			board, ok := run.Boards[arg.Board]
			if !ok {
				return nil, errors.New("BOARD_NOT_AUTHORIZED")
			}
			return readSectorBars(ctx, store, run, board.Members, nil, arg.Board, arg.Offset)
		}},
	}
}

func readSectorBars(ctx context.Context, store *storage.Store, run sectorRun, ids map[string]int64, names map[string]string, board string, offset int) (llm.EvidenceResult, error) {
	out := sectorReadPayload{AsOf: run.Anchor.Format(time.RFC3339), BoardCode: board, Rows: []sectorBar{}, Refs: []string{}, Gaps: []string{}, Total: len(ids)}
	day := run.Anchor.Format(time.DateOnly)
	byID := map[int64]string{}
	for code, id := range ids {
		byID[id] = code
	}
	raw, _ := json.Marshal(append([]int64{}, slices.Collect(maps.Keys(byID))...))
	rows, err := store.OLAP.DB.QueryContext(ctx, `WITH picked AS (SELECT UNNEST(CAST(? AS BIGINT[])) AS id), market AS (SELECT b.* FROM market_bar b JOIN picked p ON p.id=b.instrument_id WHERE b.freq='day' AND b.bar_date=CAST(? AS DATE) AND b.close>0 AND b.fetched_at<=CAST(? AS TIMESTAMPTZ) QUALIFY ROW_NUMBER() OVER(PARTITION BY b.instrument_id ORDER BY b.fetched_at DESC,b.channel,b.adjustment,b.close,b.prev_close,b.volume,b.turnover)=1) SELECT m.instrument_id,COALESCE(i.name,''),m.close,CASE WHEN m.prev_close>0 THEN 100*(m.close/m.prev_close-1) END,m.volume,m.turnover,m.fetched_at FROM market m LEFT JOIN market_instrument i ON i.id=m.instrument_id ORDER BY 4 DESC NULLS LAST,m.instrument_id`, string(raw), day, run.Cutoff)
	if err != nil {
		return llm.EvidenceResult{}, err
	}
	defer rows.Close()
	var latest time.Time
	dataCount, missingChange := 0, 0
	for rows.Next() {
		var id int64
		var bar sectorBar
		var available time.Time
		var chg, vol, turn sql.NullFloat64
		if err := rows.Scan(&id, &bar.Name, &bar.Close, &chg, &vol, &turn, &available); err != nil {
			return llm.EvidenceResult{}, err
		}
		if !chg.Valid {
			missingChange++
		}
		dataCount++
		if dataCount <= offset || len(out.Rows) >= 30 {
			continue
		}
		bar.Code = byID[id]
		if n := names[bar.Code]; n != "" {
			bar.Name = n
		}
		if chg.Valid {
			bar.Change = &chg.Float64
		}
		if vol.Valid {
			bar.Volume = &vol.Float64
		}
		if turn.Valid {
			bar.Turnover = &turn.Float64
		}
		bar.Ref = "sector:" + bar.Code + ":" + day
		if board != "" {
			bar.Ref = "market_bar:" + bar.Code + ":" + day
		}
		out.Refs = append(out.Refs, bar.Ref)
		out.Rows = append(out.Rows, bar)
		if available.After(latest) {
			latest = available
		}
	}
	if err := rows.Err(); err != nil {
		return llm.EvidenceResult{}, err
	}
	if len(ids) > dataCount {
		out.Gaps = append(out.Gaps, fmt.Sprintf("%s 日线缺 %d/%d 项；未用前值补齐", day, len(ids)-dataCount, len(ids)))
	}
	if missingChange > 0 {
		out.Gaps = append(out.Gaps, fmt.Sprintf("缺前收，%d 项涨跌幅不可计算", missingChange))
	}
	if latest.IsZero() {
		latest = run.Cutoff
		out.Gaps = append(out.Gaps, "本页无可用日线证据")
	}
	return llm.EvidenceResult{Payload: out, AsOf: run.Anchor, AvailableAt: latest, DataKind: "historical_bar", Source: "local.market_bar", DataVersion: "sector-day.v1", Gaps: out.Gaps}, nil
}
