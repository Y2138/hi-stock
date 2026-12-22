package datasource

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPulseStockParsing(t *testing.T) {
	wanted := map[string]string{"bj920001": "920001.BJ"}
	fields := make([]string, 40)
	fields[2], fields[3], fields[4], fields[30], fields[35], fields[37] = "920001", "9.40", "9.37", "20261218101327", "9.40/4648/4409729", "440.97"
	raw := fmt.Sprintf(`v_bj920001="%s";`, strings.Join(fields, "~"))
	q := parsePulseStocks(raw, wanted)["920001.BJ"]
	if q.Amount == nil || *q.Amount != 4409729 || q.Last != 9.4 || q.Previous != 9.37 || q.At.Format(time.RFC3339) != "2026-12-18T10:13:27+08:00" {
		t.Fatal(q)
	}
	for _, bad := range []string{strings.Replace(raw, "bj920001", "bj920002", 1), strings.Replace(raw, "9.37", "0", 1), strings.Replace(raw, "20261218", "20261318", 1)} {
		if len(parsePulseStocks(bad, wanted)) != 0 {
			t.Fatal(bad)
		}
	}
}

func TestPulseStocksLive(t *testing.T) {
	if os.Getenv("PULSE_LIVE") == "" {
		t.Skip("live market check")
	}
	codes := []string{"600000.SH", "000001.SZ", "920001.BJ"}
	q := FetchPulseStocks(t.Context(), codes)
	if len(q) != len(codes) {
		t.Fatal(q)
	}
	for _, code := range codes {
		if q[code].Amount == nil {
			t.Fatal(code)
		}
		t.Log(code, q[code].At, q[code].Last, *q[code].Amount)
	}
}
