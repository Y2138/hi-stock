package research

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"hi-stock/backend/internal/storage"
)

// Reassessment is a read of two already frozen inputs. Never call
// IntradayReview here: that projection includes the subsequent path and close.
type Reassessment struct {
	AgentVersion int64              `json:"agent_version,omitempty"`
	ModelID      int64              `json:"model_id,omitempty"`
	Source       int64              `json:"source"`
	Prior        int64              `json:"prior"`
	Anchor       time.Time          `json:"anchor"`
	PriorAnchor  time.Time          `json:"prior_anchor"`
	Cutoff       time.Time          `json:"cutoff"`
	Day          string             `json:"day"`
	Historical   bool               `json:"historical"`
	Handle       string             `json:"handle"`
	Baseline     map[string]float64 `json:"baseline"`
}
type RevisionDecision struct {
	Code   string   `json:"code"`
	Choice string   `json:"choice"`
	Point  *float64 `json:"point_pct"`
	Reason string   `json:"reason"`
}
type frozenQuote struct {
	Code, Date, Freq       string
	BarTime                time.Time `json:"bar_time"`
	Open, High, Low, Close float64
	Prev                   float64 `json:"prev_close"`
}
type timeSlice struct {
	ID                   int64
	Day                  string
	At, Known, Completed time.Time
	Agent, Model         int64
	Quotes               map[string]frozenQuote
	Points               map[string]float64
}

var ErrNoPair = errors.New("缺少同日同角色同模型的前后两份可比盘中记录")

