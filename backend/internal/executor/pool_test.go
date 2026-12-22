package executor

import (
	"context"
	"encoding/json"
	"hi-stock/backend/internal/storage"
	"strings"
	"testing"
)

func TestPoolReviewFixture(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(q string) {
		t.Helper()
		if _, e := store.OLTP.Exec(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(1,'workbench_pool_review')`)
	exec(`INSERT INTO agent(id,status) VALUES(7,'enabled')`)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id) VALUES(70,7,1,9)`)
	exec(`INSERT INTO workbench_pool_entry(id,pool,instrument_code,agent_id,agent_version_id,review_owner,status,evidence,invalidation,updated_at) VALUES(1,'attention','600001.SH',7,70,'source_agent','active','入池','跌破10','2026-12-07T00:00:00Z')`)
	exec(`INSERT INTO job_run(id,job_id,target_date,status,attempt_count,scope_key,formal,side_effect_policy) VALUES(1,1,'2026-12-07','running',1,'entry:1',0,'none'),(2,1,'2026-12-07','running',1,'global',1,'full'),(3,1,'2026-12-07','running',1,'global',1,'full')`)
	for _, q := range []string{`INSERT INTO market_trading_day(trade_date,is_open) VALUES('2026-12-04',true),('2026-12-07',true)`, `INSERT INTO market_instrument(id,code) VALUES(1,'600001.SH')`, `INSERT INTO market_bar(instrument_id,freq,bar_date,close,prev_close) VALUES(1,'day','2026-12-04',11,12),(1,'day','2026-12-07',9,11)`} {
		if _, e := store.OLAP.DB.ExecContext(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO workbench_pool_entry(id,pool,instrument_code,agent_id,agent_version_id,status,entry_origin,source_ref,updated_at) VALUES(2,'attention','600001.SH',7,70,'active','value_confirmed','value:2','2026-12-07T00:00:00Z')`)
	calls := 0
	decide := func(_ context.Context, _ *storage.Store, s poolSource) (poolVerdict, error) {
		calls++
		if s.ID != 1 || len(s.Facts) != 2 || s.Facts[0].Close != 9 || s.ReviewerID != 7 {
			t.Fatalf("bad frozen source: %+v", s)
		}
		if calls == 2 {
			exec(`UPDATE workbench_pool_entry SET updated_at='2026-12-07T01:00:00Z' WHERE id=1`)
		}
		return poolVerdict{Verdict: "invalidated", Reason: "收盘9跌破10", Evidence: []string{"2026-12-07 收盘9"}}, nil
	}
	h := poolHandler(store, decide)
	if _, e := h(ctx, 1, nil); e != nil {
		t.Fatal(e)
	}
	var status, raw string
	read := func(id int) {
		t.Helper()
		if e := store.OLTP.Reader.QueryRow(`SELECT status FROM workbench_pool_entry WHERE id=1`).Scan(&status); e != nil {
			t.Fatal(e)
		}
		if e := store.OLTP.Reader.QueryRow(`SELECT artifacts FROM job_run WHERE id=?`, id).Scan(&raw); e != nil {
			t.Fatal(e)
		}
	}
	read(1)
	if status != "active" || !strings.Contains(raw, `"stage":"settled"`) || !strings.Contains(raw, `"verdict":"invalidated"`) {
		t.Fatalf("single changed source or lost suggestion: %s %s", status, raw)
	}
	if _, e := h(ctx, 2, nil); e == nil {
		t.Fatal("expected partial")
	}
	read(2)
	if status != "active" || !strings.Contains(raw, "SOURCE_CHANGED") {
		t.Fatalf("CAS failed: %s %s", status, raw)
	}
	if _, e := h(ctx, 3, nil); e != nil {
		t.Fatal(e)
	}
	read(3)
	if status != "invalidated" || !json.Valid([]byte(raw)) {
		t.Fatalf("formal result missing: %s %s", status, raw)
	}
}
func TestPoolVerdictValidation(t *testing.T) {
	if validatePoolVerdict(poolVerdict{Verdict: "invalidated", Reason: "r"}) == nil {
		t.Fatal("missing evidence accepted")
	}
}
