package executor

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestBoardLunchRetentionAndAfternoon(t *testing.T) {
	ctx := t.Context()
	store := maintenanceTestStore(t)
	end := time.Date(2026, 12, 16, 11, 30, 0, 0, marketTZ)
	const day = "2026-12-16"
	const code = "881001.TI"
	const other = "881002.TI"
	read := func(at time.Time, proof string, last int) *intradayQuotes {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":[{"thscode":%q,%s"open_price":100,"high_price":120,"low_price":95,"last_price":%d,"prev_price":99},{"thscode":%q,"open_price":100,"high_price":120,"low_price":95,"last_price":101,"prev_price":99}]}}`, at.UnixMilli(), code, proof, last, other)
		}))
		defer server.Close()
		client := datasource.NewHithinkClient(server.URL, "fixture")
		d := at.Format(time.DateOnly)
		boards, err := client.FetchIntradayIndexSnapshot(ctx, []string{code, other}, d, at)
		if err != nil {
			t.Fatal(err)
		}
		q := &intradayQuotes{Boards: boards, CapturedAt: at, catalog: []intradayBoard{{fact: marketBoardFact{Kind: "industry", Code: code}}, {fact: marketBoardFact{Kind: "industry", Code: other}}}}
		q.filterFresh(ctx, store, d)
		return q
	}
	stamp := func(at time.Time) string { return fmt.Sprintf(`"timestamp":%d,`, at.UnixMilli()) }
	for _, proof := range []string{"", stamp(end.Add(-time.Millisecond)), stamp(end.Add(time.Millisecond)), stamp(end.AddDate(0, 0, -1))} {
		if got := read(end, proof, 100); len(got.Boards) != 0 {
			t.Fatal("批次或无效行时间被当作午收", got.Boards)
		}
	}
	for i := 1; i <= 2; i++ {
		got := read(end.Add(time.Duration(i)*time.Minute), stamp(end), 100)
		if len(got.Boards) != 1 || !got.AsOf.Equal(end) {
			t.Fatal("应只留有逐行证明的午收", got)
		}
	}
	var n int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM intraday_fetch_cache`).Scan(&n); err != nil || n != 1 {
		t.Fatal("重复截面未去重", n, err)
	}
	if got := read(end, "", 105); len(got.Boards) != 0 {
		t.Fatal("不可倒用稍后采集的截面")
	}
	if got := read(end.Add(time.Hour), "", 105); got.Boards[code].Close != 100 || len(got.Boards) != 1 {
		t.Fatal("午休未复用已核行情")
	}
	pm := end.Add(100 * time.Minute)
	if got := read(pm, stamp(end), 110); got.Boards[code].Close != 0 {
		t.Fatal("不得用批次时间刷新午收或午收替补现价")
	}
	got := read(pm, stamp(pm), 110)
	groups, _ := intradayRotation(ctx, store, got, day, "")
	c := groups[0].Lunch
	if groups[0].Comparable != 2 || c == nil || c.Comparable != 1 || c.Rising != 1 || len(c.Leaders) != 1 || math.Abs(c.Leaders[0].Change-10) > 1e-8 || !strings.Contains(strings.Join(got.Gaps, ""), "1/2") {
		t.Fatalf("午后与全日应独立统计 %+v %v", c, got.Gaps)
	}
	got.Stocks = map[string]datasource.BarRecord{"X": got.Boards[code]}
	run := sectorRun{Day: day, Phase: "intraday"}
	run.ForDate = day
	run.Boards = map[string]sectorBoard{code: {Kind: "industry", Name: "测试", Members: map[string]int64{"X": 1}}}
	if err := run.bindSectorQuotes(got, pm); err != nil {
		t.Fatal(err)
	}
	if err := run.freezeSectorQuotes(ctx, store, got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run.Live.Summary, "较11:30涨跌幅") || !strings.Contains(run.Live.Summary, "13:10:00 10.00") {
		t.Fatal(run.Live.Summary)
	}
	if got := read(pm.AddDate(0, 0, 1), "", 111); len(got.morning) != 0 || len(got.Boards) != 2 {
		t.Fatal("隔日不得复用或阻断正常行情")
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE intraday_fetch_cache SET payload_sha256='invalid'`); err != nil {
		t.Fatal(err)
	}
	if got := read(pm, stamp(pm), 110); len(got.morning) != 0 {
		t.Fatal("不可复用损坏截面")
	}
}
