package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/llm"
	"testing"
	"time"
)

func TestDiscoveryRowsPriceStructure(t *testing.T) {
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	run := sectorRun{Attempt: 1, Phase: "postclose", Day: "2026-12-22", Anchor: at, Cutoff: at}
	run.Boards = map[string]sectorBoard{"B": {Members: map[string]int64{"A": 1}}}
	run.Daily = &sectorSnapshot{ResearchVersion: "entry.v1", AsOf: at, CapturedAt: at, Eligible: map[string]bool{"B": true}, Stocks: map[string]sectorStock{"A": {Code: "A", Price: 11, High: 12, Low: 10, Resistance: 13, Ref: "market_bar:A:" + run.Day}}}
	query := func(args string) map[string]any {
		t.Helper()
		out, err := run.discoveryRows(t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out.(llm.EvidenceResult).Payload.(map[string]any)["rows"].([]map[string]any)[0]
	}
	row := query(`{"codes":["A"]}`)
	if len(row) != 12 || row["high"] != 12.0 || row["low"] != 10.0 || row["prior_high"] != nil || row["resistance"] != nil || row["ref"] != nil {
		t.Fatal(row)
	}
	if _, ok := query(`{}`)["high"]; ok {
		t.Fatal("page acquired exact-code fields")
	}
	if _, err := run.discoveryRows(t.Context(), json.RawMessage(`{"codes":["C"]}`)); err != llm.OutsideScope {
		t.Fatal(err)
	}
	run.Live = run.Daily
	if _, err := run.discoveryRows(t.Context(), json.RawMessage(`{"codes":["A"]}`)); err != llm.OutsideScope {
		t.Fatal("mixed snapshots")
	}
}
