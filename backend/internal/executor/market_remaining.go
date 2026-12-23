package executor

import (
	"context"
	"database/sql"
	"math"
	"math/bits"
	"slices"
	"time"
)

type remainingStat struct {
	Code                   string          `json:"code"`
	Ref                    string          `json:"ref"`
	Slot                   string          `json:"slot_shanghai"`
	BaseClose              float64         `json:"base_close"`
	FirstDay               string          `json:"first_day,omitempty"`
	LastDay                string          `json:"last_day,omitempty"`
	TodayGiveback          bool            `json:"today_giveback"`
	TodayTurnoverDirection *string         `json:"today_turnover_direction"`
	TurnoverCovered        int             `json:"turnover_covered_n"`
	All                    remainingSample `json:"all"`
	Similar                remainingSample `json:"similar"`
	Structure              []marketBar     `json:"structure,omitempty"`
}

type remainingSample struct {
	N           int       `json:"n"`
	Break       int       `json:"break_low_n"`
	Low         []float64 `json:"low_pct,omitempty"`
	High        []float64 `json:"high_pct,omitempty"`
	Close       []float64 `json:"close_pct,omitempty"`
	LowP10      *float64  `json:"low_p10_pct,omitempty"`
	BreakMedian *float64  `json:"break_low_median_pct,omitempty"`
	broken      []float64
}

func (s *remainingSample) observe(base, low, high, close, priorLow float64) {
	s.N++
	drop := 100 * (low/base - 1)
	s.Low = append(s.Low, drop)
	s.High = append(s.High, 100*(high/base-1))
	s.Close = append(s.Close, 100*(close/base-1))
	if low < priorLow {
		s.Break++
		s.broken = append(s.broken, drop)
	}
}

func (s *remainingSample) finish() {
	if s.N == 0 {
		return
	}
	slices.Sort(s.Low)
	slices.Sort(s.High)
	slices.Sort(s.Close)
	p10 := statQuantile(s.Low, .1)
	s.LowP10 = &p10
	for _, v := range []*[]float64{&s.Low, &s.High, &s.Close} {
		*v = []float64{statQuantile(*v, .25), statQuantile(*v, .5), statQuantile(*v, .75)}
	}
	if s.Break > 0 {
		slices.Sort(s.broken)
		median := statQuantile(s.broken, .5)
		s.BreakMedian = &median
		s.broken = nil
	}
}

type remainingDay struct {
	Date                   string
	Age                    int
	Open, High, Low, Close float64
	Bars                   []marketBar
}

func remainingRange(bars []marketBar) (low, high, amount float64) {
	low = math.Inf(1)
	for _, b := range bars {
		low, high = min(low, *b.Low), max(high, *b.High)
		if !validIntervalAmount(b.Turnover) {
			amount = math.NaN()
		} else {
			amount += *b.Turnover
		}
	}
	return
}

func remainingHistory(ctx context.Context, db *sql.DB, f marketFacts) (map[string][]remainingDay, error) {
	// Rank open days before filtering incomplete sessions; never bridge a missing day for turnover.
	rows, err := db.QueryContext(ctx, `WITH days AS (
 SELECT trade_date AS bar_date,row_number() OVER (ORDER BY trade_date DESC) AS age
 FROM market_trading_day WHERE is_open AND trade_date<?::DATE AND fetched_at<=?)
 SELECT i.code,b.bar_date::VARCHAR,d.age,b.bar_time,b.fetched_at,b.open,b.high,b.low,b.close,b.turnover
 FROM market_bar b JOIN days d USING(bar_date) JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND b.freq='30m' AND coalesce(b.adjustment,'none') IN ('none','raw','')
 AND b.fetched_at BETWEEN b.bar_time AND ? AND (b.bar_time AT TIME ZONE 'Asia/Shanghai')::DATE=b.bar_date
 AND b.low>0 AND b.low<=b.open AND b.low<=b.close AND b.high>=b.open AND b.high>=b.close AND isfinite(b.high)
 QUALIFY row_number() OVER (PARTITION BY i.code,b.bar_date,b.bar_time ORDER BY b.fetched_at DESC,b.channel)=1
 ORDER BY i.code,b.bar_date,b.bar_time`, f.TradeDate, f.Cutoff, marketCore, f.Cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]remainingDay{}
	var day remainingDay
	var code string
	for rows.Next() {
		var b marketBar
		var age int
		if err := rows.Scan(&b.Code, &b.Date, &age, &b.At, &b.AvailableAt, &b.Open, &b.High, &b.Low, &b.Close, &b.Turnover); err != nil {
			return nil, err
		}
		if code != b.Code || day.Date != b.Date {
			code = b.Code
			day = remainingDay{Date: b.Date, Age: age}
		}
		if slot := dailySlot(b.At); slot == 0 || slot != 1<<len(day.Bars) {
			continue
		}
		b.Freq = "30m"
		day.Bars = append(day.Bars, b)
		if len(day.Bars) == len(dailySlots) {
			day.Open, day.Close = *day.Bars[0].Open, b.Close
			day.Low, day.High, _ = remainingRange(day.Bars)
			out[code] = append(out[code], day)
		}
	}
	return out, rows.Err()
}

