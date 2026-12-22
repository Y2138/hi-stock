package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

// Only the strict index snapshot parser can supply these rows. Cache the actual
// source times and capture times separately; never turn a batch clock into a bar.
func (q *intradayQuotes) boardLunch(ctx context.Context, s *storage.Store, day string) {
	local := q.CapturedAt.In(marketTZ)
	end := time.Date(local.Year(), local.Month(), local.Day(), 11, 30, 0, 0, marketTZ)
	_, lunch, err := marketIntradayWindow(local, day)
	if err != nil || len(q.catalog) == 0 || local.Before(end) {
		return
	}
	const key = "hithink.board.1130.row.v1"
	if lunch && len(q.Boards) > 0 {
		raw, e := json.Marshal(q.Boards)
		if e == nil {
			hash := structureHash(raw)
			_, e = s.OLTP.Exec(ctx, `INSERT INTO intraday_fetch_cache(trade_date,dataset_key,scope_hash,as_of,fetched_at,expires_at,source_channel,row_count,payload_json,payload_sha256)
    SELECT ?,?,'active',?,?,?,'hithink',?,?,? WHERE NOT EXISTS (SELECT 1 FROM intraday_fetch_cache WHERE trade_date=? AND dataset_key=? AND payload_sha256=?)`, day, key, end.Format(time.RFC3339Nano), q.CapturedAt.Format(time.RFC3339Nano), end.Add(210*time.Minute).Format(time.RFC3339Nano), len(q.Boards), string(raw), hash, day, key, hash)
		}
		if e != nil {
			q.Gaps = append(q.Gaps, "11:30板块截面留存失败")
		}
		if len(q.Boards) == len(q.catalog) {
			return
		}
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT fetched_at,payload_json,payload_sha256 FROM intraday_fetch_cache WHERE trade_date=? AND dataset_key=? AND as_of=? ORDER BY id DESC`, day, key, end.Format(time.RFC3339Nano))
	if err != nil {
		q.Gaps = append(q.Gaps, "11:30板块截面读取失败")
		return
	}
	defer rows.Close()
	q.morning = map[string]datasource.BarRecord{}
	for rows.Next() {
		var stamp, raw, hash string
		if rows.Scan(&stamp, &raw, &hash) != nil || structureHash([]byte(raw)) != hash {
			continue
		}
		fetched, e := time.Parse(time.RFC3339Nano, stamp)
		if e != nil || fetched.Before(end) || !fetched.Before(end.Add(90*time.Minute)) || fetched.After(q.CapturedAt) {
			continue
		}
		var bars map[string]datasource.BarRecord
		if json.Unmarshal([]byte(raw), &bars) != nil {
			continue
		}
		for code, b := range bars {
			t, e := time.Parse(time.RFC3339Nano, b.BarTime)
			if _, ok := q.morning[code]; !ok && e == nil && t.Equal(end) && b.BarDate == day && b.Freq == "quote" && dailyOHLC(b) {
				q.morning[code] = b
			}
		}
	}
	if rows.Err() != nil {
		q.Gaps = append(q.Gaps, "11:30板块截面读取不完整")
	}
	matched := 0
	for _, board := range q.catalog {
		code := board.fact.Code
		b, ok := q.morning[code]
		if !ok {
			continue
		}
		if _, live := q.Boards[code]; !live && lunch {
			q.Boards[code] = b
			q.includeTime(end)
		} else if _, ok := q.lunchMove(code); ok {
			matched++
		}
	}
	if lunch {
		q.morning = nil
	} else if matched < len(q.Boards) {
		q.Gaps = append(q.Gaps, fmt.Sprintf("11:30板块截面与午后行情可比 %d/%d，缺项不推算午后涨跌", matched, len(q.Boards)))
	}
}

type boardLunchComparison struct {
	Comparable int              `json:"comparable"`
	Rising     int              `json:"rising"`
	Leaders    []boardLunchMove `json:"leaders"`
	Laggards   []boardLunchMove `json:"laggards"`
}

type boardLunchMove struct {
	Code   string  `json:"code"`
	Name   string  `json:"name"`
	Close  float64 `json:"close_1130"`
	At     string  `json:"current_at"`
	Change float64 `json:"return_since_1130_pct"`
}

func (q *intradayQuotes) lunchMove(code string) (boardLunchMove, bool) {
	am, ok := q.morning[code]
	pm, live := q.Boards[code]
	if !ok || !live || am.Close <= 0 || pm.Close <= 0 || am.BarDate != pm.BarDate || am.Adjustment != pm.Adjustment || am.Channel != pm.Channel {
		return boardLunchMove{}, false
	}
	return boardLunchMove{Code: code, Close: am.Close, At: pm.BarTime, Change: 100 * (pm.Close/am.Close - 1)}, true
}

func (q *intradayQuotes) compareLunch(boards []marketBoardFact) *boardLunchComparison {
	if len(q.morning) == 0 {
		return nil
	}
	var moves []boardLunchMove
	c := &boardLunchComparison{}
	for _, b := range boards {
		if move, ok := q.lunchMove(b.Code); ok {
			move.Name = b.Name
			moves = append(moves, move)
			if move.Change > 0 {
				c.Rising++
			}
		}
	}
	if len(moves) == 0 {
		return nil
	}
	slices.SortFunc(moves, func(a, b boardLunchMove) int {
		if a.Change > b.Change {
			return -1
		}
		if a.Change < b.Change {
			return 1
		}
		return strings.Compare(a.Code, b.Code)
	})
	c.Comparable = len(moves)
	c.Leaders = moves[:min(4, len(moves))]
	c.Laggards = moves[max(len(c.Leaders), len(moves)-4):]
	return c
}
