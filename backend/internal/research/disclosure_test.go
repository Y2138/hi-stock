package research

import (
	"context"
	"fmt"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestDisclosureEventWindow(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := func(day string) time.Time {
		d, e := time.ParseInLocation(time.DateOnly, day, barZone)
		if e != nil {
			t.Fatal(e)
		}
		return d.Add(12 * time.Hour)
	}
	c := DisclosureClaim{Code: "600001.SH", ReportPeriod: "2026-09-30", ForDate: "2026-10-31", PublishedAt: at("2026-10-01")}
	add := func(id int, notice, day, kind, period, fetch string) {
		t.Helper()
		stamp := at(fetch).UTC().Format(time.RFC3339Nano)
		if _, e := s.OLTP.Exec(ctx, `INSERT INTO market_fetch_run(id,channel,scope,finished_at) VALUES(?,'cninfo_stock',?,?)`, id, fmt.Sprintf(`{"date":%q,"status":"success"}`, day), stamp); e != nil {
			t.Fatal(e)
		}
		if _, e := s.OLTP.Exec(ctx, `INSERT INTO company_disclosure(id,code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES(?,?,?,?,?,?,?,?,?,?)`, id, c.Code, notice, day, fmt.Sprintf("报告%d", id), "https://static.cninfo.com.cn/finalpage/"+day+"/"+notice+".pdf", kind, period, stamp, id); e != nil {
			t.Fatal(e)
		}
	}
	check := func(day, status, reason string, n int) DisclosureOutcome {
		t.Helper()
		o, e := EvaluateDisclosure(ctx, s.OLTP.Reader, c, at(day))
		if e != nil || o.Status != status || o.Reason != reason || len(o.Events) != n || o.Version == "" {
			t.Fatal(e, o)
		}
		return o
	}
	check("2026-10-31", "pending", "awaiting_deadline", 0)
	empty := check("2026-11-01", "unknown", "no_verified_directory_evidence", 0)
	add(1, "10", "2026-10-31", "report", c.ReportPeriod, "2026-11-04")
	add(2, "11", "2026-11-02", "correction", c.ReportPeriod, "2026-11-02")
	add(3, "20", "2026-10-28", "report", "2026-06-30", "2026-10-29")
	if check("2026-11-01", "unknown", "no_verified_directory_evidence", 0).Version != empty.Version {
		t.Fatal("leaked future evidence")
	}
	check("2026-11-02", "unknown", "no_verified_directory_evidence", 0)
	check("2026-11-03", "unknown", "correction_without_original", 1)
	original := check("2026-11-04", "supported", "report_listed", 2)
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO disclosure_text(disclosure_id,page_count,pdf_ref,text_ref,fetched_at,fetch_run_id) VALUES(1,2,'pdf','text',?,3)`, at("2026-11-06").UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if prior := check("2026-11-05", "supported", "report_listed", 2); prior.Version != original.Version || prior.Events[0].TextIndexed {
		t.Fatal(prior)
	}
	indexed := check("2026-11-06", "supported", "report_listed", 2)
	if !indexed.Events[0].TextIndexed || indexed.Events[1].TextIndexed || indexed.Version == original.Version {
		t.Fatal(indexed)
	}
	c.PublishedAt = at("2026-10-31")
	c.ForDate = "2026-11-01"
	check("2026-11-06", "unknown", "not_provably_after_registration", 2)
	c.PublishedAt = at("2026-10-01")
	c.ForDate = "2026-10-29"
	check("2026-11-06", "unknown", "only_later_report_visible", 2)
	c.ForDate = "2026-10-31"
	add(4, "10", "2026-10-31", "report", "2026-06-30", "2026-11-08")
	if check("2026-11-07", "supported", "report_listed", 2).Version != indexed.Version {
		t.Fatal("future conflicting period")
	}
	check("2026-11-08", "unknown", "conflicting_directory", 2)
	add(5, "30", "2026-10-30", "report", c.ReportPeriod, "2026-11-09")
	check("2026-11-09", "unknown", "conflicting_directory", 3)
	if _, err := EvaluateDisclosure(ctx, s.OLTP.Reader, c, at("2026-09-01")); err == nil {
		t.Fatal("future claim accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := EvaluateDisclosure(cancelled, s.OLTP.Reader, c, at("2026-11-09")); err == nil {
		t.Fatal("cancel ignored")
	}
	for _, bad := range []string{"000001.SH", "600001.SZ", "600001", ""} {
		c.Code = bad
		if c.Validate() == nil {
			t.Fatal(bad)
		}
	}
	c.Code = "920001.BJ"
	if c.Validate() != nil {
		t.Fatal(c)
	}
	c.ReportPeriod = "2026-09-29"
	if c.Validate() == nil {
		t.Fatal("invalid report period")
	}
}
