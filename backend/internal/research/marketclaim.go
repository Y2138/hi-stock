package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"hi-stock/backend/internal/storage"
)

// MarketClaim preserves the original forecast and reference close, not the
// latest report for the day. Preopen and postclose share an observation date,
// but remain separate decisions, not two independent market events.
type MarketClaim struct {
	ID               string    `json:"id"`
	RunID            int64     `json:"run_id"`
	Kind             string    `json:"kind"`
	Code             string    `json:"code"`
	ForDate          string    `json:"for_date"`
	BaseDate         string    `json:"base_date"`
	PrevClose        float64   `json:"prev_close"`
	BaseRef          string    `json:"base_ref"`
	PublishedAt      time.Time `json:"published_at"`
	FinishedAt       time.Time `json:"finished_at"`
	LockedAt         time.Time `json:"locked_at"`
	CutoffAt         time.Time `json:"cutoff_at"`
	SnapshotID       int64     `json:"snapshot_id"`
	SnapshotDigest   string    `json:"snapshot_digest"`
	ModelID          int64     `json:"model_id"`
	AgentVersionID   int64     `json:"agent_version_id"`
	ParentRunID      int64     `json:"parent_run_id,omitempty"`
	PointPct         float64   `json:"point_pct"`
	LowPct           float64   `json:"low_pct"`
	HighPct          float64   `json:"high_pct"`
	UpProbabilityPct float64   `json:"up_probability_pct"`
	FactsRefs        []string  `json:"facts_refs"`
	EvidenceRefs     []string  `json:"evidence_refs"`
}

type frozenIndex struct {
	Code     string `json:"index_code"`
	Forecast *struct {
		Point *float64 `json:"point_pct"`
		Low   *float64 `json:"low_pct"`
		High  *float64 `json:"high_pct"`
		Up    *float64 `json:"up_probability_pct"`
	} `json:"close_forecast"`
	Facts    []string `json:"facts_refs"`
	Evidence []string `json:"evidence_refs"`
}
type indexBase struct {
	Code, Date, Freq, Ref string
	Close                 float64
	AvailableAt           time.Time `json:"available_at"`
}
type frozenMarket struct {
	Kind          string        `json:"kind"`
	ForDate       string        `json:"for_date"`
	Formal        bool          `json:"formal"`
	ArtifactClass string        `json:"artifact_class"`
	Indices       []frozenIndex `json:"indices"`
	Facts         []indexBase   `json:"facts"`
	IndexValues   []indexBase   `json:"index_values"`
	Freeze        struct {
		Rule, Kind     string
		RunID          int64     `json:"run_id"`
		SnapshotID     int64     `json:"snapshot_id"`
		ForDate        string    `json:"for_date"`
		ModelID        int64     `json:"model_id"`
		AgentVersionID int64     `json:"agent_version_id"`
		ParentRunID    int64     `json:"parent_run_id"`
		LockedAt       time.Time `json:"locked_at"`
		CutoffAt       time.Time `json:"cutoff_at"`
		Formal         bool
		Replay         *bool
	} `json:"forecast_freeze"`
}

// ReadMarketClaims pages original published runs. The cursor is for a scan,
// not a watermark: a lower run id can finish later than a higher one.
func ReadMarketClaims(ctx context.Context, store *storage.Store, afterRunID int64, limit int, asOf time.Time) ([]MarketClaim, int64, error) {
	return readMarketClaims(ctx, store, afterRunID, limit, asOf, false)
}