func readSlice(ctx context.Context, store *storage.Store, id int64, prior bool) (timeSlice, error) {
	var x timeSlice
	var raw, anchor, cutoff, finished, indices, published string
	var snap int64
	// Never retrieve the current forecast or any assessment labels as input.
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.run_id,i.target_date,r.evidence_anchor_at,r.evidence_cutoff_at,r.finished_at,s.id,m.recap_json,CASE WHEN ? THEN m.indices_json ELSE '[]' END,i.published_at
 FROM analysis_run_index i JOIN job_run r ON r.id=i.run_id JOIN analysis_snapshot s ON s.id=i.snapshot_id AND s.run_id=r.id AND r.snapshot_id=s.id JOIN market_analysis_result m ON m.run_id=i.run_id
 WHERE i.run_id=? AND i.domain='market' AND i.sub_kind='intraday' AND m.kind='intraday' AND r.target_date=i.target_date AND i.target_date=i.for_date AND s.trade_date=i.target_date AND s.domain='market' AND r.status IN ('success','partial') AND i.status IN ('complete','partial') AND r.attempt_count=1 AND r.scope_key='global' AND r.session_phase='intraday' AND i.session_phase='intraday' AND i.analysis_at=s.as_of AND s.for_date=i.for_date AND coalesce(r.evidence_replay_only,0)=0`, prior, id).Scan(&x.ID, &x.Day, &anchor, &cutoff, &finished, &snap, &raw, &indices, &published)
	if err != nil {
		return x, ErrNoPair
	}
	x.At, _ = time.Parse(time.RFC3339Nano, anchor)
	x.Known, _ = time.Parse(time.RFC3339Nano, cutoff)
	x.Completed, _ = time.Parse(time.RFC3339Nano, finished)
	pub, err := time.Parse(time.RFC3339Nano, published)
	if err != nil || pub.Before(x.Known) || pub.After(x.Completed) {
		return x, ErrNoPair
	}
	body, err := store.Blobs.Resolve(raw)
	if err != nil {
		return x, ErrNoPair
	}
	var meta struct {
		frozenMarket
		AsOf   time.Time     `json:"as_of"`
		Values []frozenQuote `json:"index_values"`
	}
	if json.Unmarshal([]byte(body), &meta) != nil {
		return x, ErrNoPair
	}
	f := meta.Freeze
	if f.Rule != "index_close_v1" || f.Replay == nil || *f.Replay || f.RunID != id || f.SnapshotID != snap || f.Kind != "intraday" || f.ForDate != x.Day || !x.At.Equal(meta.AsOf) || !x.Known.Equal(f.CutoffAt) || x.At.After(x.Known) || f.LockedAt.Before(x.Known) || x.Completed.Before(f.LockedAt) || x.At.Before(marketDay(x.Day).Add(9*time.Hour+30*time.Minute)) || !x.Completed.Before(marketDay(x.Day).Add(15*time.Hour)) {
		return x, ErrNoPair
	}
	x.Agent, x.Model = f.AgentVersionID, f.ModelID
	x.Quotes = map[string]frozenQuote{}
	x.Points = map[string]float64{}
	for _, q := range meta.Values {
		if !slices.Contains([]string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}, q.Code) || q.Date != x.Day || q.Freq != "quote" && q.Freq != "morning" || q.BarTime.After(x.At) || x.At.Sub(q.BarTime) > 5*time.Minute || q.Prev <= 0 || q.Low <= 0 || q.Close < q.Low || q.Close > q.High || q.Open < q.Low || q.Open > q.High {
			continue
		}
		if _, dup := x.Quotes[q.Code]; dup {
			return x, ErrNoPair
		}
		x.Quotes[q.Code] = q
	}
	if prior {
		data, err := store.Blobs.Resolve(indices)
		var list []frozenIndex
		if err != nil || json.Unmarshal([]byte(data), &list) != nil {
			return x, ErrNoPair
		}
		for _, v := range list {
			if v.Forecast != nil && v.Forecast.Point != nil {
				if _, dup := x.Points[v.Code]; dup {
					return x, ErrNoPair
				}
				x.Points[v.Code] = *v.Forecast.Point
			}
		}
	}
	return x, nil
}
func ReassessmentInputs(ctx context.Context, store *storage.Store, id int64, now time.Time) (Reassessment, Table, error) {
	var r Reassessment
	var t Table
	x, err := readSlice(ctx, store, id, false)
	if err != nil || x.Completed.After(now) {
		return r, t, ErrNoPair
	}
	var prev int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.run_id FROM analysis_run_index i JOIN job_run r ON r.id=i.run_id WHERE i.domain='market' AND i.sub_kind='intraday' AND i.target_date=? AND r.scope_key='global' AND r.status IN ('success','partial') AND i.status IN ('complete','partial') AND julianday(i.analysis_at)<julianday(?) AND julianday(r.finished_at)<=julianday(?) ORDER BY julianday(i.analysis_at) DESC,i.run_id DESC LIMIT 1`, x.Day, x.At.Format(time.RFC3339Nano), x.Known.Format(time.RFC3339Nano)).Scan(&prev); err != nil {
		return r, t, ErrNoPair
	}
	p, err := readSlice(ctx, store, prev, true)
	if err != nil || p.Day != x.Day || p.Completed.After(x.Known) || !p.At.Before(x.At) || p.Model != x.Model || p.Agent != x.Agent || p.Agent <= 0 || p.Model <= 0 {
		return r, t, ErrNoPair
	}
	r = Reassessment{Source: id, Prior: prev, Anchor: x.At, PriorAnchor: p.At, Cutoff: x.Known, Day: x.Day, Historical: !now.Before(marketDay(x.Day).Add(15*time.Hour)) || now.Sub(x.Known) > 10*time.Minute, Baseline: map[string]float64{}}
	r.AgentVersion, r.ModelID = x.Agent, x.Model
	t.Columns = []string{"code", "prev_close", "prior_price", "price", "prior_low", "low", "prior_high", "high", "prior_point_pct"}
	t.Types = []string{"VARCHAR", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE"}
	for _, code := range []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"} {
		a, b := p.Quotes[code], x.Quotes[code]
		point, ok := p.Points[code]
		if !ok || a.Prev <= 0 || a.Prev != b.Prev || !b.BarTime.After(a.BarTime) {
			continue
		}
		r.Baseline[code] = point
		t.Rows = append(t.Rows, []any{code, a.Prev, a.Close, b.Close, a.Low, b.Low, a.High, b.High, point})
	}
	if _, ok := r.Baseline["000001.SH"]; !ok {
		return r, t, ErrNoPair
	}
	return r, t, nil
}
func (s *Session) SeedReassessment(ctx context.Context, sh *Shadow, r Reassessment, t Table) (Preview, error) {
	if s.scope != sh.Scope || s.scope.Grant != MarketGrant || !r.Cutoff.Equal(s.scope.At) || len(s.entries) != 0 {
		return Preview{}, ErrNoPair
	}
	p, err := s.save(ctx, Evidence{}, t, time.Now())
	if err != nil {
		return Preview{}, err
	}
	r.Handle = p.Handle
	sh.Reassessment = &r
	sh.ForDate = r.Day
	return p, nil
}
func (s *Shadow) checkRevision(f Finding) error {
	r := s.Reassessment
	d := f.Revision
	if r == nil && d == nil {
		return nil
	}
	if s.Scope.Grant != MarketGrant || r == nil || d == nil || d.Point == nil || *d.Point < -100 || *d.Point > 100 || d.Reason == "" || len(d.Reason) > 1200 || f.Hypothesis != nil || f.Forecast != nil || len(f.CaseUses) != 0 {
		return errors.New("SUBMISSION_REJECTED: 需要独立的盘中改判与原因")
	}
	before, ok := r.Baseline[d.Code]
	if !ok || d.Code != "000001.SH" || d.Choice != "maintain" && d.Choice != "adjust" || (before == *d.Point) != (d.Choice == "maintain") {
		return errors.New("SUBMISSION_REJECTED: 维持须与原预测完全相同，调整须给出新点预测")
	}
	for _, h := range f.Handles {
		e := s.Evidence[h]
		if e.Analysis != nil && e.Sources[r.Handle] != "" {
			return nil
		}
	}
	return errors.New("SUBMISSION_REJECTED: 需引用直接比较前后时点的计算结果")
}
