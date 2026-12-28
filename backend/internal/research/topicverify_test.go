package research

import (
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestTopicVerify(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(501,'topic_fixture'); INSERT INTO research_topic(code,job_code,category,name) VALUES('fixture','topic_fixture','demo','demo')`)
	const code = "600001.SH"
	const d1 = "2025-12-22"
	const d2 = "2025-12-23"
	add := func(id, version, model, score int, day, verdict string, price float64) {
		cut := day + "T12:00:00Z"
		at := day + "T12:01:00Z"
		finish := day + "T12:02:00Z"
		exec(`INSERT INTO job_run(id,job_id,scope_key,target_date,analysis_at,finished_at,trigger_kind,attempt_count,formal,status) VALUES(?,501,'topic_fixture',?,?,?,'cron',1,1,'success')`, id, day, cut, finish)
		exec(`INSERT INTO research_daily_verdict(topic_code,symbol_code,trade_date,run_id,revision_no,close_price,recommend_score,verdict,summary_md,created_at) VALUES('fixture',?,?,?,?,?,?,?,'分数99，强烈买入',?)`, code, day, id, version, price, score, verdict, day+" 12:01:00")
		raw, _ := json.Marshal(topicReceipt{Topic: "fixture", Code: code, Day: day, Score: score, Verdict: verdict, Close: &price})
		exec(`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_version_id,model_id,received_at,content,digest) VALUES(?,'topic_fixture','main','topic_verdict','v1',1,2,?,?,?,?)`, id, model, at, string(raw), digest(raw))
	}
	add(1, 1, 11, 52, d1, "small_try", 48.75)
	add(2, 1, 14, 29, d2, "watch", 47.15)
	add(3, 2, 14, 99, d2, "worth_entry", 51)
	exec(`UPDATE job_run SET formal=0 WHERE id=3`)
	add(4, 3, 14, 10, d2, "avoid", 51)
	exec(`UPDATE job_run SET status='failed' WHERE id=4`)
	add(5, 4, 14, 98, d2, "worth_entry", 52)
	exec(`UPDATE job_run SET finished_at='2025-12-23T13:15:00Z' WHERE id=5`)
	add(6, 2, 14, 90, d1, "watch", 48.75)
	exec(`UPDATE job_run SET finished_at='2025-12-23T12:00:01Z' WHERE id=6`)
	_, err = s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind,created_at) VALUES (42,'600001.SH','stock','2025-01-01T00:00:00Z');
 INSERT INTO market_bar(instrument_id,bar_date,bar_time,freq,channel,adjustment,open,low,high,close,fetched_at) VALUES
 (42,'2025-12-22','2025-12-22T07:00:00Z','day','hithink','forward',47,45,55,49,'2025-12-22T09:00:00Z'),
 (42,'2025-12-23','2025-12-23T07:00:00Z','day','hithink','forward',47,45,55,47.15,'2025-12-23T09:00:00Z'),
 (42,'2025-12-23','2025-12-23T07:00:00Z','day','hithink','forward',47,45,55,52,'2025-12-23T12:00:01Z')`)
	if err != nil {
		t.Fatal(err)
	}
	asOf := marketDay(d2).Add(21 * time.Hour)
	for _, day := range []string{"", d2} {
		r, err := VerifyTopic(ctx, s, "fixture", day, asOf)
		if err != nil || r.Scored || r.Day != d2 || len(r.Items) != 1 {
			t.Fatal(r, err)
		}
		v := r.Items[0]
		if v.Current.RunID != 2 || v.Current.PriceStatus != "matched" || *v.Current.VerifiedClose != 47.15 || v.Previous == nil || v.Previous.RunID != 1 || v.Previous.PriceStatus != "mismatch" || !*v.Changed || *v.ScoreDelta != -23 || *v.SameVersion {
			t.Fatalf("%+v", v)
		}
	}
	r, err := VerifyTopic(ctx, s, "fixture", d1, marketDay(d1).Add(21*time.Hour))
	if err != nil || len(r.Items) != 1 || r.Items[0].Changed != nil || r.Items[0].ScoreDelta != nil {
		t.Fatal(r, err)
	}
	if _, err := VerifyTopic(ctx, s, "fixture", d2, marketDay(d2).Add(20*time.Hour)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, err := VerifyTopic(ctx, s, "fixture", "bad", asOf); !errors.Is(err, ErrTopicWindow) {
		t.Fatal(err)
	}
	exec(`UPDATE task_submission SET digest='bad' WHERE run_id=2`)
	r, err = VerifyTopic(ctx, s, "fixture", d2, asOf)
	if err != nil || len(r.Items) != 0 || len(r.Gaps) == 0 {
		t.Fatal(r, err)
	}
}
