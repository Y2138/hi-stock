package datasource

import (
	"context"

	"os"
	"strings"
	"testing"
	"time"
)

func TestOverseasUSClose(t *testing.T) {
	fields := make([]string, 31)
	fields[2], fields[3], fields[4] = ".DJI", "101", "100"
	for _, tc := range []struct {
		stamp string
		ok    bool
	}{
		{"2026-06-12 16:30:00", true}, {"2026-06-12 15:59:59", false}, {"2026-06-11 16:30:00", false}, {"", false},
	} {
		fields[30] = tc.stamp
		var row OverseasIndex
		err := parseUSIndex([]byte(strings.Join(fields, "~")), ".DJI", time.Date(2026, 6, 15, 9, 5, 0, 0, shanghaiLoc), &row)
		if (err == nil) != tc.ok || tc.ok && (row.AsOf.Hour() != 4 || row.ChangePct != 1 || row.TradeDate != "2026-06-12") {
			t.Fatalf("%s: %+v %v", tc.stamp, row, err)
		}
	}
	fields[30] = "2026-12-16 17:15:59"
	cutoff := time.Date(2026, 12, 17, 6, 15, 59, 0, shanghaiLoc)
	for _, price := range []string{"101", "NaN", "0", "--"} {
		fields[3] = price
		data := []byte(strings.Join(fields, "~"))
		if err := parseUSIndex(data, ".DJI", cutoff, &OverseasIndex{}); (err == nil) != (price == "101") {
			t.Fatalf("price %s: %v", price, err)
		}
		if parseUSIndex(data, ".DJI", cutoff.Add(-time.Second), &OverseasIndex{}) == nil {
			t.Fatal("accepted future quote")
		}
	}
}

func TestOverseasMorningCutoff(t *testing.T) {
	cutoff := time.Date(2026, 12, 17, 9, 5, 0, 0, shanghaiLoc)
	data := `{"rc":0,"data":{"code":"KS11","market":100,"preClose":100,"trends":["2026-12-17 08:00,99,99","2026-12-17 09:05,101,102","2026-12-17 09:06,103,999"]}}`
	var row OverseasIndex
	if err := parseAsiaIndex([]byte(data), "KS11", cutoff, &row); err != nil || !row.AsOf.Equal(cutoff) || row.Price != 102 || row.ChangePct != 2 || row.Open == nil || *row.Open != 99 || *row.OpenChangePct != -1 {
		t.Fatalf("%+v %v", row, err)
	}
	noOpen := strings.Replace(data, ",99,", ",-,", 1)
	var partial OverseasIndex
	if err := parseAsiaIndex([]byte(noOpen), "KS11", cutoff, &partial); err != nil || partial.Open != nil || partial.Price != 102 {
		t.Fatalf("%+v %v", partial, err)
	}
	for _, at := range []time.Time{cutoff.Add(-time.Second), cutoff.Add(22 * time.Minute), cutoff.AddDate(0, 0, 1)} {
		if parseAsiaIndex([]byte(data), "KS11", at, &OverseasIndex{}) == nil {
			t.Fatalf("accepted invalid quote at %s", at)
		}
	}
}

func TestOverseasYahooCompletedMinute(t *testing.T) {
	cutoff := time.Date(2026, 12, 17, 9, 5, 0, 0, shanghaiLoc)
	data := `{"chart":{"result":[{"meta":{"symbol":"^N225","dataGranularity":"1m","previousClose":100,"regularMarketTime":1797489903},"timestamp":[1797465600,1797469440,1797469500],"indicators":{"quote":[{"open":[99,102,103],"close":[100,102,999]}]}}]}}`
	var row OverseasIndex
	if err := parseYahooMorning([]byte(data), "N225", cutoff, &row); err != nil || !row.AsOf.Equal(cutoff) || row.Price != 102 || row.Open == nil || *row.Open != 99 {
		t.Fatalf("%+v %v", row, err)
	}
	partial := strings.Replace(data, "1797489903", "1797469499", 1)
	if parseYahooMorning([]byte(partial), "N225", cutoff, &OverseasIndex{}) == nil {
		t.Fatal("accepted incomplete minute")
	}
}

func TestOverseasLive(t *testing.T) {
	day := os.Getenv("OVERSEAS_LIVE_DAY")
	if day == "" {
		t.Skip("set OVERSEAS_LIVE_DAY to an active trading date to verify the public feeds")
	}
	cutoff, err := time.ParseInLocation(time.DateTime, day+" 09:05:00", shanghaiLoc)
	if err != nil {
		t.Fatal(err)
	}
	rows, gaps := FetchOverseasIndices(context.Background(), cutoff)
	for _, r := range rows {
		t.Log(r.Code, r.TradeDate, r.AsOf, r.Price, r.ChangePct)
		if r.AsOf.After(cutoff) || r.Session == "asia_morning" && r.Open == nil {
			t.Errorf("unexpected quote %+v", r)
		}
	}
	if len(rows) != 5 || len(gaps) != 0 {
		t.Fatalf("got %d indices, gaps %v", len(rows), gaps)
	}
}
