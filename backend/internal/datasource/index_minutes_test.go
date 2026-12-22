package datasource

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTencentMinutePoints(t *testing.T) {
	qt := make([]string, 31)
	qt[2], qt[3], qt[4], qt[30] = "000001", "3012.1", "2990", "20261218100121"
	q, _ := json.Marshal(qt)
	raw := `{"code":0,"data":{"sh000001":{"qt":{"sh000001":` + string(q) + `},"data":{"date":"20261218","data":["0930 3011","1000 0","1001 3012","1001 3020","1002 3022"]}}}}`
	parse := func(v string) IndexMinutes { return parseIndexMinutes(strings.NewReader(v), "000001.SH", "sh000001") }
	v := parse(raw)
	if v.Quote.Close != 3012.1 || len(v.Points) != 2 || v.Points[1].Price != 3012 || v.Points[0].At.Format("15:04") != "09:30" {
		t.Fatal(v)
	}
	for _, s := range []string{strings.Replace(raw, `"code":0`, `"code":1`, 1), strings.Replace(raw, "20261218100121", "20261217100121", 1)} {
		if parse(s).Quote.Code != "" {
			t.Fatal(s)
		}
	}
}

func TestTencentIndicesLive(t *testing.T) {
	if os.Getenv("CHECK_INDEX_MINUTES") == "" {
		t.Skip("optional intraday API check")
	}
	codes := []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}
	items := TencentIndexMinutes(t.Context(), codes, true)
	for _, code := range codes {
		v := items[code]
		at := time.UnixMilli(v.Quote.TimestampMs).In(shanghaiLoc)
		if len(v.Points) == 0 || v.Points[len(v.Points)-1].At.After(at) || at.After(time.Now()) || time.Since(at) > 3*time.Minute {
			t.Fatalf("%s at %v points %d", code, at, len(v.Points))
		}
		t.Log(code, at, v.Quote.Close, len(v.Points), v.Points[len(v.Points)-1])
	}
}
