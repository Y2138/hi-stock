package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/llm"
	"strings"
	"testing"
	"time"
)

func TestResearchSourceScopeTimeAndGaps(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	day := "2026-12-21"
	cut := time.Date(2026, 12, 21, 18, 0, 0, 0, marketTZ)
	allowed := func(c string) bool { return c == "600001.SH" }
	if len(researchSourceTools(s, day, cut, cut, nil, allowed)) != 0 {
		t.Fatal("unexpected grants")
	}
	for _, q := range []string{
		`INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES('600001.SH','1','2026-12-20','收入简报','https://example.org','operating','','2026-12-21T06:00:00Z',1),('600001.SH','2','2026-12-20','未来数据','https://example.org','operating','','2026-12-21T12:00:00Z',2)`,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(81,'LHZL.DCE','生猪主连','futures')`,
		`INSERT INTO market_futures_contract(instrument_id,commodity_code,contract_kind,updated_at) VALUES(81,'LH','main_continuous','2026-12-20T02:00:00Z')`} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES(81,'LHZL.DCE','futures');INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,channel,fetched_at) VALUES(81,'futures_day','2026-12-21','2026-12-21T00:00:00Z',99,'fixture','2026-12-21T09:00:00Z'),(81,'futures_day','2026-12-18','2026-12-18T00:00:00Z',88,'fixture','2026-12-18T09:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	tools := researchSourceTools(s, day, cut.Add(-4*time.Hour), cut, []string{"financial", "market"}, allowed)
	textRef, _, err := s.Blobs.Put([]byte(`["第一页","单位：辆，销量1234"]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO disclosure_text(disclosure_id,pdf_ref,text_ref,page_count,fetched_at,fetch_run_id) VALUES(1,'fixture',?,2,'2026-12-21T07:00:00.000000000Z',1)`, textRef); err != nil {
		t.Fatal(err)
	}
	if _, err := DisclosureText(ctx, s, "600001.SH", 1, "销量", 0, cut, cut.Add(-4*time.Hour)); err != llm.NoQualifiedData {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		i                int
		args, want, deny string
		err              error
	}{
		{0, `{"code":"600002.SH"}`, "", "", llm.OutsideScope},
		{0, `{"code":"600001.SH","kind":"report"}`, "", "", llm.NoQualifiedData},
		{0, `{"code":"600001.SH"}`, "disclosure:600001.SH:", "未来数据", nil},
		{0, `{"code":"600001.SH","id":1,"keyword":"销量"}`, "disclosure:600001.SH:1-p2", "第一页", nil},
		{0, `{"code":"600001.SH","id":1,"keyword":"销量","page":1}`, "", "", llm.NoTextMatch},
		{0, `{"code":"600002.SH","id":1,"page":1}`, "", "", llm.OutsideScope},
		{1, `{"symbol":"LH"}`, "commodity:LHZL.DCE:2026-12-18", "2026-12-21T07:00", nil},
		{1, `{"symbol":"CU"}`, "", "", llm.NoQualifiedData},
	} {
		out, err := tools[tc.i].Handler(ctx, json.RawMessage(tc.args))
		if err != tc.err {
			t.Fatal(tc, err)
		}
		if err == nil {
			v := out.(llm.EvidenceResult)
			text := marketJSONString(v.Payload)
			if !strings.Contains(text, tc.want) || strings.Contains(text, tc.deny) || v.AsOf.After(cut.Add(-4*time.Hour)) || v.AvailableAt.After(cut) {
				t.Fatal(text)
			}
		}
	}
}
