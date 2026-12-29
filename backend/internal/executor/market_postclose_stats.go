package executor

import (
	"cmp"
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
)

type postcloseStat struct {
	Code             string             `json:"code"`
	Ref              string             `json:"ref"`
	FirstDay         string             `json:"first_day"`
	Eligible         int                `json:"eligible_days"`
	MissingOutcome   int                `json:"missing_outcome"`
	TodayMatches     *bool              `json:"today_matches"`
	TodayNoRebound   *bool              `json:"today_no_rebound"`
	TodayVolumeRatio *float64           `json:"today_volume_ratio"`
	Range            map[string]float64 `json:"range_20d"`
	Structure        []structurePrice   `json:"structure"`
	Similar          nextDayStats       `json:"similar_days"`
	Proxy            nextDayStats       `json:"bottom10_proxy"`
	TailCovered      int                `json:"tail_covered"`
	NoRebound        nextDayStats       `json:"no_rebound"`
	NoReboundDates   []string           `json:"no_rebound_dates,omitempty"`
}

type structurePrice struct {
	Kind   string  `json:"kind"`
	Price  float64 `json:"price"`
	Ref    string  `json:"ref"`
	Volume float64 `json:"volume_shares,omitempty"`
}

type nextDayStats struct {
	N            int      `json:"n"`
	Break        int      `json:"break_low_n"`
	BreakPct     *float64 `json:"break_low_pct,omitempty"`
	LowMedian    *float64 `json:"next_low_median_pct,omitempty"`
	LowP25       *float64 `json:"next_low_p25_pct,omitempty"`
	CloseMedian  *float64 `json:"next_close_median_pct,omitempty"`
	Up           int      `json:"next_close_up_n"`
	LowDown2     int      `json:"next_low_down_2_n"`
	CloseDown2   int      `json:"next_close_down_2_n"`
	lows, closes []float64
}

func (s *nextDayStats) observe(day, next postcloseDay) {
	s.N++
	if *next.Low < *day.Low {
		s.Break++
	}
	if next.Close > day.Close {
		s.Up++
	}
	if *next.Low <= day.Close*0.98+1e-9 {
		s.LowDown2++
	}
	if next.Close <= day.Close*0.98+1e-9 {
		s.CloseDown2++
	}
	s.lows = append(s.lows, 100*(*next.Low/day.Close-1))
	s.closes = append(s.closes, 100*(next.Close/day.Close-1))
}

func statRound(v float64) float64 { return math.Round(v*100) / 100 }

// Linear interpolation, matching DuckDB quantile_cont. Input is nonempty and sorted.
func statQuantile(values []float64, p float64) float64 {
	at := float64(len(values)-1) * p
	i := int(at)
	return statRound(values[i] + (at-float64(i))*(values[int(math.Ceil(at))]-values[i]))
}

func (s *nextDayStats) finish() {
	if s.N == 0 {
		return
	}
	slices.Sort(s.lows)
	slices.Sort(s.closes)
	pct, low, p25, close := statRound(100*float64(s.Break)/float64(s.N)), statQuantile(s.lows, .5), statQuantile(s.lows, .25), statQuantile(s.closes, .5)
	s.BreakPct, s.LowMedian, s.LowP25, s.CloseMedian = &pct, &low, &p25, &close
	s.lows, s.closes = nil, nil
}

type postcloseDay struct {
	marketBar
	age       int
	volume    float64
	noRebound *bool
}

// Age is the exchange calendar rank, not the position in a filtered slice.
type marketStudyDay struct {
	marketBar
	Age int `json:"session_age"`
}

