package workbench

import (
	"slices"
	"testing"
	"time"
)

func TestValueEvents(t *testing.T) {
	h := newHarness(t)
	w := Workbench{store: h.store}
	ctx := t.Context()
	db := h.store.OLTP
	cutoff := time.Date(2024, 4, 2, 10, 0, 0, 0, beijingLocation())
	now := cutoff.Add(3 * time.Hour)
	if _, err := db.Exec(ctx, `INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES
	('600000.SH','1','2024-04-02','年报','url','report','','2024-04-02T03:00:00Z',1),
	('600000.SH','1','2024-04-02','年报','another','report','','2024-04-02T04:00:00Z',1),
	('600000.SH','2','2024-04-02','更正','url','correction','','2024-04-02T03:00:00Z',1),
	('600000.SH','3','2024-04-02','产销快报','url','operating','','2024-04-02T03:00:00Z',1),
	('600000.SH','4','2024-04-02','关于签订重大合同的公告','url','other','','2024-04-02T03:00:00Z',1),
	('600000.SH','5','2024-04-02','股东会通知','url','other','','2024-04-02T03:00:00Z',1),
	('600000.SH','6','2024-04-02','年报摘要','url','report','','2024-04-02T03:00:00Z',1),
	('600000.SH','7','2024-04-03','未来','url','report','','2024-04-02T03:00:00Z',1),
	('600000.SH','8','2024-04-02','未来抓取','url','report','','2024-04-02T06:00:00Z',1),
	('600000.SH','9','2024-04-01','历史补录','url','report','','2024-04-02T03:00:00Z',1),
	('600000.SH','10','2024-04-02','已知','url','report','','2024-04-02T02:00:00Z',1),
	('600000.SH','10','2024-04-02','已知','again','report','','2024-04-02T03:00:00Z',1),
	('600001.SH','11','2024-04-02','跨股','url','report','','2024-04-02T03:00:00Z',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,source,net_profit,raw_summary,created_at)
	 SELECT id,10,period::DATE,'2024-04-01','hithink',profit,CASE WHEN id=6 THEN '{}' ELSE '{"disclosure_date_basis":"reported","report_date_ms":1711929600000}' END,stamp::TIMESTAMPTZ
	 FROM (VALUES (1,'2023-12-31',1,'2024-04-02T02:00:00Z'),(2,'2023-12-31',2,'2024-04-02T03:00:00Z'),
	 (3,'2023-09-30',3,'2024-04-02T03:00:00Z'),(4,'2023-06-30',1,'2024-04-02T02:00:00Z'),(5,'2023-06-30',1,'2024-04-02T03:00:00Z'),
	 (6,'2023-03-31',1,'2024-04-02T03:00:00Z'),(7,'2022-12-31',1,'2024-04-02T06:00:00Z')) t(id,period,profit,stamp)`); err != nil {
		t.Fatal(err)
	}
	base := valueSource{Code: "600000.SH", Active: true, cutoff: cutoff, NextCheck: "参考 2024-04-01 的销量"}
	s := []valueSource{base, base, base, base, base}
	s[0].ReviewOn = "2024-04-02"
	s[1].cutoff = cutoff.Add(time.Hour)
	s[1].ReviewOn = "2024-04-03"
	s[2].Active = false
	s[3].cutoff = time.Time{}
	s[4].cutoff = now
	if err := w.valueEvents(ctx, db.Reader, s, now); err != nil {
		t.Fatal(err)
	}
	want := []string{"已到复核日 2024-04-02", "新财报 2024-04-02：年报", "更正公告 2024-04-02：更正", "经营公告 2024-04-02：产销快报", "重大公告 2024-04-02：关于签订重大合同的公告", "已核财务修订 2023-12-31", "已核财务新增 2023-09-30"}
	if !s[0].Active || !s[0].ReviewRequired || !slices.Equal(s[0].ReviewReasons, want) || s[0].ReviewGap != "" {
		t.Fatal(s[0])
	}
	for _, other := range s[1:] {
		if other.ReviewRequired || len(other.ReviewReasons) != 0 {
			t.Fatal(other)
		}
	}
	if s[3].ReviewGap == "" {
		t.Fatal("missing cutoff reported as clean")
	}
}
