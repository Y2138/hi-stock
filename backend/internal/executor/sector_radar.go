package executor

import (
	"cmp"
	"context"
	"fmt"
	"maps"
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
	MA20        float64 `json:"ma20,omitempty"`
	MA60        float64 `json:"ma60,omitempty"`
	Trend20Pct  float64 `json:"trend20_pct,omitempty"`
	BigTrend    bool    `json:"big_trend,omitempty"`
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
	missing := map[string]int{}
	for code, stock := range run.Daily.Stocks {
		history := bars[code]
		stock.Resistance, stock.Basis, stock.Evidence = indicators.StrongResistance(history, stock.Price)
		var reason string
		stock.Radar, reason = sectorPullbackResult(stock, history, reasons[code])
		if stock.Radar != nil {
			covered++
		} else {
			missing[reason]++
		}
		stock.Deep = sectorDeepHistory(history, stock)
		run.Daily.Stocks[code] = stock
	}
	if covered < len(run.Daily.Stocks) {
		var counts []string
		for _, reason := range slices.Sorted(maps.Keys(missing)) {
			counts = append(counts, fmt.Sprintf("%s%d只", reason, missing[reason]))
		}
		run.Gaps = append(run.Gaps, fmt.Sprintf("缩量回踩可比%d/%d只；其余%s，不作无信号处理", covered, len(run.Daily.Stocks), strings.Join(counts, "、")))
	}
	return nil
}

func computeBigTrend(price float64, allBars []indicators.TopicBar) (ma20, ma60, trend20Pct float64, bigTrend bool, hasLong bool) {
	n := len(allBars)
	if n < 20 {
		return 0, 0, 0, true, false
	}
	meanClose := func(slice []indicators.TopicBar) float64 {
		sum := 0.0
		for _, b := range slice {
			sum += b.Close
		}
		return sum / float64(len(slice))
	}
	ma20 = meanClose(allBars[n-20:])
	ma20Prev := ma20
	if n >= 25 {
		ma20Prev = meanClose(allBars[n-25 : n-5])
	}
	if n >= 60 {
		ma60 = meanClose(allBars[n-60:])
	}
	low20, high20 := allBars[n-20].Low, allBars[n-20].High
	for _, b := range allBars[n-20:] {
		if b.Low > 0 && b.Low < low20 {
			low20 = b.Low
		}
		if b.High > high20 {
			high20 = b.High
		}
	}
	if low20 > 0 {
		trend20Pct = (high20 - low20) / low20 * 100
	}
	// Big trend: MA20 flat-to-rising, price holding near/above MA20 and MA60,
	// with a prior upward wave >= 8% over the last 20 trading days.
	aboveMA20 := price >= ma20*0.97
	aboveMA60 := ma60 == 0 || price >= ma60*0.985
	risingMA20 := ma20 >= ma20Prev*0.995
	bigTrend = aboveMA20 && aboveMA60 && risingMA20 && trend20Pct >= 8.0
	return math.Round(ma20*100) / 100, math.Round(ma60*100) / 100, math.Round(trend20Pct*10) / 10, bigTrend, true
}

func sectorPullback(s sectorStock, allBars []indicators.TopicBar) *sectorRadar {
	r, _ := sectorPullbackResult(s, allBars, "")
	return r
}

