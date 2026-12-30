package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

type marketBar struct {
	AvailableAt        *time.Time          `json:"available_at,omitempty"`
	Code               string              `json:"code"`
	Name               string              `json:"name"`
	Date               string              `json:"date"`
	Freq               string              `json:"freq"`
	Ref                string              `json:"ref"`
	At                 time.Time           `json:"bar_time"`
	Open               *float64            `json:"open"`
	High               *float64            `json:"high"`
	Low                *float64            `json:"low"`
	Close              float64             `json:"close"`
	PrevClose          *float64            `json:"prev_close"`
	Return             *float64            `json:"return_pct"`
	Turnover           *float64            `json:"turnover"`
	Interval           string              `json:"interval_shanghai,omitempty"`
	PriorTurnover      *float64            `json:"prior_day_same_interval_turnover,omitempty"`
	TurnoverComparison *turnoverComparison `json:"completed_intervals_comparison,omitempty"`
}
type marketMessage struct {
	Ref         string `json:"ref"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	SourceURL   string `json:"source_url"`
	PublishedAt string `json:"published_at"`
	AfterQuote  bool   `json:"after_quote,omitempty"`
}
type marketPrior struct {
	Breadth     *priorBreadth   `json:"breadth_at_analysis,omitempty"`
	RunID       int64           `json:"run_id,omitempty"`
	PublishedAt time.Time       `json:"published_at,omitzero"`
	AnalysisAt  time.Time       `json:"analysis_at,omitzero"`
	Ref         string          `json:"ref"`
	Kind        string          `json:"kind"`
	Version     string          `json:"version_id,omitempty"`
	Indices     json.RawMessage `json:"indices,omitempty"`
	Summary     string          `json:"summary,omitempty"`
}
type marketDailyIndicators struct {
	indicators.IndicatorPoint
	Date    string             `json:"date"`
	Samples int                `json:"samples"`
	Ref     string             `json:"ref"`
	Returns map[string]float64 `json:"return_pct,omitempty"`
}

type marketFacts struct {
	Cutoff             time.Time `json:"knowledge_cutoff"`
	ResearchVersion    string    `json:"research_version,omitempty"`
	samples            *breadthEvidence
	TradeDate          string                               `json:"trade_date"`
	ForDate            string                               `json:"for_date"`
	AsOf               time.Time                            `json:"as_of"`
	Indices            []marketBar                          `json:"indices"`
	History            []marketBar                          `json:"history"`
	StudyDays          []marketStudyDay                     `json:"study_days,omitempty"`
	Intraday           []marketBar                          `json:"intraday"`
	IntradayIndicators map[string]indicators.IndicatorPoint `json:"intraday_indicators,omitempty"`
	DailyIndicators    map[string]marketDailyIndicators     `json:"daily_indicators,omitempty"`
	Messages           []marketMessage                      `json:"messages"`
	Overseas           []datasource.OverseasIndex           `json:"overseas_indices,omitempty"`
	Previous           []marketPrior                        `json:"previous_versions"`
	Delta              *marketDelta                         `json:"preopen_delta,omitempty"`
	Hypothesis         map[string]hypothesisResult          `json:"hypothesis,omitempty"`
	PostcloseStats     []postcloseStat                      `json:"postclose_stats,omitempty"`
	Remaining          []remainingStat                      `json:"remaining_stats,omitempty"`
	IntradayReview     []intradayReviewRow                  `json:"intraday_review,omitempty"`
	Breadth            map[string]any                       `json:"breadth,omitempty"`
	IndexMembers       []marketIndexMembers                 `json:"index_members,omitempty"`
	Rotation           []marketRotation                     `json:"board_rotation,omitempty"`
	BoardQuotes        []marketBoardFact                    `json:"board_quotes,omitempty"`
	Structure          []marketStructureFact                `json:"market_structure,omitempty"`
	Recaps             []marketPrior                        `json:"recent_formal_recaps,omitempty"`
	Memory             []marketMemory                       `json:"active_market_memory,omitempty"`
	Funds              []map[string]any                     `json:"market_funds,omitempty"`
	Gaps               []string                             `json:"gaps"`
	Complete           bool                                 `json:"complete"`
}

func marketFactRefs(f marketFacts) map[string]bool {
	x := map[string]bool{}
	for _, point := range f.DailyIndicators {
		x[point.Ref] = true
	}
	for _, stat := range f.Remaining {
		x[stat.Ref] = true
		for _, bar := range stat.Structure {
			x[bar.Ref] = true
		}
	}
	for _, review := range f.IntradayReview {
		x[review.Ref] = true
	}
	for _, stat := range f.PostcloseStats {
		x[stat.Ref] = true
	}
	for _, h := range f.Hypothesis {
		x[h.Ref] = true
	}
	if ref, ok := f.Breadth["ref"].(string); ok {
		x[ref] = true
	}
	for _, g := range f.IndexMembers {
		if g.Comparable > 0 {
			x[g.Ref] = true
		}
	}
	for _, set := range [][]marketBar{f.Indices, f.History, f.Intraday} {
		for _, b := range set {
			x[b.Ref] = true
		}
	}
	for _, d := range f.StudyDays {
		x[d.Ref] = true
	}
	for _, m := range f.Messages {
		x[m.Ref] = true
	}
	for _, q := range f.Overseas {
		x[q.Ref] = true
	}
	for _, v := range f.Previous {
		x[v.Ref] = true
	}
	for _, b := range f.BoardQuotes {
		x[b.Ref] = true
	}
	for _, g := range f.Rotation {
		if g.Comparable == 0 {
			continue
		}
		x[g.Ref] = true
		for _, rows := range [][]marketBoardFact{g.Leaders, g.Laggards} {
			for _, b := range rows {
				x[b.Ref] = true
			}
		}
	}
	for _, row := range f.Structure {
		if row.Status != "missing" {
			x[row.Ref] = true
		}
	}
	for _, v := range f.Recaps {
		x[v.Ref] = true
	}
	for _, v := range f.Memory {
		x[v.Ref] = true
	}
	for _, row := range f.Funds {
		if ref, ok := row["ref"].(string); ok {
			x[ref] = true
		}
	}
	delete(x, "")
	return x
}

func freezeMarketFacts(ctx context.Context, s *storage.Store, r *marketRun) (marketFacts, error) {
	var f marketFacts
	var raw string
	var digest string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT a.id,p.payload_json,coalesce(p.payload_sha256,'') FROM analysis_snapshot a JOIN analysis_snapshot_part p ON p.snapshot_id=a.id AND p.part_key='market_facts' WHERE a.run_id=?`, r.id).Scan(&r.snapshotID, &raw, &digest)
	if err == nil {
		if digest != "" && digest != fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) {
			return f, errors.New("大盘冻结内容校验失败")
		}
		err = json.Unmarshal([]byte(raw), &f)
		if err == nil && f.ResearchVersion != "" {
			c, b, indices, e := readResearchPart(ctx, s, r.snapshotID)
			if e != nil {
				return f, fmt.Errorf("原研究证据无法恢复: %w", e)
			}
			if c.Version != f.ResearchVersion || c.Phase != r.phase || c.TradeDate != f.TradeDate || c.ForDate != f.ForDate || !c.AsOf.Equal(f.AsOf) || marketJSONString(indices) != marketJSONString(f.Indices) || marketJSONString(researchSummary(b, c.TradeDate)) != marketJSONString(f.Breadth) {
				return f, errors.New("研究证据与原运行输入不一致")
			}
		}
		if err == nil && r.kind == "intraday" {
			r.cutoff = f.AsOf
		}
		return f, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return f, err
	}
	if r.replay || r.attempt > 1 {
		return f, errors.New("续跑缺已冻结大盘快照")
	}
	f = marketFacts{TradeDate: r.date, ForDate: r.date, Indices: []marketBar{}, History: []marketBar{}, Intraday: []marketBar{}, Messages: []marketMessage{}, Previous: []marketPrior{}, Gaps: []string{}}
	if r.kind == "preopen" {
		now := time.Now().In(marketTZ)
		deadline := time.Date(now.Year(), now.Month(), now.Day(), 9, 30, 0, 0, marketTZ)
		if r.date == now.Format(time.DateOnly) && now.Before(deadline) && r.policy != "none" {
			fetchCtx, cancel := context.WithDeadline(ctx, minMarketTime(deadline, now.Add(20*time.Second)))
			f.Overseas, f.Gaps = datasource.FetchOverseasIndices(fetchCtx, r.cutoff)
			cancel()
			if captured := time.Now(); captured.Before(deadline) {
				r.cutoff = captured.UTC()
			} else {
				f.Overseas = nil
				f.Gaps = append(f.Gaps, "海外行情获取超出盘前窗口")
			}
		} else {
			f.Gaps = append(f.Gaps, "无本次盘前冻结的美股和日韩行情，未用当前报价回填")
		}
		r.evidenceCutoff = r.cutoff
	}
	db := s.OLAP.DB
	var open bool
	if err = db.QueryRowContext(ctx, `SELECT COALESCE(is_open,false) FROM market_trading_day WHERE trade_date=?::DATE AND fetched_at<=?`, r.date, r.cutoff).Scan(&open); err != nil || !open {
		return f, fmt.Errorf("%s 缺可确认的开市日历", r.date)
	}
	prev, err := marketAdjacentDay(ctx, db, r.date, r.cutoff, false)
	if err != nil {
		return f, err
	}
	switch r.kind {
	case "preopen":
		f.TradeDate = prev
		if prev == "" {
			return f, errors.New("缺上一开市日历")
		}
	case "postclose":
		f.ForDate, err = marketAdjacentDay(ctx, db, r.date, r.cutoff, true)
		if err != nil {
			return f, err
		}
		if f.ForDate == "" {
			return f, errors.New("缺下一开市日日历")
		}
	}
	day, err := marketReadBars(ctx, db, f.TradeDate, r.cutoff, false)
	if err != nil {
		return f, err
	}
	intraday, err := marketReadBars(ctx, db, f.TradeDate, r.cutoff, true)
	if err != nil {
		return f, err
	}
	f.Intraday = intraday
	expected := marketFive
	if r.kind == "intraday" {
		expected = marketCore
	}
	for _, b := range day {
		if b.Date == f.TradeDate && r.kind != "intraday" {
			f.Indices = append(f.Indices, b)
		} else if b.Date < f.TradeDate {
			f.History = append(f.History, b)
		}
	}
	if r.kind == "intraday" {
		if err = acquireMarketIntraday(ctx, s, r, &f, prev); err != nil {
			return f, err
		}
	} else if r.kind == "recap" || r.kind == "postclose" {
		if err = addMarketIntradayContext(ctx, s.OLAP.DB, &f, prev, r.cutoff); err != nil {
			return f, err
		}
	}

	if r.kind != "intraday" {
		previousBarDay := prev
		if f.TradeDate != r.date {
			previousBarDay, err = marketAdjacentDay(ctx, db, f.TradeDate, r.cutoff, false)
			if err != nil {
				return f, err
			}
		}
		for i := range f.Indices {
			b := &f.Indices[i]
			if date, parseErr := time.ParseInLocation(time.DateOnly, b.Date, marketTZ); parseErr == nil {
				b.At = date.Add(15 * time.Hour)
			}
			if b.PrevClose != nil && *b.PrevClose > 0 {
				continue
			}
			b.PrevClose, b.Return = nil, nil
			for _, h := range f.History {
				if h.Code == b.Code && h.Date == previousBarDay {
					v := h.Close
					ret := 100 * (b.Close/v - 1)
					b.PrevClose = &v
					b.Return = &ret
					break
				}
			}
		}
	}
	var missing []string
	optionalGaps := len(f.Gaps)
	if r.kind == "intraday" {
		optionalGaps = 0
	}
	for _, code := range expected {
		at := slices.IndexFunc(f.Indices, func(b marketBar) bool { return b.Code == code })
		if at < 0 {
			missing = append(missing, code)
			continue
		}
		b := f.Indices[at]
		if b.At.After(f.AsOf) {
			f.AsOf = b.At
		}
		if b.Open == nil || b.High == nil || b.Low == nil || b.PrevClose == nil {
			f.Gaps = append(f.Gaps, "行情字段缺失："+code)
		}
	}
	if len(missing) > 0 {
		return f, fmt.Errorf("%s 必要指数行情缺项：%v", f.TradeDate, missing)
	}
	f.Complete = len(f.Gaps) == optionalGaps
	if len(f.Intraday) == 0 && (r.kind != "intraday" || r.cutoff.In(marketTZ).Hour() >= 10) {
		f.Gaps = append(f.Gaps, "缺当日指数分时")
	}
	if r.kind != "intraday" {
		f.ResearchVersion = "research.v1"
		b, err := readResearchBreadth(ctx, db, f.contextFor(*r, time.Now()))
		if err != nil {
			return f, fmt.Errorf("读取市场广度: %w", err)
		}
		f.samples = &b
		f.Breadth = researchSummary(b, f.TradeDate)
		f.IndexMembers, err = readIndexMembers(ctx, db, f.Indices, b.Samples, f.TradeDate, r.cutoff)
		if err != nil {
			return f, fmt.Errorf("读取指数成分: %w", err)
		}
		f.Gaps = append(f.Gaps, "缺可核指数权重，成分涨跌仅限已列样本，不能推算权重或点数贡献")
		if f.Breadth == nil {
			f.Gaps = append(f.Gaps, "缺截止前可比 A 股涨跌家数")
		} else if b.Expected != nil && f.Breadth["quality"] == "partial" {
			f.Gaps = append(f.Gaps, fmt.Sprintf("活跃目录 %d 只，缺有效日线 %v 只（不能据此判定停牌），有日线但缺可比前收 %v 只，仅按 %v 只可比样本统计", *b.Expected, f.Breadth["missing_quotes"], f.Breadth["missing_comparable_previous_close"], f.Breadth["comparable"]))
		} else if f.Breadth["quality"] != "complete" {
			f.Gaps = append(f.Gaps, fmt.Sprintf("截止前无法核实当日活跃目录与样本是否一致，广度仅代表已覆盖样本（覆盖 %v 只，可比 %v 只），跨版本须核对样本", f.Breadth["covered"], f.Breadth["comparable"]))
		}
	}

	f.Cutoff = r.cutoff
	if r.kind == "intraday" {
		f.Cutoff = r.evidenceCutoff
	}
	if r.kind == "preopen" || r.kind == "recap" || r.kind == "intraday" {
		base, err := readFormalPrior(ctx, s, "postclose", prev, r.date, f.Cutoff)
		if err != nil {
			return f, err
		}
		if base.Ref == "" {
			if r.kind == "preopen" {
				return f, errors.New("缺上一开市日面向当日的正式盘后预期，无法维持或调整")
			}
			f.Gaps = append(f.Gaps, "缺上一开市日面向当日的盘后预期")
		} else {
			f.Previous = append(f.Previous, base)
		}
		if r.kind == "recap" || r.kind == "intraday" {
			pre, err := readFormalPrior(ctx, s, "preopen", r.date, r.date, f.Cutoff)
			if err != nil {
				return f, err
			}
			if pre.Ref == "" {
				f.Gaps = append(f.Gaps, "缺同目标日盘前调整")
			} else {
				f.Previous = append(f.Previous, pre)
			}
		}
		if r.kind == "intraday" {
			priors, err := readIntradayPriors(ctx, s, r.date, f.Cutoff)
			if err != nil {
				return f, err
			}
			for _, prior := range priors {
				if prior.Ref != "" && prior.RunID != r.id && prior.AnalysisAt.Before(f.AsOf) {
					prior.Breadth = readPriorBreadth(ctx, s, prior, r.date)
					f.Previous = append(f.Previous, prior)
				}
			}
		}
	}
	through := f.TradeDate
	if r.kind == "intraday" {
		through = prev
	}
	if through != "" {
		if f.DailyIndicators, err = readDailyIndicators(ctx, db, through, f.Cutoff); err != nil {
			f.Gaps = append(f.Gaps, "核心指数日线指标不可用")
		}
	}
	f.Messages, err = marketReadMessages(ctx, s, r.date, f.Cutoff, r.kind == "preopen")
	if err != nil {
		return f, err
	}
	if r.kind == "preopen" {
		var exists bool
		err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_news_snapshot q LEFT JOIN job_run r ON r.id=q.run_id WHERE q.target_date=? AND q.status IN ('success','partial') AND COALESCE(r.evidence_replay_only,0)=0 AND COALESCE(r.formal,1)=1 AND COALESCE(r.side_effect_policy,'')<>'none' AND julianday(q.captured_at)<=julianday(?))`, r.date, r.cutoff.Format(time.RFC3339Nano)).Scan(&exists)
		if err != nil {
			return f, err
		}
		if !exists {
			f.Gaps = append(f.Gaps, "截止前缺盘前消息快照")
		} else if len(f.Messages) == 0 {
			f.Gaps = append(f.Gaps, "盘前快照无通过来源和时点校验的消息，不能推断市场无事件")
		}
	}
	if r.kind != "intraday" {
		if err = readMarketContext(ctx, s, *r, &f); err != nil {
			return f, err
		}
		if r.kind == "preopen" {
			if err = freezeMarketDelta(ctx, s, &f); err != nil {
				return f, err
			}
		}
	} else {
		// An intraday read still gets the active market experiences: the rule set
		// is anchored to the same cutoff, so live evidence stays frozen and only
		// the recalled context is shared with the close-of-day passes.
		for i, m := range f.Messages {
			at, _ := time.Parse(time.RFC3339Nano, m.PublishedAt)
			f.Messages[i].AfterQuote = at.After(f.AsOf)
		}
		f.Memory, err = readMarketMemory(ctx, s, f.Cutoff)
		if err != nil {
			return f, err
		}
	}
	if r.kind == "postclose" {
		if err := loadPostcloseStats(ctx, db, &f); err != nil {
			f.Gaps = append(f.Gaps, "指数历史振幅、结构和相似日统计不可用")
		}
	}
	if r.kind == "recap" {
		f.IntradayReview = intradayReview(ctx, s, f)
		if err := loadHypothesis(ctx, s, &f); err != nil {
			f.Gaps = append(f.Gaps, "历史条件样本不可用，不作统计推断")
		}
	}
	if r.kind == "intraday" {
		if stats, e := remainingStats(ctx, db, f); e == nil {
			f.Remaining = stats
		} else {
			f.Gaps = append(f.Gaps, "同段历史分时不可用，无法估计剩余波动分布")
		}
		r.at = f.AsOf // The live quote may be newer than the original scheduling timestamp.
	}
	err = writeMarketSnapshot(ctx, s, r, f)
	return f, err
}

// Rank sessions before joining prices; a missing close breaks the continuous window.
// The legacy importer labelled some THS index bars "forward" although the
// index endpoint has no adjustment parameter. Only allow the audited batch
// (186 matching OHLC rows); prefer an explicit unadjusted bar if both exist.
func readDailyIndicators(ctx context.Context, db *sql.DB, through string, cutoff time.Time) (map[string]marketDailyIndicators, error) {
	rows, err := db.QueryContext(ctx, `WITH sessions AS (
	 SELECT trade_date, row_number() OVER(ORDER BY trade_date DESC)-1 AS age FROM market_trading_day
	 WHERE is_open AND trade_date<=?::DATE AND fetched_at<=? ORDER BY trade_date DESC LIMIT 250)
	 SELECT i.code,d.age,b.close FROM sessions d JOIN market_bar b ON d.trade_date=b.bar_date
	 JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code IN (SELECT unnest(?::VARCHAR[]))
	 AND i.kind='index' AND b.freq='day' AND isfinite(b.close) AND b.close>0
	 AND (coalesce(b.adjustment,'none') IN ('none','raw','') OR
	      (b.channel='hithink' AND b.adjustment='forward' AND b.bar_date BETWEEN DATE '2026-09-16' AND DATE '2026-12-03'))
	 AND (b.bar_time AT TIME ZONE 'Asia/Shanghai') BETWEEN b.bar_date::TIMESTAMP AND b.bar_date+INTERVAL 15 HOUR
	 AND b.fetched_at>=((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND b.fetched_at<=?
	 QUALIFY row_number() OVER(PARTITION BY i.code,b.bar_date ORDER BY coalesce(b.adjustment,'')='forward',b.fetched_at DESC,b.bar_time DESC,b.channel)=1
	 ORDER BY i.code,d.age`, through, cutoff, marketCore, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byCode := map[string][]float64{}
	for rows.Next() {
		var code string
		var age int
		var close float64
		if err := rows.Scan(&code, &age, &close); err != nil {
			return nil, err
		}
		if age == len(byCode[code]) {
			byCode[code] = append(byCode[code], close)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]marketDailyIndicators{}
	for code, closes := range byCode {
		n := len(closes)
		if n < 5 {
			continue
		}
		slices.Reverse(closes)
		points, err := indicators.CalculateIndicators(closes)
		if err != nil {
			return nil, err
		}
		d := marketDailyIndicators{IndicatorPoint: points[n-1], Date: through, Samples: n, Ref: "daily_indicators:" + code + ":" + through, Returns: map[string]float64{}}
		for _, window := range []int{5, 20, 60} {
			if n > window {
				d.Returns[fmt.Sprintf("%dd", window)] = statRound(100 * (closes[n-1]/closes[n-1-window] - 1))
			}
		}
		out[code] = d
	}
	return out, nil
}

func marketAdjacentDay(ctx context.Context, db *sql.DB, date string, cutoff time.Time, next bool) (string, error) {
	op, agg := "<", "MAX"
	if next {
		op, agg = ">", "MIN"
	}
	var day string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(CAST(`+agg+`(trade_date) AS VARCHAR),'') FROM market_trading_day WHERE is_open AND trade_date`+op+`?::DATE AND fetched_at<=?`, date, cutoff).Scan(&day)
	return day, err
}

