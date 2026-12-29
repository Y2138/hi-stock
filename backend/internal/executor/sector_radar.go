package executor

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// Rank is a retrieval order, not a probability or a trading recommendation.
type sectorRadar struct {
	Signal      string  `json:"signal"`
	Rank        float64 `json:"rank"`
	VolumeRatio float64 `json:"volume_vs_prior5"`
	RecentRatio float64 `json:"volume_last3_vs_prior6"`
	Peak        float64 `json:"prior8_high"`
	Low         float64 `json:"prior5_low"`
	Reclaim     float64 `json:"prior_close"`
	Range       float64 `json:"prior5_mean_range"`
	Distance    float64 `json:"reclaim_in_ranges"`
	Push        float64 `json:"advance_in_ranges"`
	Fading      bool    `json:"lower_closes,omitempty"`
}

func (s sectorStock) radarRank() float64 {
	if s.Radar == nil {
		return 0
	}
	return s.Radar.Rank
}

func (run *sectorRun) freezeSectorRadar(ctx context.Context, store *storage.Store, anchors map[string]datasource.BarRecord) error {
	bars, reasons, err := forwardPriceBarsWithReasons(ctx, store, run.Day, run.Cutoff, anchors, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		run.Gaps = append(run.Gaps, "前复权历史读取失败，缩量回踩、历史强压力不可核")
		return nil
	}
	run.Daily.studyBars = bars
	run.Daily.studyBreaks = reasons
	covered := 0
	for code, stock := range run.Daily.Stocks {
		history := bars[code]
		stock.Resistance, stock.Basis, stock.Evidence = indicators.StrongResistance(history, stock.Price)
		stock.Radar = sectorPullback(stock, history)
		if stock.Radar != nil {
			covered++
		}
		stock.Deep = sectorDeepHistory(history, stock)
		run.Daily.Stocks[code] = stock
	}
	if covered < len(run.Daily.Stocks) {
		run.Gaps = append(run.Gaps, fmt.Sprintf("缩量回踩可比%d/%d只；其余缺同基准连续前8日、有效股数或可比高低价，不作无信号处理", covered, len(run.Daily.Stocks)))
	}
	return nil
}

func sectorPullback(s sectorStock, bars []indicators.TopicBar) *sectorRadar {
	if len(bars) < 8 || s.Low <= 0 || s.VolumeUnit != "股" || s.Volume == nil || *s.Volume <= 0 {
		return nil
	}
	bars = bars[len(bars)-8:]
	r := &sectorRadar{Signal: "未见缩量回踩", Low: bars[7].Low, Reclaim: bars[7].Close}
	var base, recent, prior5, advance float64
	low := bars[0].Low
	for i, b := range bars {
		if b.Volume <= 0 {
			return nil
		}
		if i < 6 {
			base += b.Volume
		} else {
			recent += b.Volume
		}
		if i >= 3 {
			prior5 += b.Volume
			r.Range += (b.High - b.Low) / 5
			r.Low = min(r.Low, b.Low)
		}
		if b.High > r.Peak {
			r.Peak = b.High
			advance = b.High - low
		}
		low = min(low, b.Low)
	}
	if r.Range <= 0 {
		return nil
	}
	r.VolumeRatio = *s.Volume / (prior5 / 5)
	r.RecentRatio = ((recent + *s.Volume) / 3) / (base / 6)
	r.Distance = (r.Reclaim - s.Price) / r.Range
	r.Push = advance / r.Range
	r.Fading = s.Price < r.Reclaim && r.Reclaim < bars[6].Close && bars[6].Close < bars[5].Close
	if math.IsInf(r.VolumeRatio+r.RecentRatio+math.Abs(r.Distance), 0) {
		return nil
	}
	// Compare non-overlapping windows: a quiet multi-day base need not shrink every day.
	shrink := min(r.VolumeRatio, r.RecentRatio)
	pullback := (r.Peak - s.Price) / r.Range
	switch {
	case s.Price < r.Low && r.VolumeRatio >= 1.2:
		r.Signal, r.Rank = "放量破位", -2
	case s.High > s.Low && s.Price > r.Peak && s.Price-r.Peak < r.Range && s.Change < 5 && r.VolumeRatio >= 1.2:
		r.Signal = "放量突破"
	case s.High == s.Low || s.Change >= 5 || r.Distance <= -1:
		r.Signal, r.Rank = "一字或已大涨，防追高", -1
	case r.Push >= 1 && pullback >= 0.5 && shrink <= 0.85 && r.VolumeRatio < 1.2 && r.Distance >= -0.25:
		r.Signal = "缩量回踩"
		if s.Price < r.Low {
			r.Signal = "缩量新低，待收复"
		} else if s.Low < r.Low {
			r.Signal = "缩量下探收回"
		}
		// Prefer retained structure and an accessible reclaim, not today's return.
		r.Rank = 1 + (1 - shrink) + min(r.Push, 3)/3 + 1/(1+math.Abs(r.Distance)) + 1/(1+pullback)
		if s.Price < r.Low || r.Distance > 1 || s.Price <= low {
			r.Rank /= 2
		}
	}
	return r
}