func readMarketClaims(ctx context.Context, store *storage.Store, afterRunID int64, limit int, asOf time.Time, onlyMissing bool) ([]MarketClaim, int64, error) {
	if store == nil || afterRunID < 0 || limit < 1 || limit > 1000 || asOf.IsZero() {
		return nil, afterRunID, errors.New("INVALID_MARKET_CLAIM_SCAN")
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT i.run_id,i.sub_kind,i.for_date,i.published_at,r.finished_at,r.evidence_cutoff_at,s.id,s.trade_date,s.digest_sha256,
 CASE WHEN i.sub_kind='preopen' THEN r.artifacts ELSE m.recap_json END,m.indices_json
 FROM analysis_run_index i JOIN job_run r ON r.id=i.run_id JOIN job_definition j ON j.id=r.job_id
 JOIN analysis_snapshot s ON s.id=i.snapshot_id AND s.run_id=r.id AND r.snapshot_id=s.id AND s.complete=1 AND s.domain='market' AND s.for_date=i.for_date
 LEFT JOIN market_analysis_result m ON m.run_id=i.run_id AND m.kind=i.sub_kind
 WHERE i.domain='market' AND i.formal=1 AND r.formal=1 AND i.trigger_kind='cron' AND r.trigger_kind='cron' AND r.attempt_count=1
 AND r.side_effect_policy='full' AND coalesce(r.evidence_replay_only,0)=0 AND i.status IN ('complete','partial') AND r.status IN ('success','partial')
 AND r.target_date=i.target_date AND i.run_id>? AND i.for_date IS NOT NULL AND s.trade_date IS NOT NULL AND length(s.digest_sha256)=64
 AND (NOT ? OR (SELECT count(*) FROM research_claim c WHERE c.run_id=i.run_id AND c.domain='market' AND c.for_date=i.for_date)<4)
 AND ((i.sub_kind='postclose' AND j.code='market_postclose_expectation' AND i.target_date=s.trade_date) OR
 (i.sub_kind='preopen' AND j.code='market_preopen_adjust' AND i.target_date=i.for_date)) ORDER BY i.run_id LIMIT ?`, afterRunID, onlyMissing, limit)
	if err != nil {
		return nil, afterRunID, err
	}
	defer rows.Close()
	out := []MarketClaim{}
	cursor := afterRunID
	for rows.Next() {
		var c MarketClaim
		var published, finished, cut, raw, indices sql.NullString
		if err := rows.Scan(&c.RunID, &c.Kind, &c.ForDate, &published, &finished, &cut, &c.SnapshotID, &c.BaseDate, &c.SnapshotDigest, &raw, &indices); err != nil {
			return nil, afterRunID, err
		}
		cursor = c.RunID
		c.PublishedAt, _ = time.Parse(time.RFC3339Nano, published.String)
		c.FinishedAt, _ = time.Parse(time.RFC3339Nano, finished.String)
		if c.FinishedAt.After(asOf) || c.PublishedAt.IsZero() || c.FinishedAt.Before(c.PublishedAt) {
			continue
		}
		body, err := store.Blobs.Resolve(raw.String)
		if err != nil {
			continue
		}
		var m frozenMarket
		if c.Kind == "preopen" {
			var envelope []frozenMarket
			if json.Unmarshal([]byte(body), &envelope) != nil || len(envelope) != 1 || envelope[0].Kind != "preopen" || envelope[0].ArtifactClass != "formal" {
				continue
			}
			m = envelope[0]
		} else {
			list, err := store.Blobs.Resolve(indices.String)
			if err != nil || json.Unmarshal([]byte(body), &m) != nil || json.Unmarshal([]byte(list), &m.Indices) != nil {
				continue
			}
			m.Facts = m.IndexValues
		}
		f := m.Freeze
		if !m.Formal || m.ForDate != c.ForDate || f.Rule != "index_close_v1" || f.Kind != c.Kind || f.RunID != c.RunID || f.SnapshotID != c.SnapshotID || f.ForDate != c.ForDate || !f.Formal || f.Replay == nil || *f.Replay || f.ModelID <= 0 || f.AgentVersionID <= 0 {
			continue
		}
		c.CutoffAt, c.LockedAt, c.ModelID, c.AgentVersionID, c.ParentRunID = f.CutoffAt, f.LockedAt, f.ModelID, f.AgentVersionID, f.ParentRunID
		cutoff, _ := time.Parse(time.RFC3339Nano, cut.String)
		if !cutoff.Equal(f.CutoffAt) || !c.beforeWindow() {
			continue
		}
		counts := map[string]int{}
		for _, x := range m.Indices {
			counts[x.Code]++
		}
		for _, x := range m.Indices {
			p := x.Forecast
			if counts[x.Code] != 1 || !slices.Contains([]string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}, x.Code) || p == nil || p.Point == nil || p.Low == nil || p.High == nil || p.Up == nil {
				continue
			}
			c.Code = x.Code
			c.BaseRef = "market_bar:" + x.Code + ":" + c.BaseDate
			if !slices.Contains(x.Facts, c.BaseRef) {
				continue
			}
			var bases []indexBase
			for _, b := range m.Facts {
				if b.Code == x.Code && b.Date == c.BaseDate && b.Freq == "day" && b.Ref == c.BaseRef {
					bases = append(bases, b)
				}
			}
			if len(bases) != 1 || bases[0].Close <= 0 || bases[0].AvailableAt.After(c.CutoffAt) || bases[0].AvailableAt.Before(marketDay(c.BaseDate).Add(15*time.Hour)) {
				continue
			}
			c.PrevClose = bases[0].Close
			c.FactsRefs = x.Facts
			c.EvidenceRefs = x.Evidence
			c.PointPct, c.LowPct, c.HighPct, c.UpProbabilityPct = *p.Point, *p.Low, *p.High, *p.Up
			if !c.validNumbers() {
				continue
			}
			c.ID = fmt.Sprintf("index_close_v1:%d:%s:%s", c.RunID, c.Code, c.ForDate)
			out = append(out, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, afterRunID, err
	}
	return out, cursor, nil
}

func marketDay(day string) time.Time {
	t, _ := time.ParseInLocation(time.DateOnly, day, barZone)
	return t
}
func (c MarketClaim) beforeWindow() bool {
	day, base := marketDay(c.ForDate), marketDay(c.BaseDate)
	return !day.IsZero() && !base.IsZero() && base.Before(day) && !c.CutoffAt.Before(base.Add(15*time.Hour)) && !c.PublishedAt.Before(c.CutoffAt) && !c.LockedAt.Before(c.CutoffAt) && !c.FinishedAt.Before(c.LockedAt) && !c.FinishedAt.Before(c.PublishedAt) && c.FinishedAt.Before(day.Add(9*time.Hour+30*time.Minute))
}
func (c MarketClaim) validNumbers() bool {
	return c.PrevClose > 0 && !math.IsInf(c.PrevClose, 0) && -100 <= c.LowPct && c.LowPct <= c.PointPct && c.PointPct <= c.HighPct && c.HighPct <= 100 && 0 <= c.UpProbabilityPct && c.UpProbabilityPct <= 100
}

type MarketOutcome struct {
	Status       string    `json:"status"`
	Reason       string    `json:"reason"`
	FactVersion  string    `json:"fact_version"`
	AvailableAt  time.Time `json:"available_at"`
	ActualPct    *float64  `json:"actual_pct"`
	ErrorPct     *float64  `json:"error_pct"`
	Brier        *float64  `json:"brier"`
	DirectionHit *bool     `json:"direction_hit"`
	IntervalHit  *bool     `json:"interval_hit"`
	Close        *float64  `json:"close"`
	Source       string    `json:"source"`
}

// Select the newest visible revision BEFORE checking quality. Do not use
// market_bar.prev_close: that field can be patched without dating the patch.
// One scan per page of decisions, not a complete market_bar scan per index
// and per forecast version. Group by observation keys, never by a last-write
// timestamp: same-time corrections, deletions and calendar repairs must count.
const observedIndexSQL = `WITH inputs AS (
 SELECT unnest($1::VARCHAR[]) AS code,unnest($2::VARCHAR[])::DATE AS base,unnest($3::VARCHAR[])::DATE AS target,unnest($4::INTEGER[]) AS expected),
 spans AS (SELECT DISTINCT base,target,expected FROM inputs),
 calendar AS (
 SELECT base,target,count(is_open) FILTER (WHERE isodow(trade_date)<=5)=expected AND count(*) FILTER(WHERE is_open)=2 AND count(*) FILTER(WHERE is_open AND trade_date IN (base,target))=2 AS verified,max(fetched_at) AS known
 FROM spans LEFT JOIN market_trading_day ON trade_date BETWEEN base AND target AND fetched_at<=$5 GROUP BY base,target,expected),
 latest AS (SELECT DISTINCT k.code,k.target,b.instrument_id,b.close,b.fetched_at
 FROM (SELECT DISTINCT code,target FROM inputs) k JOIN market_instrument i ON i.code=k.code JOIN market_bar b ON i.id=b.instrument_id AND b.bar_date=k.target
 WHERE i.kind='index' AND i.created_at<=$5 AND b.freq='day' AND b.channel='hithink' AND b.adjustment='none'
 AND b.bar_time BETWEEN (k.target::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((k.target+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.fetched_at BETWEEN ((k.target+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND $5
 QUALIFY dense_rank() OVER(PARTITION BY k.code,k.target ORDER BY b.fetched_at DESC)=1)
 SELECT x.code,x.base::VARCHAR,x.target::VARCHAR,c.verified,c.known,count(l.instrument_id),max(l.close),max(l.fetched_at)
 FROM (SELECT DISTINCT code,base,target FROM inputs) x JOIN calendar c USING(base,target) LEFT JOIN latest l USING(code,target) GROUP BY ALL`

func ObserveMarketClaim(ctx context.Context, db *sql.DB, c MarketClaim, asOf time.Time) (MarketOutcome, error) {
	out, err := observeMarketBatch(ctx, db, []MarketClaim{c}, asOf)
	if err != nil {
		return MarketOutcome{}, err
	}
	return out[0], nil
}

type indexKey struct{ code, base, target string }
type indexObservation struct {
	ok             bool
	n              int
	price          sql.NullFloat64
	fetched, known sql.NullTime
}

func observeMarketBatch(ctx context.Context, db *sql.DB, claims []MarketClaim, asOf time.Time) ([]MarketOutcome, error) {
	out := make([]MarketOutcome, len(claims))
	var codes, bases, targets []string
	var counts []int32
	for i, c := range claims {
		if db == nil || asOf.IsZero() || !c.beforeWindow() || !c.validNumbers() || c.FinishedAt.After(asOf) || c.Code == "" {
			return nil, errors.New("INVALID_MARKET_CLAIM")
		}
		due := marketDay(c.ForDate).Add(15 * time.Hour)
		if asOf.Before(due) {
			out[i] = MarketOutcome{Status: "pending", Reason: "before_close"}
			continue
		}
		// The A-share calendar may omit Saturday and Sunday. Every intervening
		// weekday still needs a known holiday flag, and both endpoints must be open.
		weekdays := 0
		for d := marketDay(c.BaseDate); d.Before(due); d = d.AddDate(0, 0, 1) {
			if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
				weekdays++
			}
		}
		codes = append(codes, c.Code)
		bases = append(bases, c.BaseDate)
		targets = append(targets, c.ForDate)
		counts = append(counts, int32(weekdays))
	}
	if len(codes) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, observedIndexSQL, codes, bases, targets, counts, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	facts := map[indexKey]indexObservation{}
	for rows.Next() {
		var k indexKey
		var f indexObservation
		if err := rows.Scan(&k.code, &k.base, &k.target, &f.ok, &f.known, &f.n, &f.price, &f.fetched); err != nil {
			return nil, err
		}
		facts[k] = f
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, c := range claims {
		if out[i].Status == "pending" {
			continue
		}
		f, ok := facts[indexKey{c.Code, c.BaseDate, c.ForDate}]
		if !ok {
			return nil, errors.New("MISSING_MARKET_OBSERVATION")
		}
		out[i] = f.evaluate(c)
	}
	return out, nil
}

func (f indexObservation) evaluate(c MarketClaim) MarketOutcome {
	ok, known, n, price, fetched := f.ok, f.known, f.n, f.price, f.fetched
	due := marketDay(c.ForDate).Add(15 * time.Hour)
	o := MarketOutcome{Status: "unknown", Source: "hithink", AvailableAt: fetched.Time.UTC()}
	if known.Time.After(o.AvailableAt) {
		o.AvailableAt = known.Time.UTC()
	}
	if o.AvailableAt.Before(due) {
		o.AvailableAt = due.UTC()
	}
	switch {
	case !ok:
		o.Reason = "calendar_unverified"
	case n == 0:
		o.Reason = "missing_close"
	case n != 1:
		o.Reason = "conflicting_close"
	case !price.Valid || price.Float64 <= 0 || math.IsInf(price.Float64, 0) || math.IsNaN(price.Float64):
		o.Reason = "invalid_close"
	default:
		actual := (price.Float64 - c.PrevClose) / c.PrevClose * 100
		if math.IsInf(actual, 0) || math.IsNaN(actual) {
			o.Reason = "invalid_return"
			break
		}
		direction := (actual > 0) == (c.PointPct > 0) && (actual < 0) == (c.PointPct < 0)
		covered := actual >= c.LowPct && actual <= c.HighPct
		residual := c.UpProbabilityPct / 100
		if actual > 0 {
			residual--
		}
		o.Close = &price.Float64
		o.ActualPct = &actual
		o.ErrorPct = new(actual - c.PointPct)
		o.Brier = new(residual * residual)
		o.DirectionHit = &direction
		o.IntervalHit = &covered
		o.Status = "mixed"
		if direction && covered {
			o.Status = "supported"
		} else if !direction && !covered {
			o.Status = "refuted"
		}
	}
	// A fresh retrieval of unchanged facts must not count as a revision.
	o.FactVersion = digest([]byte(fmt.Sprintf("index.day.v1|%s|%s|%s|%g|%s|%d|%t|%g|%s", c.Code, c.BaseDate, c.ForDate, c.PrevClose, o.Source, n, price.Valid, price.Float64, o.Reason)))
	return o
}
