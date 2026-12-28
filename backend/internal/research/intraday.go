package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

var (
	ErrIntradayCutoff = errors.New("盘中对账截止必须在原判断完成之后且不晚于当前时间")
	ErrIntradayFreeze = errors.New("原盘中判断的冻结版本或时点不可核")
)

type IntradayReport struct {
	RunID        int64           `json:"run_id"`
	Day          string          `json:"day"`
	Formal       bool            `json:"formal"`
	Scored       bool            `json:"scored"`
	AnchorAt     time.Time       `json:"anchor_at"`
	PublishedAt  time.Time       `json:"published_at"`
	FinishedAt   time.Time       `json:"finished_at"`
	ObserveAfter time.Time       `json:"observe_after"`
	AsOf         time.Time       `json:"as_of"`
	Version      string          `json:"version"`
	Gaps         []string        `json:"gaps"`
	Indices      []IntradayIndex `json:"indices"`
	Ended        int             `json:"ended_segments"`
	NextEnd      *time.Time      `json:"next_segment_end"`
}

type IntradayIndex struct {
	Code             string          `json:"code"`
	PointPct         *float64        `json:"point_pct"`
	LowPct           *float64        `json:"low_pct"`
	HighPct          *float64        `json:"high_pct"`
	PrevClose        *float64        `json:"prev_close"`
	AnchorPrice      *float64        `json:"anchor_price"`
	Close            *float64        `json:"close"`
	ActualPct        *float64        `json:"actual_pct"`
	DirectionHit     *bool           `json:"direction_hit"`
	IntervalHit      *bool           `json:"interval_hit"`
	ObservedLow      *float64        `json:"observed_low"`
	LowPctFromAnchor *float64        `json:"low_pct_from_anchor"`
	ExpectedSegments int             `json:"expected_segments"`
	ObservedSegments int             `json:"observed_segments"`
	Status           string          `json:"status"`
	Gaps             []string        `json:"gaps"`
	Levels           []IntradayLevel `json:"levels"`
}

type IntradayLevel struct {
	Kind             string     `json:"kind"`
	Low              float64    `json:"low"`
	High             float64    `json:"high"`
	BelowAt          *time.Time `json:"below_at"`
	RecoveredAt      *time.Time `json:"recovered_at"`
	AboveAt          *time.Time `json:"above_at"`
	FellBackAt       *time.Time `json:"fell_back_at"`
	SameBarAmbiguous bool       `json:"same_bar_ambiguous"`
}

type observedBar struct {
	Code             string
	End              time.Time
	High, Low, Close float64
}

// Only a later complete bar's close on the other side of the whole band
// establishes a recovery. Never infer high/low ordering or trade execution.
func (l *IntradayLevel) observe(b observedBar) {
	if l.BelowAt != nil && b.End.After(*l.BelowAt) && b.Close >= l.High && l.RecoveredAt == nil {
		l.RecoveredAt = &b.End
	}
	if l.AboveAt != nil && b.End.After(*l.AboveAt) && b.Close <= l.Low && l.FellBackAt == nil {
		l.FellBackAt = &b.End
	}
	if b.Low < l.Low && l.BelowAt == nil {
		l.BelowAt = &b.End
	}
	if b.High > l.High && l.AboveAt == nil {
		l.AboveAt = &b.End
	}
	if b.Low < l.Low && b.High > l.High {
		l.SameBarAmbiguous = true
	}
}

