package research

import (
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestConceptSnapshot(t *testing.T) {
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
	exec(`INSERT INTO market_concept(id,source,source_code,created_at) VALUES(1,'hithink','885742.TI','2025-01-01T00:00:00Z')`)
	for i, c := range []string{"600000.SH", "600001.SH"} {
		exec(`INSERT INTO market_concept_snapshot(id,concept_id,revision_no,member_count,effective_date,observed_at,available_at,created_at,content_sha256) VALUES(?,1,?,1,'2025-01-02','2025-01-02T00:00:00Z',?,'2025-01-02T00:00:00Z',?)`, i+1, i+1, []string{"2025-01-02T00:00:00Z", "2025-01-02T01:00:00.000001Z"}[i], digest([]byte(c)))
	}
	if _, err = s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind,created_at,updated_at) VALUES(1,'600000.SH','stock','2025-01-01','2025-01-03'),(2,'600001.SH','stock','2025-01-01','2025-01-03'); INSERT INTO market_concept_snapshot_member(id,snapshot_id,member_instrument_id,created_at) VALUES(1,1,1,'2025-01-02T00:00:00Z'),(2,2,2,'2025-01-02T01:00:01Z')`); err != nil {
		t.Fatal(err)
	}
	check := func(delta time.Duration, code string) {
		t.Helper()
		m, e := ConceptSnapshot(ctx, s, "885742.TI", marketDay("2025-01-02").Add(9*time.Hour+delta))
		if e != nil || code != "" && (len(m.Members) != 1 || m.Members[0] != code) || code == "" && len(m.Members) > 0 {
			t.Fatal(m, e)
		}
	}
	check(0, "600000.SH")
	check(time.Microsecond, "")
	check(time.Second, "600001.SH")
	exec(`UPDATE market_concept_snapshot SET effective_date=NULL WHERE id=1`)
	check(0, "")
	check(time.Second, "600001.SH")
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2025-01-03',true,'2025-01-02');INSERT INTO market_bar(instrument_id,bar_date,bar_time,freq,channel,adjustment,open,low,high,close,volume,volume_unit,fetched_at) SELECT id,'2025-01-03','2025-01-03','day','hithink','forward',10,9,11,10,100,'股','2025-01-03T08:00:00Z' FROM market_instrument`); err != nil {
		t.Fatal(err)
	}
	scope := Scope{RunID: 1, Attempt: 1, At: marketDay("2025-01-03").Add(18 * time.Hour), Branch: "trend", Grant: TrendGrant}
	session, err := NewSession(s, scope)
	if err != nil {
		t.Fatal(err)
	}
	p, err := session.BoardBars(ctx, "concept", "885742.TI", 1)
	if err != nil || p.Rows != 1 || p.Table.Rows[0][0] != "600001.SH" || session.Manifest()[p.Handle].Cohort.Batch != 2 {
		t.Fatal(p, err)
	}
	scope.Grant = MarketGrant
	other, _ := NewSession(s, scope)
	if _, err := other.BoardBars(ctx, "concept", "885742.TI", 1); err == nil {
		t.Fatal("market scope accepted")
	}
	exec(`UPDATE market_concept_snapshot SET content_sha256=? WHERE id=2`, digest([]byte("600002.SH")))
	check(time.Second, "")
	if _, err := session.BoardBars(ctx, "concept", "885742.TI", 1); err == nil || len(session.Manifest()) != 1 {
		t.Fatal("invalid member set widened")
	}
	src := Shadow{Scope: session.scope, Evidence: session.Manifest(), AgentVersion: 12, ModelID: 14}
	replay := func() error {
		dst := Shadow{Scope: src.Scope, AgentVersion: 12, ModelID: 14}
		dst.Scope.RunID = 2
		child, err := NewSession(s, dst.Scope)
		if err != nil {
			return err
		}
		_, err = child.SeedFrozen(ctx, &dst, src)
		return err
	}
	if err := replay(); err != nil {
		t.Fatal("frozen cohort must not require current identity", err)
	}
	e := src.Evidence[p.Handle]
	e.Request.Codes[0] = "600002.SH"
	if err := replay(); err == nil {
		t.Fatal("different allowlist accepted")
	}
	e.Cohort.Version = digest([]byte("600002.SH"))
	if err := replay(); err == nil {
		t.Fatal("row outside updated allowlist accepted")
	}
}
