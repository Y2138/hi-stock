package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"time"

	"hi-stock/backend/internal/storage"
)

const EntryEvaluatorVersion = "entry.daily-range.v2"

// This is an observation of a quoted range, not a signal, fill or position.
type EntryClaim struct {
	ID            string    `json:"id"`
	RunID         int64     `json:"run_id"`
	EntryID       int64     `json:"entry_id"`
	SubmissionID  int64     `json:"submission_id"`
	ReceiptDigest string    `json:"receipt_digest"`
	Code          string    `json:"code"`
	Branch        string    `json:"branch"`
	Day           string    `json:"day"`
	ForDate       string    `json:"for_date"`
	Low           float64   `json:"low"`
	High          float64   `json:"high"`
	BaseClose     float64   `json:"base_close"`
	PublishedAt   time.Time `json:"published_at"`
	FinishedAt    time.Time `json:"finished_at"`
}

type EntryOutcome struct {
	Opening     string    `json:"opening,omitempty"`
	SinglePrice string    `json:"single_price,omitempty"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason"`
	Evaluator   string    `json:"evaluator"`
	Version     string    `json:"version"`
	Open        *float64  `json:"open"`
	High        *float64  `json:"high"`
	Low         *float64  `json:"low"`
	Close       *float64  `json:"close"`
	AvailableAt time.Time `json:"available_at"`
	Adjustment  string    `json:"adjustment"`
}

var entryBand = regexp.MustCompile(`^\s*([0-9]{1,6}(?:\.[0-9]{1,2})?)\s*[-–—~～至]\s*([0-9]{1,6}(?:\.[0-9]{1,2})?)\s*元?\s*$`)

// Never scan condition/invalidation/summary prose for numbers.
func parseEntryBand(zone string) (float64, float64, bool) {
	m := entryBand.FindStringSubmatch(zone)
	if m == nil {
		return 0, 0, false
	}
	lo, _ := strconv.ParseFloat(m[1], 64)
	hi, _ := strconv.ParseFloat(m[2], 64)
	return lo, hi, lo > 0 && hi >= lo
}

type entryCandidate struct {
	Code  string   `json:"code"`
	Board string   `json:"board_code"`
	Refs  []string `json:"evidence_refs"`
	Entry struct {
		Day  string `json:"target_date"`
		Zone string `json:"price_zone"`
	} `json:"entry"`
	Indicators []struct {
		Name, Unit, Value string
		Ref               string `json:"evidence_ref"`
		At                string `json:"observed_at"`
	} `json:"indicators"`
}

type entryPoolReceipt struct {
	Code    string `json:"code"`
	Board   string `json:"board_code"`
	Branch  string `json:"branch_id"`
	EntryID string `json:"entry_id"`
	Pooled  bool   `json:"pooled"`
}

