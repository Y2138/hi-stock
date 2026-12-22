package executor

import (
	"context"
	"database/sql"
	"math"
	"time"
)

type memberMove struct {
	Code   string  `json:"code"`
	Change float64 `json:"return_pct"`
}

type marketIndexMembers struct {
	IndexCode        string      `json:"index_code"`
	Ref              string      `json:"ref"`
	Known            int         `json:"known_members"`
	Comparable       int         `json:"comparable"`
	Rising           int         `json:"rising"`
	Falling          int         `json:"falling"`
	Unchanged        int         `json:"unchanged"`
	LargestRise      *memberMove `json:"largest_rise,omitempty"`
	LargestFall      *memberMove `json:"largest_fall,omitempty"`
	WeightsAvailable bool        `json:"weights_available"`
}

// Membership intervals are end-exclusive. The index membership table has no
// official weights. Extremes describe changes in the matched sample only.
func readIndexMembers(ctx context.Context, db *sql.DB, indices []marketBar, samples []breadthSample, day string, cutoff time.Time) ([]marketIndexMembers, error) {
	if len(indices) == 0 || len(samples) == 0 {
		return nil, nil
	}
	codes := make([]string, 0, len(indices))
	for _, i := range indices {
		codes = append(codes, i.Code)
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT i.code,s.id,s.code FROM market_board_membership m
	 JOIN market_instrument i ON i.id=m.board_instrument_id AND i.kind='index'
	 JOIN market_instrument s ON s.id=m.member_instrument_id AND s.kind='stock'
	 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND m.created_at<=? AND i.created_at<=? AND s.created_at<=?
	 AND m.effective_from<=?::DATE AND (m.effective_to IS NULL OR m.effective_to>?::DATE)
	 AND trim(s.code)<>'' ORDER BY i.code,s.code,s.id`, codes, cutoff, cutoff, cutoff, day, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changes := make(map[int64]float64, len(samples))
	for _, s := range samples {
		if s.Previous > 0 && s.Close > 0 && !s.AvailableAt.After(cutoff) {
			pct := 100 * (s.Close/s.Previous - 1)
			if !math.IsInf(pct, 0) && !math.IsNaN(pct) {
				changes[s.ID] = pct
			}
		}
	}
	var groups []marketIndexMembers
	for rows.Next() {
		var index, code string
		var id int64
		if err := rows.Scan(&index, &id, &code); err != nil {
			return nil, err
		}
		if len(groups) == 0 || groups[len(groups)-1].IndexCode != index {
			groups = append(groups, marketIndexMembers{IndexCode: index, Ref: "members:" + index + ":" + day})
		}
		g := &groups[len(groups)-1]
		g.Known++
		pct, ok := changes[id]
		if !ok {
			continue
		}
		g.Comparable++
		switch {
		case pct > 0:
			g.Rising++
			if g.LargestRise == nil || g.LargestRise.Change < pct {
				g.LargestRise = &memberMove{code, pct}
			}
		case pct < 0:
			g.Falling++
			if g.LargestFall == nil || g.LargestFall.Change > pct {
				g.LargestFall = &memberMove{code, pct}
			}
		default:
			g.Unchanged++
		}
	}
	return groups, rows.Err()
}