func loadPostcloseStats(ctx context.Context, db *sql.DB, f *marketFacts) error {
	// Rank the calendar before joining prices: a missing bar must not turn T+2 into T+1.
	rows, err := db.QueryContext(ctx, `WITH days AS (
 SELECT trade_date AS bar_date, row_number() OVER (ORDER BY trade_date DESC)-1 AS age FROM market_trading_day
 WHERE is_open AND trade_date BETWEEN '2022-12-01' AND ?::DATE AND fetched_at<=?
 ), bars AS (
 SELECT i.code,coalesce(i.name,i.code) AS name,d.age,b.bar_date,b.freq,b.open,b.high,b.low,b.close,b.fetched_at,b.turnover,
 CASE WHEN b.volume_unit='股' AND isfinite(b.volume) AND b.volume>0 THEN b.volume ELSE 0 END AS volume
 FROM market_bar b JOIN days d USING(bar_date) JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND coalesce(b.adjustment,'none') IN ('none','raw','')
 AND b.fetched_at<=? AND b.fetched_at>=((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND (b.bar_time AT TIME ZONE 'Asia/Shanghai') BETWEEN b.bar_date::TIMESTAMP AND b.bar_date + INTERVAL 15 HOUR
 AND (b.freq='day' OR (b.freq='30m' AND (b.bar_time AT TIME ZONE 'Asia/Shanghai')=b.bar_date+INTERVAL 15 HOUR))
 AND isfinite(b.close) AND b.close>0
 QUALIFY row_number() OVER (PARTITION BY i.code,b.freq,b.bar_date ORDER BY b.fetched_at DESC,b.bar_time DESC,b.channel)=1)
 SELECT a.code,a.name,a.age,a.bar_date::VARCHAR,(a.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai',a.fetched_at,
 a.high,a.low,a.close,a.volume,CASE WHEN isfinite(a.open) THEN a.open END,CASE WHEN isfinite(a.turnover) THEN a.turnover END,
 CASE WHEN t.low>0 AND t.low<=t.close AND t.low<=t.open AND isfinite(t.open) AND abs(t.close-a.close)<=0.010000001 AND a.high>a.low
 THEN t.close<=t.open AND abs(t.low-a.low)<=0.010000001 AND a.close-a.low<=(a.high-a.low)*0.1+1e-9 END
 FROM bars a LEFT JOIN bars t ON a.code=t.code AND a.age=t.age AND t.freq='30m'
 WHERE a.freq='day' AND a.low>0 AND a.low<=a.close AND a.high>=a.close AND isfinite(a.high) ORDER BY a.code,a.age`, f.TradeDate, f.Cutoff, marketCore, f.Cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	byCode := map[string][]postcloseDay{}
	for rows.Next() {
		var b postcloseDay
		if err := rows.Scan(&b.Code, &b.Name, &b.age, &b.Date, &b.At, &b.AvailableAt, &b.High, &b.Low, &b.Close, &b.volume, &b.Open, &b.Turnover, &b.noRebound); err != nil {
			return err
		}
		b.Freq = "day"
		b.Ref = "market_bar:" + b.Code + ":" + b.Date
		byCode[b.Code] = append(byCode[b.Code], b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, code := range marketCore {
		days := byCode[code]
		if len(days) == 0 || days[0].Date != f.TradeDate {
			f.Gaps = append(f.Gaps, code+" 缺盘后统计基准日线")
			continue
		}
		stat := postcloseSummary(days)
		for i, d := range days[1:] {
			if d.age > 250 {
				break
			}
			if d.age < 1 || d.Date >= f.TradeDate {
				continue
			}
			bar := d.marketBar
			// Only use the immediately preceding exchange session for prev_close.
			if i+2 < len(days) && days[i+2].age == d.age+1 {
				prev := days[i+2].Close
				bar.PrevClose = &prev
			}
			f.StudyDays = append(f.StudyDays, marketStudyDay{marketBar: bar, Age: d.age})
		}
		stat.addStructure(f, days)
		f.PostcloseStats = append(f.PostcloseStats, stat)
	}
	slices.SortStableFunc(f.History, func(a, b marketBar) int { return strings.Compare(b.Date, a.Date) })
	return nil
}

func postcloseSummary(days []postcloseDay) postcloseStat {
	today := days[0]
	s := postcloseStat{Code: today.Code, Ref: "postclose_stats:" + today.Code + ":" + today.Date, TodayNoRebound: today.noRebound, Range: map[string]float64{"n": 0}}
	var pct, points []float64
	var sum float64
	for i, d := range days {
		if d.Date >= "2023-01-01" {
			s.FirstDay = d.Date
		}
		if i+1 == len(days) || days[i+1].age != d.age+1 {
			continue
		}
		prev := days[i+1]
		width := *d.High - *d.Low
		if d.age < 20 {
			v := 100 * width / prev.Close
			sum += v
			pct = append(pct, v)
			points = append(points, width)
		}
		if d.Date < "2023-01-01" || d.volume == 0 || prev.volume == 0 || width == 0 {
			continue
		}
		match := d.Close <= prev.Close*.97+1e-9 && d.volume > prev.volume && d.Close-*d.Low <= width*.2+1e-9
		if i == 0 {
			ratio := d.volume / prev.volume
			s.TodayVolumeRatio = &ratio
			s.TodayMatches = &match
			continue
		}
		s.Eligible++
		if !match {
			continue
		}
		next := days[i-1]
		if next.age != d.age-1 {
			s.MissingOutcome++
			continue
		}
		s.Similar.observe(d, next)
		if d.Close-*d.Low <= width*.1+1e-9 {
			s.Proxy.observe(d, next)
		}
		if d.noRebound != nil {
			s.TailCovered++
			if *d.noRebound {
				s.NoRebound.observe(d, next)
				s.NoReboundDates = append(s.NoReboundDates, d.Date)
			}
		}
	}
	if n := len(pct); n > 0 {
		slices.Sort(pct)
		slices.Sort(points)
		s.Range = map[string]float64{"n": float64(n), "mean_pct": statRound(sum / float64(n)), "median_pct": statQuantile(pct, .5), "p75_pct": statQuantile(pct, .75), "max_pct": statRound(pct[n-1]), "median_points": statQuantile(points, .5)}
	}
	s.Similar.finish()
	s.Proxy.finish()
	s.NoRebound.finish()
	return s
}

func (s *postcloseStat) addStructure(f *marketFacts, days []postcloseDay) {
	close := days[0].Close
	var lows []postcloseDay
	var high, peak postcloseDay
	for _, d := range days[1:] {
		if d.age > 60 {
			break
		}
		if *d.Low < close {
			lows = append(lows, d)
		}
		if *d.High > close && (high.High == nil || *d.High < *high.High) {
			high = d
		}
		if d.volume > peak.volume {
			peak = d
		}
	}
	add := func(kind string, d postcloseDay, price float64) {
		s.Structure = append(s.Structure, structurePrice{kind, statRound(price), d.Ref, d.volume})
		if !slices.ContainsFunc(f.History, func(b marketBar) bool { return b.Ref == d.Ref }) {
			f.History = append(f.History, d.marketBar)
		}
	}
	slices.SortStableFunc(lows, func(a, b postcloseDay) int { return cmp.Compare(*b.Low, *a.Low) })
	deeper := 0
	for i, d := range lows {
		if i == 0 {
			add("最近下方低点", d, *d.Low)
		}
		if close-*d.Low >= s.Range["median_points"]*.5 && s.Range["n"] > 0 {
			if i != 0 {
				add("下方低点", d, *d.Low)
			}
			deeper++
			if deeper == 2 {
				break
			}
		}
	}
	if high.High != nil {
		add("最近上方高点", high, *high.High)
	}
	if peak.volume > 0 {
		add("最大成交股数日收盘", peak, peak.Close)
	}
}