// Page by original run, not by candidate. Only automatic admissions from the
// very same published branch count. A later manual adoption or renewal cannot
// replace its original plan, and unselected alternatives never become claims.
func ReadEntryClaims(ctx context.Context, store *storage.Store, afterRunID int64, limit int, asOf time.Time) ([]EntryClaim, int64, error) {
	if store == nil || afterRunID < 0 || limit < 1 || limit > 1000 || asOf.IsZero() {
		return nil, afterRunID, errors.New("INVALID_ENTRY_SCAN")
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx, `WITH runs AS (
 SELECT r.id,r.target_date,i.for_date,i.published_at,r.finished_at,r.evidence_anchor_at,r.evidence_cutoff_at,s.pool_receipts_json
 FROM job_run r JOIN job_definition j ON j.id=r.job_id JOIN analysis_run_index i ON i.run_id=r.id JOIN sector_analysis_result s ON s.run_id=r.id
 WHERE j.code='workbench_sector_analysis' AND r.id>? AND r.formal=1 AND i.formal=1 AND r.trigger_kind='cron' AND i.trigger_kind='cron' AND r.scope_key='global' AND r.side_effect_policy='full' AND r.session_phase='postclose'
 AND r.attempt_count=1 AND coalesce(r.evidence_replay_only,0)=0 AND r.status IN ('success','partial') AND i.domain='sector' AND i.sub_kind='postclose' AND i.status IN ('complete','partial') AND i.target_date=r.target_date AND i.for_date>i.target_date AND s.pool_receipts_json IS NOT NULL
 AND EXISTS(SELECT 1 FROM workbench_pool_entry p WHERE p.source_run_id=r.id AND p.pool='attention' AND p.entry_origin='postclose_auto') ORDER BY r.id LIMIT ?)
 SELECT r.id,r.target_date,r.for_date,r.published_at,r.finished_at,r.evidence_anchor_at,r.evidence_cutoff_at,r.pool_receipts_json,p.id,p.instrument_code,p.source_ref,p.agent_id,p.agent_version_id,t.id,t.branch_id,t.content,t.digest,t.received_at,f.received_at,f.content,f.digest
 FROM runs r JOIN workbench_pool_entry p ON p.source_run_id=r.id AND p.pool='attention' AND p.entry_origin='postclose_auto' AND p.entry_date=r.target_date
 JOIN task_submission t ON t.id=(SELECT max(v.id) FROM task_submission v WHERE v.run_id=r.id AND v.branch_id='agent:'||p.agent_id AND v.stage='sector_candidates' AND v.schema_version='v1')
 AND t.task_code='workbench_sector_analysis' AND t.agent_id=p.agent_id AND t.agent_version_id=p.agent_version_id
 JOIN task_submission f ON f.run_id=r.id AND f.branch_id=t.branch_id AND f.stage='sector_complete' AND f.schema_version='v1' AND f.task_code=t.task_code AND f.agent_id=t.agent_id AND f.agent_version_id=t.agent_version_id AND f.model_id=t.model_id AND f.id>t.id
 WHERE t.content IS NOT NULL AND t.digest IS NOT NULL AND f.content IS NOT NULL AND f.digest IS NOT NULL AND p.source_ref IS NOT NULL
 UNION ALL SELECT id,'','','','','','','',0,'','',0,0,0,'','','','','','','' FROM runs ORDER BY 1,9`, afterRunID, limit)
	if err != nil {
		return nil, afterRunID, err
	}
	defer rows.Close()
	out := []EntryClaim{}
	cursor := afterRunID
	for rows.Next() {
		var c EntryClaim
		var agent, version int64
		var published, finished, anchor, cut, taken, accepted sql.NullString
		var pooled, source, content, complete, completeDigest string
		if err := rows.Scan(&c.RunID, &c.Day, &c.ForDate, &published, &finished, &anchor, &cut, &pooled, &c.EntryID, &c.Code, &source, &agent, &version, &c.SubmissionID, &c.Branch, &content, &c.ReceiptDigest, &taken, &accepted, &complete, &completeDigest); err != nil {
			return nil, afterRunID, err
		}
		cursor = c.RunID
		if c.EntryID == 0 {
			continue
		} // Cursor row: even a run with no usable receipts advances the page.
		c.PublishedAt, _ = time.Parse(time.RFC3339Nano, published.String)
		c.FinishedAt, _ = time.Parse(time.RFC3339Nano, finished.String)
		closeAt := marketDay(c.Day).Add(15 * time.Hour)
		anchored, _ := time.Parse(time.RFC3339Nano, anchor.String)
		cutoff, _ := time.Parse(time.RFC3339Nano, cut.String)
		submitted, _ := time.Parse(time.RFC3339Nano, taken.String)
		done, _ := time.Parse(time.RFC3339Nano, accepted.String)
		if !anchored.Equal(closeAt) || cutoff.Before(closeAt) || submitted.Before(cutoff) || done.Before(submitted) || c.PublishedAt.Before(done) || c.FinishedAt.Before(c.PublishedAt) || c.FinishedAt.After(asOf) || !c.FinishedAt.Before(marketDay(c.ForDate).Add(9*time.Hour+30*time.Minute)) || !disclosureStock.MatchString(c.Code) {
			continue
		}
		body, err := store.Blobs.Resolve(content)
		if err != nil || digest([]byte(body)) != c.ReceiptDigest {
			continue
		}
		final, err := store.Blobs.Resolve(complete)
		if err != nil || digest([]byte(final)) != completeDigest {
			continue
		}
		receipts, err := store.Blobs.Resolve(pooled)
		if err != nil {
			continue
		}
		var pool []entryPoolReceipt
		var batch struct {
			Stage      string
			Candidates []entryCandidate
		}
		var end struct {
			Stage string
			Count int `json:"candidates_count"`
		}
		if json.Unmarshal([]byte(body), &batch) != nil || json.Unmarshal([]byte(final), &end) != nil || json.Unmarshal([]byte(receipts), &pool) != nil || batch.Stage != "candidates" || end.Stage != "complete" || end.Count != len(batch.Candidates) {
			continue
		}
		var matches []entryCandidate
		for _, v := range batch.Candidates {
			if v.Code == c.Code {
				matches = append(matches, v)
			}
		}
		if len(matches) != 1 {
			continue
		}
		p := matches[0]
		if p.Board == "" || p.Entry.Day != c.ForDate || source != fmt.Sprintf("sector:%d:%d:%d:%s:%s", c.RunID, agent, version, p.Board, c.Code) || !slices.ContainsFunc(pool, func(e entryPoolReceipt) bool {
			return e.Pooled && e.Branch == c.Branch && e.Board == p.Board && e.Code == c.Code && e.EntryID == strconv.FormatInt(c.EntryID, 10)
		}) {
			continue
		}
		var ok bool
		c.Low, c.High, ok = parseEntryBand(p.Entry.Zone)
		if !ok {
			continue
		}
		ref := "market_bar:" + c.Code + ":" + c.Day
		if !slices.Contains(p.Refs, ref) {
			continue
		}
		for _, v := range p.Indicators {
			if v.Name == "收盘价" && v.Unit == "元" && v.Ref == ref {
				at, _ := time.Parse(time.RFC3339Nano, v.At)
				if at.Equal(anchored) {
					c.BaseClose, _ = strconv.ParseFloat(v.Value, 64)
				}
			}
		}
		if !(c.BaseClose > 0) || math.IsInf(c.BaseClose, 0) {
			continue
		}
		c.ID = fmt.Sprintf("entry:%d:%d:%d", c.RunID, c.EntryID, c.SubmissionID)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, afterRunID, err
	}
	return out, cursor, nil
}