func sectorPullbackResult(s sectorStock, allBars []indicators.TopicBar, historyBreak string) (*sectorRadar, string) {
	if len(allBars) < 8 {
		if historyBreak == "" {
			historyBreak = "同基准历史不足8日"
		}
		return nil, historyBreak
	}
	if s.Low <= 0 {
		return nil, "当日高低价无效"
	}
	if s.VolumeUnit != "股" || s.Volume == nil || *s.Volume <= 0 {
		return nil, "当日成交股数无效"
	}
	ma20, ma60, trend20Pct, bigTrend, hasLong := computeBigTrend(s.Price, allBars)
	bars := allBars[len(allBars)-8:]
	r := &sectorRadar{Signal: "未见缩量回踩", Low: bars[7].Low, Reclaim: bars[7].Close}
	if hasLong {
		r.MA20, r.MA60, r.Trend20Pct, r.BigTrend = ma20, ma60, trend20Pct, bigTrend
	}
	var base, recent, prior5, advance float64
	low := bars[0].Low
	for i, b := range bars {
		if b.Volume <= 0 {
			return nil, "前8日成交股数无效"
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
		return nil, "前5日均振幅为零"
	}
	r.VolumeRatio = *s.Volume / (prior5 / 5)
	r.RecentRatio = ((recent + *s.Volume) / 3) / (base / 6)
	r.Distance = (r.Reclaim - s.Price) / r.Range
	r.Push = advance / r.Range
	r.Fading = s.Price < r.Reclaim && r.Reclaim < bars[6].Close && bars[6].Close < bars[5].Close
	if math.IsInf(r.VolumeRatio+r.RecentRatio+math.Abs(r.Distance), 0) {
		return nil, "量价比值溢出"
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
		if hasLong && !bigTrend {
			r.Signal, r.Rank = "非多头大趋势，暂不作回踩", 0
			return r, ""
		}
		r.Signal = "缩量回踩"
		if s.Price < r.Low {
			r.Signal = "缩量新低，待收复"
		} else if s.Low < r.Low {
			r.Signal = "缩量下探收回"
		}
		// Prefer retained structure and an accessible reclaim, not today's return.
		r.Rank = 1 + (1 - shrink) + min(r.Push, 3)/3 + 1/(1+math.Abs(r.Distance)) + 1/(1+pullback)
		if hasLong && bigTrend {
			r.Rank += min(trend20Pct/25.0, 1.0)
		}
		if s.Price < r.Low || r.Distance > 1 || s.Price <= low {
			r.Rank /= 2
		}
	}
	return r, ""
}

// sectorIntradayPullback evaluates big-trend shrinking pullback using completed
// prior daily bars plus today's live price without faking full-day volume.
func sectorIntradayPullback(s sectorStock, allBars []indicators.TopicBar) *sectorRadar {
	if len(allBars) < 20 || s.Price <= 0 || s.Low <= 0 {
		return nil
	}
	ma20, ma60, trend20Pct, bigTrend, hasLong := computeBigTrend(s.Price, allBars)
	bars := allBars[len(allBars)-8:]
	r := &sectorRadar{
		Signal: "未见缩量回踩", Low: bars[7].Low, Reclaim: bars[7].Close,
		MA20: ma20, MA60: ma60, Trend20Pct: trend20Pct, BigTrend: bigTrend,
	}
	var base, recent float64
	for i, b := range bars {
		if b.Volume <= 0 {
			return nil
		}
		if i < 5 {
			base += b.Volume
		} else {
			recent += b.Volume
		}
		if i >= 3 {
			r.Range += (b.High - b.Low) / 5
			r.Low = min(r.Low, b.Low)
		}
		if b.High > r.Peak {
			r.Peak = b.High
		}
	}
	if r.Range <= 0 {
		return nil
	}
	r.RecentRatio = (recent / 3) / (base / 5)
	r.VolumeRatio = r.RecentRatio
	r.Distance = (r.Reclaim - s.Price) / r.Range
	r.Push = (r.Peak - bars[0].Low) / r.Range
	if math.IsInf(r.RecentRatio+math.Abs(r.Distance), 0) {
		return nil
	}
	pullback := (r.Peak - s.Price) / r.Range
	switch {
	case s.Change >= 5 || s.High == s.Low && s.Change >= 9:
		r.Signal, r.Rank = "盘中已大涨，防追高", -1
	case hasLong && bigTrend && pullback >= 0.4 && r.RecentRatio <= 0.88 && s.Price >= r.Low*0.99 && r.Distance >= -0.35 && r.Distance <= 1.0:
		r.Signal = "盘中趋势回踩守位"
		r.Rank = 1 + (1 - r.RecentRatio) + min(trend20Pct/25.0, 1.0) + 1/(1+math.Abs(r.Distance))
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
	// Cap liquidity weight above 500M CNY so mega-cap weights don't crowd out
	// cleaner mid-cap trend pullbacks, while keeping deterministic tie-breaking.
	liquidity := 0.5 + 0.5*min(1.0, *s.Turnover/5e8) + 0.01*math.Log1p(*s.Turnover/1e8)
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
	snap := run.snapshot()
	if snap == nil {
		return ""
	}
	type hit struct {
		stock sectorStock
		score float64
	}
	lanes := map[string][]hit{}
	stocks := snap.Stocks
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
	for code, ok := range snap.Eligible {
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
	fmt.Fprintf(&out, "\n【趋势交易派优先：大趋势缩量回踩先股后板（非推荐，不要按当日涨幅高度挑板块）】前复权量价可比%d/%d，放量破位%d。已优先过滤跌破MA20/MA60的非多头走势，不按超大成交额偏置权重。先看下方回踩命中集中的趋势板块与个股线索，再提交对应板块按offset展开成分核验。收/前5低/前8高仅观察，量=今/前5均、近3均/此前6均。\n", covered, len(stocks), breaks)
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
		trendNote := ""
		if r.MA20 > 0 {
			trendNote = fmt.Sprintf(" MA20=%.2f 20日波幅%.0f%%", r.MA20, r.Trend20Pct)
		}
		fmt.Fprintf(&out, "%s %s%s %s offset=%d %.2f/%.2f/%.2f 量%.2f/%.2f %.2f亿%s\n", label, s.Code, s.Name, board, i/30*30, s.Price, r.Low, r.Peak, r.VolumeRatio, r.RecentRatio, *s.Turnover/1e8, trendNote)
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
	slices.SortFunc(groups, func(a, b group) int {
		aInd, bInd := 0, 0
		if run.Boards[a.code].Kind == "industry" {
			aInd = 1
		}
		if run.Boards[b.code].Kind == "industry" {
			bInd = 1
		}
		return cmp.Or(cmp.Compare(b.breadth, a.breadth), cmp.Compare(bInd, aInd), cmp.Compare(a.code, b.code))
	})
	if len(groups) > 0 {
		out.WriteString("趋势回踩命中集中板块（即使今日微跌或横盘也优先核查）：\n")
		shownBest := map[string]bool{}
		shown := 0
		for _, g := range groups {
			if run.Boards[g.code].Kind != "industry" && shownBest[g.best.stock.Code] {
				continue
			}
			shownBest[g.best.stock.Code] = true
			bName := run.Boards[g.code].Name
			fmt.Fprintf(&out, "- 板块 %s %s：回踩命中%d/可比%d/破位%d，代表股 %s%s(%s)\n", g.code, bName, g.hits, g.covered, g.breaks, g.best.stock.Code, g.best.stock.Name, g.best.stock.Radar.Signal)
			shown++
			if shown >= 8 {
				break
			}
		}
	}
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