// Rank the stocks before looking at board eligibility or strength. A failed
// retest is not a setup; consecutive lower closes need separate confirmation.
func (s sectorStock) trendLane() (string, float64) {
	r := s.Radar
	if r == nil || s.Turnover == nil || *s.Turnover <= 0 {
		return "", 0
	}
	liquidity := math.Log1p(*s.Turnover / 1e8)
	if r.Signal == "放量突破" {
		return "突破", liquidity * min(r.VolumeRatio, 3) / (1 + (s.Price-r.Peak)/r.Range)
	}
	if r.Rank <= 0 || s.Price < r.Low || r.Distance > 1 {
		return "", 0
	}
	if r.Fading {
		if s.Low < r.Low && r.Push >= 2 && r.RecentRatio <= 0.85 {
			return "试低待确认", liquidity * (1 - r.RecentRatio) / (1 + r.Distance)
		}
		return "", 0
	}
	if r.VolumeRatio >= 1 {
		return "近3缩量今日达均守低", liquidity * min(r.Push, 4) * (1 - r.RecentRatio) / (1 + math.Abs(s.Low-r.Low)/r.Range)
	}
	return "回踩", liquidity * r.Rank
}

func (run sectorRun) radarPrompt() string {
	if run.Daily == nil {
		return ""
	}
	type hit struct {
		stock sectorStock
		score float64
	}
	lanes := map[string][]hit{}
	stocks := run.Daily.Stocks
	covered, breaks := 0, 0
	for _, s := range stocks {
		if s.Radar == nil {
			continue
		}
		covered++
		if s.radarRank() == -2 {
			breaks++
		}
		if lane, score := s.trendLane(); lane != "" {
			lanes[lane] = append(lanes[lane], hit{s, score})
		}
	}
	if covered == 0 {
		return ""
	}
	compare := func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.stock.Code, b.stock.Code))
	}
	type group struct {
		code                  string
		best                  hit
		hits, covered, breaks int
		breadth               float64
	}
	var groups []group
	boards := map[string]string{}
	for code, ok := range run.Daily.Eligible {
		if !ok {
			continue
		}
		g := group{code: code}
		for member, id := range run.Boards[code].Members {
			s := stocks[member]
			if id <= 0 || s.Radar == nil {
				continue
			}
			g.covered++
			if s.radarRank() == -2 {
				g.breaks++
			}
			lane, score := s.trendLane()
			if lane == "" {
				continue
			}
			old := boards[member]
			industry, wasIndustry := run.Boards[code].Kind == "industry", run.Boards[old].Kind == "industry"
			if old == "" || industry && !wasIndustry || industry == wasIndustry && code < old {
				boards[member] = code
			}
			if lane == "试低待确认" {
				continue
			}
			g.hits++
			h := hit{s, score}
			if compare(h, g.best) < 0 {
				g.best = h
			}
		}
		if g.hits > 0 {
			g.breadth = float64(g.hits) / float64(g.covered+g.breaks+5)
			groups = append(groups, g)
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "\n全市场先股后板（非推荐）：前复权量价可比%d/%d，放量破位%d。各路按结构和成交额排序，#为该路全市场名次；缺成交额不排，无可选板块不展示。试低连跌须反证，不能当企稳。先提交对应板块，再按offset展开成分核验。收/前5低/前8高仅观察，量=今/前5均、近3均/此前6均。\n", covered, len(stocks), breaks)
	seen := map[string]bool{}
	emit := func(label, board string, s sectorStock) bool {
		if board == "" || seen[s.Code] {
			return false
		}
		i := slices.IndexFunc(run.orderedSectorMembers(board), func(v sectorStock) bool { return v.Code == s.Code })
		if i < 0 {
			return false
		}
		seen[s.Code] = true
		r := s.Radar
		fmt.Fprintf(&out, "%s %s%s %s offset=%d %.2f/%.2f/%.2f 量%.2f/%.2f %.2f亿\n", label, s.Code, s.Name, board, i/30*30, s.Price, r.Low, r.Peak, r.VolumeRatio, r.RecentRatio, *s.Turnover/1e8)
		return true
	}
	for _, lane := range []string{"近3缩量今日达均守低", "回踩", "突破", "试低待确认"} {
		rows := lanes[lane]
		slices.SortFunc(rows, compare)
		n := 0
		for i, h := range rows {
			if emit(fmt.Sprintf("%s#%d", lane, i+1), boards[h.stock.Code], h.stock) {
				n++
			}
			if n == 6 {
				break
			}
		}
	}
	slices.SortFunc(groups, func(a, b group) int { return cmp.Or(cmp.Compare(b.breadth, a.breadth), cmp.Compare(a.code, b.code)) })
	n := 0
	for _, g := range groups {
		if emit(fmt.Sprintf("板块命中/可比/破位%d/%d/%d%s", g.hits, g.covered, g.breaks, g.best.stock.Radar.Signal), g.code, g.best.stock) {
			n++
		}
		if n == 4 {
			break
		}
	}
	return out.String()
}
