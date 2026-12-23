package executor

import (
	"context"
	"encoding/json"
	"time"

	"hi-stock/backend/internal/storage"
)

// Close percentages use yesterday's close. Low only covers observed whole bars;
// the original scenario carries the trigger text, not a mechanical verdict.
type intradayReviewRow struct {
	Ref         string         `json:"ref"`
	IndexCode   string         `json:"index_code"`
	RunID       int64          `json:"run_id"`
	PublishedAt time.Time      `json:"published_at"`
	Trend       string         `json:"trend_summary"`
	Outlook     string         `json:"outlook,omitempty"`
	Main        marketScenario `json:"main_scenario"`
	Forecast    *closeForecast `json:"close_forecast"`
	Actual      *float64       `json:"actual_close_pct"`
	Position    string         `json:"close_vs_range,omitempty"`
	Low         *float64       `json:"observed_low_30m"`
	Covered     int            `json:"covered_30m"`
	Expected    int            `json:"expected_30m"`
	LowPct      *float64       `json:"low_vs_publication_pct,omitempty"`
}

func intradayReview(ctx context.Context, s *storage.Store, f marketFacts) []intradayReviewRow {
	day, err := time.ParseInLocation(time.DateOnly, f.TradeDate, marketTZ)
	closeAt := day.Add(15 * time.Hour)
	if err != nil || f.Cutoff.Before(closeAt) || f.AsOf.Before(closeAt) {
		return nil
	}
	priors, err := readIntradayPriors(ctx, s, f.TradeDate, closeAt)
	if err != nil || len(priors) == 0 {
		return nil
	}
	var ends []time.Time
	for _, slot := range dailySlots {
		end, _ := time.ParseInLocation("2006-01-02 15:04", f.TradeDate+" "+slot, marketTZ)
		ends = append(ends, end)
	}
	bars := map[string]map[time.Time]marketBar{}
	for _, b := range f.Intraday {
		if b.Freq == "30m" && b.Date == f.TradeDate && dailySlot(b.At) != 0 {
			if bars[b.Code] == nil {
				bars[b.Code] = map[time.Time]marketBar{}
			}
			bars[b.Code][b.At.In(marketTZ)] = b
		}
	}
	var out []intradayReviewRow
	for _, p := range priors {
		var indices []marketConclusion
		if json.Unmarshal(p.Indices, &indices) != nil {
			continue
		}
		for _, c := range indices {
			r := intradayReviewRow{Ref: p.Ref + ":" + c.IndexCode, IndexCode: c.IndexCode, RunID: p.RunID, PublishedAt: p.PublishedAt, Trend: c.TrendSummary, Forecast: c.Forecast}
			if c.Judgement != nil {
				r.Outlook = c.Judgement.Outlook
			}
			for _, sc := range c.Scenarios {
				if r.Main.Probability == nil || *sc.Probability > *r.Main.Probability {
					r.Main = sc
				}
			}
			for _, b := range f.Indices {
				if b.Code == c.IndexCode && b.Date == f.TradeDate && b.At.Equal(closeAt) {
					r.Actual = b.Return
				}
			}
			if q := r.Forecast; r.Actual != nil && q != nil && q.Low != nil && q.High != nil && *q.Low <= *q.High {
				switch {
				case *r.Actual < *q.Low-1e-9:
					r.Position = "低于"
				case *r.Actual > *q.High+1e-9:
					r.Position = "高于"
				default:
					r.Position = "区间内"
				}
			}
			for _, end := range ends {
				if end.Add(-30 * time.Minute).Before(p.PublishedAt) {
					continue
				}
				r.Expected++
				b := bars[c.IndexCode][end]
				if b.Low != nil && *b.Low > 0 && *b.Low <= b.Close {
					r.Covered++
					if r.Low == nil || *b.Low < *r.Low {
						r.Low = b.Low
					}
				}
			}
			if anchor := bars[c.IndexCode][p.PublishedAt.In(marketTZ)].Close; anchor > 0 && r.Low != nil {
				pct := 100 * (*r.Low/anchor - 1)
				r.LowPct = &pct
			}
			out = append(out, r)
		}
	}
	return out
}
