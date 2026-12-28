package research

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestIntradayReview(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sqlExec := func(db *sql.DB, q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sqlExec(store.OLTP.Writer, `INSERT INTO job_run(id,formal,target_date,finished_at,evidence_cutoff_at,evidence_anchor_at,snapshot_id,status) VALUES(291,0,'2025-12-23','2025-12-23T03:56:20Z','2025-12-23T03:53:00Z','2025-12-23T03:30:00Z',86,'success');
 INSERT INTO analysis_snapshot(id,run_id,trade_date,for_date,domain,as_of) VALUES(86,291,'2025-12-23','2025-12-23','market','2025-12-23T03:30:00Z');
 INSERT INTO analysis_run_index(run_id,domain,sub_kind,session_phase,formal,target_date,for_date,snapshot_id,status,published_at,analysis_at) VALUES(291,'market','intraday','intraday',0,'2025-12-23','2025-12-23',86,'partial','2025-12-23T03:56:19Z','2025-12-23T03:30:00Z')`)
	meta := `{"as_of":"2025-12-23T03:30:00Z","for_date":"2025-12-23","formal":false,"index_values":[{"code":"000001.SH","freq":"morning","date":"2025-12-23","bar_time":"2025-12-23T03:30:00Z","ref":"market_bar:000001.SH:2025-12-23:morning","close":100,"prev_close":102}],"forecast_freeze":{"kind":"intraday","rule":"index_close_v1","run_id":291,"snapshot_id":86,"locked_at":"2025-12-23T03:56:19.9Z","cutoff_at":"2025-12-23T03:53:00Z","for_date":"2025-12-23","formal":false,"replay":false}}`
	indices := `[{"index_code":"000001.SH","facts_refs":["market_bar:000001.SH:2025-12-23:morning"],"close_forecast":{"point_pct":-1,"low_pct":-2,"high_pct":0},"judgement":{"levels":[{"kind":"确认","low":99,"high":100}]}}]`
	ref, _, err := store.Blobs.Put([]byte(indices))
	if err != nil {
		t.Fatal(err)
	}
	sqlExec(store.OLTP.Writer, `INSERT INTO market_analysis_result(run_id,kind,indices_json,recap_json) VALUES(291,'intraday',?,?)`, ref, meta)
	db := store.OLAP.DB
	sqlExec(db, `INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2025-12-23',true,'2025-12-22T00:00:00Z'); INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'000001.SH','index','2025-01-01T00:00:00Z')`)
	insert := func(freq, channel, end, seen string, lo, hi, close float64) {
		sqlExec(db, `INSERT INTO market_bar(instrument_id,bar_date,freq,channel,adjustment,bar_time,open,low,high,close,fetched_at) VALUES(1,'2025-12-23',?,?,'none',?::TIMESTAMPTZ,100,?,?,?,?::TIMESTAMPTZ)`, freq, channel, "2025-12-23T"+end+":00Z", lo, hi, close, "2025-12-23T"+seen+":00Z")
	}
	insert("30m", "sina", "03:30", "03:31", 5, 105, 100)
	insert("30m", "sina", "05:30", "05:31", 98, 102, 101)
	insert("30m", "sina", "06:00", "06:01", 99, 103, 102)
	insert("30m", "sina", "06:30", "06:31", 97, 100, 98)
	insert("30m", "sina", "07:00", "09:15", 97, 102, 101)
	insert("day", "hithink", "00:00", "09:15", 5, 105, 101)
	insert("day", "hithink", "00:00", "10:00", 5, 105, 103)
	read := func(iso string) IntradayReport {
		t.Helper()
		at, _ := time.Parse(time.RFC3339, "2025-12-23T"+iso+":00Z")
		r, e := IntradayReview(ctx, store, 291, at)
		if e != nil || len(r.Indices) != 1 {
			t.Fatal(r, e)
		}
		return r
	}
	lunch := read("04:00")
	if lunch.Ended != 0 || lunch.NextEnd == nil || lunch.NextEnd.In(barZone).Format("15:04") != "13:30" {
		t.Fatal(lunch)
	}
	boundary := read("05:30")
	if boundary.Ended != 1 || boundary.Indices[0].ObservedSegments != 0 {
		t.Fatal(boundary)
	}
	early := read("05:32").Indices[0]
	if early.Status != "pending" || early.ObservedSegments != 1 || early.ExpectedSegments != 4 || early.Levels[0].RecoveredAt != nil || !early.Levels[0].SameBarAmbiguous || early.Close != nil {
		t.Fatal(early)
	}
	partial := read("08:00").Indices[0]
	if partial.Status != "partial" || partial.ObservedSegments != 3 || partial.ActualPct != nil || partial.Levels[0].RecoveredAt == nil || partial.Levels[0].FellBackAt == nil {
		t.Fatal(partial)
	}
	full := read("09:30")
	if full.Ended != 4 || full.NextEnd != nil {
		t.Fatal(full)
	}
	v := full.Indices[0]
	if full.Formal || full.Scored || v.Status != "complete" || v.ObservedSegments != 4 || *v.ObservedLow != 97 || *v.PrevClose != 102 || *v.Close != 101 || !*v.DirectionHit || !*v.IntervalHit {
		t.Fatal(full)
	}
	if read("09:31").Version != full.Version {
		t.Fatal("unstable version")
	}
	corrected := read("10:30")
	if corrected.Version == full.Version || *corrected.Indices[0].DirectionHit || *corrected.Indices[0].IntervalHit {
		t.Fatal(corrected)
	}
	if _, err := IntradayReview(ctx, store, 291, marketDay("2025-12-23")); !errors.Is(err, ErrIntradayCutoff) {
		t.Fatal(err)
	}
	sqlExec(store.OLTP.Writer, `UPDATE job_run SET evidence_cutoff_at=NULL WHERE id=291`)
	if _, err := IntradayReview(ctx, store, 291, time.Now()); !errors.Is(err, ErrIntradayFreeze) {
		t.Fatal(err)
	}
}

func TestIntradayReassessmentDecision(t *testing.T) {
	s := Shadow{Scope: Scope{Grant: MarketGrant}, Reassessment: &Reassessment{Handle: "input", Baseline: map[string]float64{"000001.SH": -0.25}}, Evidence: map[string]Evidence{"output": {Analysis: &Analysis{}, Sources: map[string]string{"input": "frozen"}}}}
	f := Finding{Revision: &RevisionDecision{Code: "000001.SH", Choice: "maintain", Point: new(-0.25), Reason: "no change"}, Handles: []string{"output"}}
	if err := s.checkRevision(f); err != nil {
		t.Fatal(err)
	}
	f.Revision.Point = new(-0.42)
	if s.checkRevision(f) == nil {
		t.Fatal("silently changed point")
	}
	f.Revision.Choice = "adjust"
	if err := s.checkRevision(f); err != nil {
		t.Fatal(err)
	}
	f.Handles = []string{"other"}
	if s.checkRevision(f) == nil {
		t.Fatal("no input lineage")
	}
}

func TestIntradayPartialSegment(t *testing.T) {
	day := marketDay("2025-01-03")
	r := IntradayReport{Day: "2025-01-03", ObserveAfter: day.Add(10*time.Hour + time.Minute), AsOf: day.Add(18 * time.Hour)}
	x := IntradayIndex{Code: "X"}
	x.review(r, []observedBar{{Code: "X", End: day.Add(10*time.Hour + 30*time.Minute), Low: 1}, {Code: "X", End: day.Add(11 * time.Hour), Low: 2}}, nil)
	if x.ExpectedSegments != 6 || x.ObservedSegments != 1 || *x.ObservedLow != 2 {
		t.Fatal(x)
	}
}
