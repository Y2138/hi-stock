package executor

import (
	"context"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
	"math"
)

// The predicate sees only the first two completed bars. The closing bar is
// the outcome, never a condition (especially not full-day turnover or high).
type hypothesisResult struct {
	Ref             string   `json:"ref"`
	Eligible        int      `json:"eligible"`
	Matches         int      `json:"matches"`
	MissingOutcome  int      `json:"missing_outcome"`
	Negative        int      `json:"negative"`
	Mean            *float64 `json:"mean_return_pct,omitempty"`
	Counterexamples []string `json:"counterexamples,omitempty"`
}

func loadHypothesis(ctx context.Context, s *storage.Store, f *marketFacts) error {
	rows, err := s.OLAP.DB.QueryContext(ctx, `WITH bars AS (
 SELECT i.code,b.bar_date, strftime(b.bar_time AT TIME ZONE 'Asia/Shanghai','%H:%M') slot,b.high,b.close,b.turnover
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND b.freq='30m' AND b.bar_date BETWEEN ?::DATE-INTERVAL 180 DAY AND ?::DATE-INTERVAL 1 DAY
 AND b.fetched_at<=? AND b.bar_time<=b.fetched_at AND (b.bar_time AT TIME ZONE 'Asia/Shanghai')::DATE=b.bar_date
 AND coalesce(b.adjustment,'none') IN ('none','raw','')
 QUALIFY row_number() OVER(PARTITION BY i.code,b.bar_date,b.bar_time ORDER BY b.fetched_at DESC,b.channel,b.close,b.high,b.turnover)=1)
 SELECT a.code,a.bar_date::VARCHAR,a.high,b.high,b.close,a.turnover,b.turnover,c.close FROM bars a JOIN bars b USING(code,bar_date) LEFT JOIN bars c ON c.code=a.code AND c.bar_date=a.bar_date AND c.slot='15:00'
 WHERE a.slot='10:00' AND b.slot='10:30' AND a.high>0 AND b.high>=b.close AND b.close>0 AND a.turnover>0 AND b.turnover>0 AND isfinite(a.high) AND isfinite(b.high) AND isfinite(a.turnover) AND isfinite(b.turnover) ORDER BY a.bar_date DESC`, marketCore, f.TradeDate, f.TradeDate, f.Cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := map[string]hypothesisResult{}
	for rows.Next() {
		var code, date string
		var first, second, price, v1, v2 float64
		var close *float64
		if err = rows.Scan(&code, &date, &first, &second, &price, &v1, &v2, &close); err != nil {
			return err
		}
		h := out[code]
		h.Ref = "hypothesis:morning_fade:" + code + ":" + f.TradeDate
		h.observe(date, first, second, price, v1, v2, close)
		out[code] = h
	}
	if err = rows.Err(); err != nil {
		return err
	}
	f.Hypothesis = out
	return nil
}

func (h *hypothesisResult) observe(day string, high1, high2, price, v1, v2 float64, close *float64) {
	h.Eligible++
	if high2 > high1 || v2 >= v1 {
		return
	}
	h.Matches++
	if close == nil || !(*close > 0) || math.IsInf(*close, 0) {
		h.MissingOutcome++
		return
	}
	ret := 100 * (*close/price - 1)
	if ret < 0 {
		h.Negative++
	} else if len(h.Counterexamples) < 3 {
		h.Counterexamples = append(h.Counterexamples, day)
	}
	if h.Mean == nil {
		h.Mean = new(float64)
	}
	*h.Mean += (ret - *h.Mean) / float64(h.Matches-h.MissingOutcome)
}

func hypothesisTool(f marketFacts) llm.RegisteredTool {
	return marketResearchTool(f, "validate_hypothesis", "morning_fade：指定核心指数 code，过去180自然日10:30前第二段未创新高且成交额较首段下降，观察10:30至收盘收益。历史重建，不代表实时可得或稳定胜率。", []string{"morning_fade"}, func(_, code string) researchAnswer {
		h, ok := f.Hypothesis[code]
		if !ok {
			return researchAnswer{Gaps: []string{"该指数无合格历史样本"}}
		}
		a := researchAnswer{Rows: h, Refs: []string{h.Ref}, Gaps: []string{"仅历史重建，不证明因果或样本外有效"}}
		if h.Matches-h.MissingOutcome < 20 {
			a.Gaps = append(a.Gaps, "有效匹配不足20次，不推断胜率")
		}
		return a
	})
}