func (o EntryOutcome) verdict(c EntryClaim, status, reason string) (EntryOutcome, error) {
	o.Status, o.Reason = status, reason
	data, err := json.Marshal([]any{EntryEvaluatorVersion, c, status, reason, o.Adjustment, o.Open, o.High, o.Low, o.Close, o.Opening, o.SinglePrice})
	if err != nil {
		return EntryOutcome{}, err
	}
	o.Version = digest(data)
	return o, nil
}

// An overlapping OHLC envelope does not prove that a trade occurred at any
// price in the band. In particular we never convert this to a fill or a win.
func EvaluateEntry(ctx context.Context, db *sql.DB, c EntryClaim, asOf time.Time) (EntryOutcome, error) {
	o := EntryOutcome{Evaluator: EntryEvaluatorVersion}
	base, target := marketDay(c.Day), marketDay(c.ForDate)
	if db == nil || !disclosureStock.MatchString(c.Code) || base.IsZero() || target.IsZero() || !base.Before(target) || target.Sub(base) > 31*24*time.Hour || c.PublishedAt.Before(base.Add(15*time.Hour)) || c.FinishedAt.Before(c.PublishedAt) || !c.FinishedAt.Before(target.Add(9*time.Hour+30*time.Minute)) || asOf.Before(c.FinishedAt) || !(c.Low > 0 && c.Low <= c.High && c.BaseClose > 0) {
		return o, errors.New("INVALID_ENTRY_CLAIM")
	}
	if asOf.Before(target.Add(15 * time.Hour)) {
		return o.verdict(c, "pending", "awaiting_close")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return o, err
	}
	defer tx.Rollback()
	var adjacent bool
	var calendar sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT bool_and(CASE WHEN d IN ($1::DATE,$2::DATE) THEN coalesce(t.is_open,false) WHEN isodow(d)<=5 THEN NOT coalesce(t.is_open,true) ELSE NOT coalesce(t.is_open,false) END),max(t.fetched_at)
 FROM generate_series($1::DATE,$2::DATE,INTERVAL 1 DAY) days(d) LEFT JOIN market_trading_day t ON t.trade_date=d AND t.fetched_at<=$3`, c.Day, c.ForDate, asOf).Scan(&adjacent, &calendar)
	if err != nil {
		return o, err
	}
	o.AvailableAt = calendar.Time.UTC()
	if !adjacent {
		return o.verdict(c, "unknown", "calendar_unverified")
	}
	// Use a single known basis for the pair. A raw bar cannot be replaced with
	// a forward series after a raw correction invalidated the target day.
	var raw bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.kind='stock' AND i.code=? AND b.freq='day' AND b.channel='hithink' AND b.bar_date=?::DATE AND b.fetched_at<=? AND b.adjustment='none')`, c.Code, c.ForDate, asOf).Scan(&raw)
	if err != nil {
		return o, err
	}
	o.Adjustment = "forward"
	if raw {
		o.Adjustment = "none"
	}
	rows, err := tx.QueryContext(ctx, projectBarSQL, "stock", asOf, false, []string{c.Code}, []string{c.Day, c.ForDate}, "day", "hithink", o.Adjustment)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	var verified, found bool
	for rows.Next() {
		var day string
		var ignored, volume any
		var open, high, low, close float64
		var stamp, available time.Time
		var ex bool
		if err := rows.Scan(&ignored, &day, &ignored, &open, &high, &low, &close, &volume, &ignored, &ignored, &stamp, &ex, &available); err != nil {
			return o, err
		}
		if available.After(o.AvailableAt) {
			o.AvailableAt = available.UTC()
		}
		if volume == nil {
			return o.verdict(c, "unknown", "no_valid_bar")
		}
		if !raw && stamp.In(barZone).Format(time.DateOnly) != day {
			return o.verdict(c, "unknown", "adjustment_unverified")
		}
		if day == c.Day {
			if verified || stamp.After(c.PublishedAt) || math.Abs(close-c.BaseClose) > 1e-6 {
				return o.verdict(c, "unknown", "adjustment_unverified")
			}
			verified = true
			continue
		}
		if day != c.ForDate || found || ex || !verified {
			return o.verdict(c, "unknown", "adjustment_unverified")
		}
		found = true
		o.Open, o.High, o.Low, o.Close = &open, &high, &low, &close
	}
	if err := rows.Err(); err != nil {
		return o, err
	}
	if !found {
		return o.verdict(c, "unknown", "no_valid_bar")
	}
	o.Opening = "inside"
	switch {
	case *o.Open > c.High && c.BaseClose < c.Low:
		o.Opening = "cross_above"
	case *o.Open < c.Low && c.BaseClose > c.High:
		o.Opening = "cross_below"
	case *o.Open > c.High:
		o.Opening = "above"
	case *o.Open < c.Low:
		o.Opening = "below"
	}
	// A flat bar alone cannot identify an exchange limit. Require an exact
	// closing event with matching price, no reported opening and no conflict.
	if *o.Low == *o.High {
		o.SinglePrice = "unverified"
		var count int
		var kind sql.NullString
		var price sql.NullFloat64
		var opened sql.NullInt64
		var fetched sql.NullTime
		err := tx.QueryRowContext(ctx, `SELECT count(*),min(e.event_type),min(e.event_price),min(e.open_count),max(e.fetched_at) FROM market_limit_event e JOIN market_instrument i ON i.id=e.instrument_id WHERE i.kind='stock' AND i.code=? AND e.trade_date=?::DATE AND e.fetched_at BETWEEN ? AND ? AND (e.first_event_time IS NULL OR e.first_event_time<=e.fetched_at) AND (e.last_event_time IS NULL OR e.last_event_time<=e.fetched_at)`, c.Code, c.ForDate, target.Add(15*time.Hour), asOf).Scan(&count, &kind, &price, &opened, &fetched)
		if err != nil {
			return o, err
		}
		if count == 1 && price.Valid && math.Abs(price.Float64-*o.Close) < 1e-6 && opened.Valid && opened.Int64 == 0 && (kind.String == "up" && *o.Close > c.BaseClose || kind.String == "down" && *o.Close < c.BaseClose) {
			o.SinglePrice = kind.String
			if fetched.Time.After(o.AvailableAt) {
				o.AvailableAt = fetched.Time.UTC()
			}
		}
	}
	if *o.Low > c.High {
		return o.verdict(c, "not_triggered", "above_zone")
	}
	if *o.High < c.Low {
		return o.verdict(c, "not_triggered", "below_zone")
	}
	return o.verdict(c, "observed", "overlap")
}