func turnoverDirection(amount, prior float64) string {
	switch {
	case amount > prior:
		return "放额"
	case amount < prior:
		return "缩额"
	default:
		return "持平"
	}
}

func gaveBackHalf(open, high, close float64) bool {
	return high > open && high-close >= (high-open)/2
}

func remainingStats(ctx context.Context, db *sql.DB, f marketFacts) ([]remainingStat, error) {
	at := f.AsOf.In(marketTZ)
	if at.Format(time.DateOnly) != f.TradeDate || at.After(f.Cutoff) {
		return nil, nil
	}
	n := 0
	for _, slot := range dailySlots {
		if slot <= at.Format("15:04") {
			n++
		}
	}
	if n == 0 || n == len(dailySlots) {
		return nil, nil
	}
	history, err := remainingHistory(ctx, db, f)
	if err != nil {
		return nil, err
	}
	var out []remainingStat
	for _, code := range marketCore {
		today := make([]marketBar, n)
		for _, b := range f.Intraday {
			if b.Code != code || b.Freq != "30m" || b.Date != f.TradeDate || b.At.After(at) || b.At.In(marketTZ).Format(time.DateOnly) != f.TradeDate {
				continue
			}
			i := bits.TrailingZeros8(dailySlot(b.At))
			if i >= n || (b.AvailableAt != nil && (b.AvailableAt.Before(b.At) || b.AvailableAt.After(f.Cutoff))) {
				continue
			}
			if b.Open == nil || b.Low == nil || b.High == nil || !(*b.Low > 0 && *b.Low <= min(*b.Open, b.Close) && *b.High >= max(*b.Open, b.Close)) || math.IsInf(*b.High, 0) {
				continue
			}
			today[i] = b
		}
		if slices.ContainsFunc(today, func(b marketBar) bool { return b.Open == nil }) {
			continue
		}
		last := today[n-1]
		slot := dailySlots[n-1]
		_, high, _ := remainingRange(today)
		s := remainingStat{Code: code, Ref: "remaining_stats:" + code + ":" + f.TradeDate + ":" + slot,
			Slot: slot, BaseClose: last.Close, TodayGiveback: gaveBackHalf(*today[0].Open, high, last.Close)}
		if c := last.TurnoverComparison; c != nil && validIntervalAmount(&c.Today) && validIntervalAmount(&c.Previous) {
			dir := turnoverDirection(c.Today, c.Previous)
			s.TodayTurnoverDirection = &dir
		}
		days := history[code]
		if len(days) > 0 {
			s.FirstDay, s.LastDay = days[0].Date, days[len(days)-1].Date
			for _, q := range f.Indices {
				if q.Code == code && q.Close > 0 {
					s.Structure = remainingStructure(code, q.Close, days)
					break
				}
			}
		}
		var prev float64
		for i, d := range days {
			base := d.Bars[n-1].Close
			priorLow, peak, amount := remainingRange(d.Bars[:n])
			low, high, _ := remainingRange(d.Bars[n:])
			s.All.observe(base, low, high, d.Close, priorLow)
			if i > 0 && days[i-1].Age == d.Age+1 && validIntervalAmount(&prev) && validIntervalAmount(&amount) {
				s.TurnoverCovered++
				giveback := gaveBackHalf(d.Open, peak, base)
				if giveback == s.TodayGiveback && s.TodayTurnoverDirection != nil && turnoverDirection(amount, prev) == *s.TodayTurnoverDirection {
					s.Similar.observe(base, low, high, d.Close, priorLow)
				}
			}
			prev = amount
		}
		s.All.finish()
		s.Similar.finish()
		out = append(out, s)
	}
	return out, nil
}
