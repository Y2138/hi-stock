package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/llm"
	"testing"
	"time"
)

func TestSectorPeersScopeAndCoverage(t *testing.T) {
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	run := sectorRun{Attempt: 1, Phase: "postclose", Day: "2026-12-22", Anchor: at, Cutoff: at}
	run.Boards = map[string]sectorBoard{"B": {Members: map[string]int64{"A": 1, "missing": 2, "invalid": 0}}, "BB": {Members: map[string]int64{"A": 1, "C": 3}}, "hidden": {Members: map[string]int64{"A": 1}}}
	run.Daily = &sectorSnapshot{ResearchVersion: "entry.v1", AsOf: at, CapturedAt: at, Eligible: map[string]bool{"B": true, "BB": true}, Stocks: map[string]sectorStock{}}
	for _, code := range []string{"A", "C"} {
		run.Daily.Stocks[code] = sectorStock{Code: code, Price: 10, Ref: "market_bar:" + code + ":" + run.Day}
	}
	tool := run.peerTool()
	args := json.RawMessage(`{"board_code":"B"}`)
	out, err := tool.Handler(t.Context(), args)
	if err != nil || !nativeSourceAllowed(tool) {
		t.Fatal(err)
	}
	ev := out.(llm.EvidenceResult)
	var data struct {
		Rows    []map[string]any `json:"rows"`
		Covered int              `json:"covered"`
		Members int              `json:"member_count"`
	}
	if ev.DataVersion != tool.Version || json.Unmarshal(mustNativeJSON(ev.Payload), &data) != nil || data.Members != 2 || data.Covered != 1 || len(data.Rows) != 1 || data.Rows[0]["code"] != "A" || data.Rows[0]["board_codes"] != "B" || data.Rows[0]["ref"] != nil {
		t.Fatal(data)
	}
	for _, bad := range []string{`{"board_code":"hidden"}`, `{"board_code":"B","offset":1}`, `{}`} {
		if _, err := tool.Handler(t.Context(), json.RawMessage(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	run.Replay = true
	if _, err := run.peerTool().Handler(t.Context(), args); err != llm.OutsideScope {
		t.Fatal(err)
	}
}