// Historical reconciliation only; this does not write predictions or scores.
func IntradayReview(ctx context.Context, store *storage.Store, id int64, asOf time.Time) (IntradayReport, error) {
	var empty IntradayReport
	if asOf.IsZero() || asOf.After(time.Now()) {
		return empty, ErrIntradayCutoff
	}
	var published, finished, cutoff, anchor, meta, list sql.NullString
	var snapshot int64
	r := IntradayReport{RunID: id, AsOf: asOf.UTC(), Gaps: []string{}}
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.target_date,i.formal,i.published_at,r.finished_at,r.evidence_cutoff_at,r.evidence_anchor_at,s.id,m.recap_json,m.indices_json
 FROM analysis_run_index i JOIN job_run r ON r.id=i.run_id JOIN analysis_snapshot s ON s.run_id=r.id AND s.id=i.snapshot_id AND s.id=r.snapshot_id AND s.domain='market'
 JOIN market_analysis_result m ON m.run_id=i.run_id AND m.kind='intraday'
 WHERE i.run_id=? AND i.domain='market' AND i.sub_kind='intraday' AND i.session_phase='intraday' AND i.formal=r.formal AND i.target_date=r.target_date AND i.target_date=i.for_date AND s.trade_date=i.target_date AND s.for_date=i.for_date AND s.as_of=i.analysis_at
 AND r.status IN ('success','partial') AND i.status IN ('complete','partial')`, id).Scan(&r.Day, &r.Formal, &published, &finished, &cutoff, &anchor, &snapshot, &meta, &list)
	if err != nil {
		return empty, err
	}
	r.PublishedAt, _ = time.Parse(time.RFC3339Nano, published.String)
	r.FinishedAt, _ = time.Parse(time.RFC3339Nano, finished.String)
	r.AnchorAt, _ = time.Parse(time.RFC3339Nano, anchor.String)
	cut, _ := time.Parse(time.RFC3339Nano, cutoff.String)
	body, err := store.Blobs.Resolve(meta.String)
	if err != nil {
		return empty, ErrIntradayFreeze
	}
	var m struct {
		frozenMarket
		AsOf   time.Time `json:"as_of"`
		Gaps   []string  `json:"gaps"`
		Values []struct {
			Code, Date, Freq, Ref string
			BarTime               time.Time `json:"bar_time"`
			Close                 float64
			PrevClose             float64 `json:"prev_close"`
		} `json:"index_values"`
	}
	if json.Unmarshal([]byte(body), &m) != nil {
		return empty, ErrIntradayFreeze
	}
	f := m.Freeze
	day := marketDay(r.Day)
	closeAt := day.Add(15 * time.Hour)
	if day.IsZero() || !r.AnchorAt.Equal(m.AsOf) || r.AnchorAt.Before(day.Add(9*time.Hour+30*time.Minute)) || !r.AnchorAt.Before(closeAt) || !cut.Equal(f.CutoffAt) || cut.Before(r.AnchorAt) || r.PublishedAt.Before(cut) || r.FinishedAt.Before(r.PublishedAt) || f.LockedAt.Before(cut) || f.LockedAt.After(r.FinishedAt) || f.RunID != id || f.SnapshotID != snapshot || f.Rule != "index_close_v1" || f.Kind != "intraday" || f.ForDate != r.Day || m.ForDate != r.Day || f.Formal != r.Formal || m.Formal != r.Formal || f.Replay == nil || *f.Replay {
		return empty, ErrIntradayFreeze
	}
	r.ObserveAfter = r.FinishedAt
	if asOf.Before(r.ObserveAfter) {
		return empty, ErrIntradayCutoff
	}
	r.Gaps = append(r.Gaps, m.Gaps...)
	if !r.Formal {
		r.Gaps = append(r.Gaps, "非正式原判断，仅作事后对照，不计入正式评分。")
	}
	raw, err := store.Blobs.Resolve(list.String)
	if err != nil {
		return empty, ErrIntradayFreeze
	}
	var indices []struct {
		frozenIndex
		Judgement struct {
			Levels []IntradayLevel `json:"levels"`
		} `json:"judgement"`
	}
	if json.Unmarshal([]byte(raw), &indices) != nil || len(indices) == 0 {
		return empty, ErrIntradayFreeze
	}
	codes := []string{}
	for _, x := range indices {
		if !slices.Contains([]string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}, x.Code) || slices.Contains(codes, x.Code) {
			return empty, ErrIntradayFreeze
		}
		codes = append(codes, x.Code)
		idx := IntradayIndex{Code: x.Code, Gaps: []string{}, Levels: []IntradayLevel{}}
		if p := x.Forecast; p != nil && p.Point != nil && p.Low != nil && p.High != nil && *p.Low >= -100 && *p.High <= 100 && *p.Low <= *p.Point && *p.Point <= *p.High {
			idx.PointPct, idx.LowPct, idx.HighPct = p.Point, p.Low, p.High
		} else {
			idx.Gaps = append(idx.Gaps, "缺少可核的结构化收盘预测。")
		}
		for _, v := range m.Values {
			if v.Code != x.Code || v.Date != r.Day || v.BarTime.After(r.AnchorAt) || v.BarTime.Before(day.Add(9*time.Hour+30*time.Minute)) || v.Freq != "morning" && v.Freq != "quote" || !strings.HasPrefix(v.Ref, "market_bar:"+x.Code+":"+r.Day+":"+v.Freq) || !slices.Contains(x.Facts, v.Ref) {
				continue
			}
			if idx.AnchorPrice != nil {
				return empty, ErrIntradayFreeze
			}
			if v.Close > 0 {
				idx.AnchorPrice = &v.Close
			}
			if v.PrevClose > 0 {
				idx.PrevClose = &v.PrevClose
			}
		}
		if idx.AnchorPrice == nil || idx.PrevClose == nil {
			idx.Gaps = append(idx.Gaps, "缺原时点指数或冻结前收，不用后补价格替代。")
		}
		for _, l := range x.Judgement.Levels {
			if l.Low > 0 && l.Low <= l.High && l.Kind != "" {
				idx.Levels = append(idx.Levels, IntradayLevel{Kind: l.Kind, Low: l.Low, High: l.High})
			}
		}
		if len(idx.Levels) == 0 {
			idx.Gaps = append(idx.Gaps, "没有可核的结构化价位。")
		}
		r.Indices = append(r.Indices, idx)
	}
	tx, err := store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	var open bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_trading_day WHERE trade_date=?::DATE AND is_open AND fetched_at<=?)`, r.Day, asOf).Scan(&open); err != nil {
		return empty, err
	}
	var bars, daily []observedBar
	if open {
		bars, err = intradayBars(ctx, tx, r, codes, "30m", "sina")
		if err != nil {
			return empty, err
		}
		if !asOf.Before(closeAt) && r.ObserveAfter.Before(closeAt) {
			daily, err = intradayBars(ctx, tx, r, codes, "day", "hithink")
			if err != nil {
				return empty, err
			}
		}
	} else {
		r.Gaps = append(r.Gaps, "缺少截止前已知的开市日历。")
	}
	// Display progress is not part of the economic observation fingerprint.
	for _, end := range r.segments() {
		if end.After(r.AsOf) {
			r.NextEnd = &end
			break
		}
		r.Ended++
	}
	for i := range r.Indices {
		r.Indices[i].review(r, bars, daily)
	}
	facts, err := json.Marshal([]any{"intraday.v1", r.RunID, r.ObserveAfter, r.Indices, bars, daily, open})
	if err != nil {
		return empty, err
	}
	r.Version = digest(facts)
	return r, nil
}