func marketReadBars(ctx context.Context, db *sql.DB, date string, cutoff time.Time, intraday bool) ([]marketBar, error) {
	codes := append(slices.Clone(marketFive), "000016.SH", "000905.SH", "399001.SZ")
	// Check the supplier's date label before converting it to a 15:00 close.
	// A provisional bar fetched before the close is never a completed day.
	window := `b.freq='day' AND b.bar_date BETWEEN ?::DATE - INTERVAL 14 DAY AND CAST(? AS DATE)
	 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai')
	 AND ((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
	 AND b.fetched_at >= ((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')`
	args := []any{codes, date, date, cutoff, cutoff}
	if intraday {
		window = `b.freq IN ('30m','60m') AND b.bar_date=?::DATE AND b.fetched_at>=b.bar_time`
		args = []any{codes, date, cutoff, cutoff}
	}
	rows, err := db.QueryContext(ctx, `SELECT i.code,COALESCE(i.name,i.code),CAST(b.bar_date AS VARCHAR),b.freq,b.bar_time,b.open,b.high,b.low,b.close,b.prev_close,b.turnover,b.fetched_at FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND `+window+` AND b.bar_time<=? AND b.fetched_at<=? AND isfinite(b.close) AND b.close>0 AND COALESCE(b.adjustment,'none') IN ('none','raw','') QUALIFY row_number() OVER (PARTITION BY i.code,b.freq,b.bar_date,CASE WHEN b.freq='day' THEN NULL ELSE b.bar_time END ORDER BY b.fetched_at DESC,b.bar_time DESC,b.channel)=1 ORDER BY b.bar_date DESC,b.bar_time DESC,i.code`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []marketBar{}
	for rows.Next() {
		var b marketBar
		if err = rows.Scan(&b.Code, &b.Name, &b.Date, &b.Freq, &b.At, &b.Open, &b.High, &b.Low, &b.Close, &b.PrevClose, &b.Turnover, &b.AvailableAt); err != nil {
			return nil, err
		}
		if intraday || b.Date != date {
			b.AvailableAt = nil
		}
		for _, value := range []**float64{&b.Open, &b.High, &b.Low, &b.PrevClose, &b.Turnover} {
			if *value != nil && (math.IsNaN(**value) || math.IsInf(**value, 0)) {
				*value = nil
			}
		}
		b.Ref = "market_bar:" + b.Code + ":" + b.Date
		if b.Freq != "day" {
			b.Ref += ":" + b.Freq + ":" + b.At.UTC().Format(time.RFC3339)
		}
		if b.PrevClose != nil && *b.PrevClose > 0 {
			v := 100 * (b.Close / *b.PrevClose - 1)
			b.Return = &v
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func marketReadMessages(ctx context.Context, s *storage.Store, date string, cutoff time.Time, preopen bool) ([]marketMessage, error) {
	if preopen {
		day, err := time.ParseInLocation(time.DateOnly, date, marketTZ)
		if err != nil {
			return nil, err
		}
		cutoff = minMarketTime(cutoff, day.Add(9*time.Hour+30*time.Minute))
	}
	start := cutoff.Add(-marketNewsWindow)
	ts := cutoff.Format(time.RFC3339Nano)
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT 'news:'||n.id,n.title,COALESCE(n.summary,''),n.source_url,n.published_at,q.captured_at,n.fetched_at,COALESCE(n.expires_at,'')
	FROM market_news_item n JOIN market_news_snapshot q ON q.id=n.snapshot_id LEFT JOIN job_run r ON r.id=q.run_id
	WHERE ((? AND q.target_date=?) OR (NOT ? AND q.target_date<=? AND n.impact_level IN ('medium','high')))
	AND COALESCE(r.evidence_replay_only,0)=0 AND COALESCE(r.formal,1)=1 AND COALESCE(r.side_effect_policy,'')<>'none'
	AND q.status IN ('success','partial') AND n.source_level IN ('primary','professional')
	AND COALESCE(n.source_url,'')<>'' AND julianday(q.captured_at)<=julianday(?) AND julianday(n.fetched_at)<=julianday(?)
	AND julianday(n.published_at) BETWEEN julianday(?) AND julianday(?) ORDER BY julianday(n.published_at) DESC,n.id DESC`, preopen, date, preopen, date, ts, ts, start.Format(time.RFC3339Nano), ts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []marketMessage{}
	for rows.Next() {
		var m marketMessage
		var captured, fetched, expires string
		if err := rows.Scan(&m.Ref, &m.Title, &m.Summary, &m.SourceURL, &m.PublishedAt, &captured, &fetched, &expires); err != nil {
			return nil, err
		}
		// SQLite julianday rounds to milliseconds; compare the original instants too.
		pub, e1 := time.Parse(time.RFC3339Nano, m.PublishedAt)
		capAt, e2 := time.Parse(time.RFC3339Nano, captured)
		fetchAt, e3 := time.Parse(time.RFC3339Nano, fetched)
		exp, _ := time.Parse(time.RFC3339Nano, expires)
		if e1 != nil || e2 != nil || e3 != nil || pub.Before(start) || pub.After(cutoff) || capAt.After(cutoff) || fetchAt.After(cutoff) || expires != "" && !exp.After(cutoff) || !marketSourceURL(m.SourceURL) || strings.TrimSpace(m.Title) == "" {
			continue
		}
		out = append(out, m)
		if len(out) == 20 {
			break
		}
	}
	return out, rows.Err()
}

func (f marketFacts) contextFor(r marketRun, now time.Time) researchContext {
	return researchContext{Version: f.ResearchVersion, Phase: r.phase, TradeDate: f.TradeDate, ForDate: f.ForDate, AsOf: f.AsOf, Cutoff: r.cutoff, FrozenAt: now.UTC()}
}

func researchSummary(b breadthEvidence, day string) map[string]any {
	out := b.summary()
	if n, _ := out["comparable"].(int64); n == 0 {
		return nil
	}
	out["ref"] = "breadth:" + day
	return out
}

func writeMarketSnapshot(ctx context.Context, s *storage.Store, r *marketRun, f marketFacts) error {
	source := "duckdb+sqlite"
	if r.kind == "intraday" {
		source = "盘中行情快照"
	} else if len(f.Overseas) > 0 {
		source += "+海外指数行情"
	}
	return writeMarketPart(ctx, s, r, "market_facts", source, f.AsOf, f.TradeDate, f.ForDate, f.Complete, len(f.Indices), f.Gaps, f)
}

func writeMarketPart(ctx context.Context, s *storage.Store, r *marketRun, key, source string, observed time.Time, tradeDate, forDate string, complete bool, count int, gaps []string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	frozenAt := time.Now().UTC()
	now := frozenAt.Format(time.RFC3339Nano)
	asOf := observed.UTC().Format(time.RFC3339Nano)
	return s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := currentMarketClaim(ctx, tx, *r); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO analysis_snapshot (run_id,domain,trade_date,for_date,session_phase,as_of,captured_at,complete,coverage_json,gaps_json,digest_sha256) VALUES (?,'market',?,?,?,?,?,?,?,?,?) RETURNING id`, r.id, tradeDate, forDate, r.phase, asOf, now, complete, marketJSONString(map[string]int{"rows": count}), marketJSONString(gaps), digest).Scan(&r.snapshotID)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO analysis_snapshot_part (snapshot_id,part_key,data_source,as_of,row_count,payload_json,payload_sha256,algo_version,fetched_at) VALUES (?,?,?,?,?,?,?, 'v1',?)`, r.snapshotID, key, source, asOf, count, string(raw), digest, now); err != nil {
			return err
		}
		if f, ok := payload.(marketFacts); ok {
			if f.samples != nil {
				if err = writeResearchPart(ctx, tx, s, r.snapshotID, f.contextFor(*r, frozenAt), *f.samples, f.Indices); err != nil {
					return err
				}
			}
			rows := marketJSONString(f.Indices)
			if _, err = tx.ExecContext(ctx, `INSERT INTO analysis_snapshot_part (snapshot_id,part_key,data_source,as_of,row_count,payload_json,payload_sha256,algo_version,fetched_at) VALUES (?,'indices',?,?,?,?,?, 'v1',?)`, r.snapshotID, source, asOf, len(f.Indices), rows, fmt.Sprintf("%x", sha256.Sum256([]byte(rows))), now); err != nil {
				return err
			}
		}
		if r.kind == "intraday" {
			_, err = tx.ExecContext(ctx, `UPDATE job_run SET snapshot_id=?,analysis_at=?,evidence_cutoff_at=? WHERE id=?`, r.snapshotID, asOf, r.evidenceCutoff.UTC().Format(time.RFC3339Nano), r.id)
		} else if r.kind == "preopen" {
			_, err = tx.ExecContext(ctx, `UPDATE job_run SET snapshot_id=?,evidence_cutoff_at=? WHERE id=?`, r.snapshotID, r.evidenceCutoff.UTC().Format(time.RFC3339Nano), r.id)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE job_run SET snapshot_id=? WHERE id=?`, r.snapshotID, r.id)
		}
		return err
	})
}

func marketJSONString(v any) string { raw, _ := json.Marshal(v); return string(raw) }