func intradayBars(ctx context.Context, tx *sql.Tx, r IntradayReport, codes []string, freq, channel string) ([]observedBar, error) {
	rows, err := tx.QueryContext(ctx, projectBarSQL, "index", r.AsOf, false, codes, []string{r.Day}, freq, channel, "none")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bars []observedBar
	for rows.Next() {
		var b observedBar
		var skip any
		if err := rows.Scan(&b.Code, &skip, &b.End, &skip, &b.High, &b.Low, &b.Close, &skip, &skip, &skip, &skip, &skip, &skip); err != nil {
			return nil, err
		}
		if freq == "30m" && b.End.Add(-30*time.Minute).Before(r.ObserveAfter) {
			continue
		}
		b.End = b.End.UTC()
		bars = append(bars, b)
	}
	return bars, rows.Err()
}

func (r IntradayReport) segments() []time.Time {
	day := marketDay(r.Day)
	var ends []time.Time
	for _, minutes := range []int{600, 630, 660, 690, 810, 840, 870, 900} {
		end := day.Add(time.Duration(minutes) * time.Minute)
		if end.Add(-30 * time.Minute).Before(r.ObserveAfter) {
			continue
		}
		ends = append(ends, end)
	}
	return ends
}

func (idx *IntradayIndex) review(r IntradayReport, bars, daily []observedBar) {
	closeAt := marketDay(r.Day).Add(15 * time.Hour)
	for _, end := range r.segments() {
		idx.ExpectedSegments++
		for _, b := range bars {
			if b.Code != idx.Code || !b.End.Equal(end) || b.End.After(r.AsOf) {
				continue
			}
			idx.ObservedSegments++
			if idx.ObservedLow == nil || b.Low < *idx.ObservedLow {
				idx.ObservedLow = &b.Low
			}
			for j := range idx.Levels {
				idx.Levels[j].observe(b)
			}
			break
		}
	}
	if idx.ObservedLow != nil && idx.AnchorPrice != nil {
		idx.LowPctFromAnchor = new((*idx.ObservedLow / *idx.AnchorPrice - 1) * 100)
	}
	if !r.ObserveAfter.Before(closeAt) {
		idx.Status = "unknown"
		idx.Gaps = append(idx.Gaps, "完成时已收盘，没有可观察的后续行情。")
		return
	}
	if r.AsOf.Before(closeAt) {
		idx.Status = "pending"
		idx.Gaps = append(idx.Gaps, "尚未收盘，只列已经结束且可见的完整段。")
		return
	}
	for _, b := range daily {
		if b.Code == idx.Code && b.End.Equal(closeAt) {
			idx.Close = &b.Close
			break
		}
	}
	if idx.Close != nil && idx.PrevClose != nil {
		actual := (*idx.Close - *idx.PrevClose) / *idx.PrevClose * 100
		idx.ActualPct = &actual
		if idx.PointPct != nil {
			idx.DirectionHit = new((actual > 0) == (*idx.PointPct > 0) && (actual < 0) == (*idx.PointPct < 0))
			idx.IntervalHit = new(actual >= *idx.LowPct && actual <= *idx.HighPct)
		}
	}
	if idx.Close == nil {
		idx.Gaps = append(idx.Gaps, "未取得有效日收盘，不用分时末价替代。")
	}
	if idx.ExpectedSegments == 0 {
		idx.Gaps = append(idx.Gaps, "发布后不足一个完整半小时段。")
	} else if idx.ObservedSegments < idx.ExpectedSegments {
		idx.Gaps = append(idx.Gaps, "发布后有缺段，仅列已见价位，不推断完整路径。")
	}
	idx.Status = "complete"
	if len(idx.Gaps) > 0 {
		idx.Status = "partial"
	}
	if idx.Close == nil && idx.ObservedSegments == 0 {
		idx.Status = "unknown"
	}
}
