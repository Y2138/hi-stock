package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
)

func TestSectorHistoryRequiresDeliveredMember(t *testing.T) {
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	run := sectorRun{Attempt: 1, Phase: "postclose", Day: "2026-12-22", Anchor: at, Cutoff: at}
	ref := "market_bar:X:" + run.Day
	run.Boards = map[string]sectorBoard{"B": {Members: map[string]int64{"X": 1, "Y": 2}}}
	run.Daily = &sectorSnapshot{AsOf: at, CapturedAt: at, ResearchVersion: "entry.v1", Eligible: map[string]bool{"B": true}, Stocks: map[string]sectorStock{"X": {Code: "X", Price: 10, Ref: ref}, "Y": {Code: "Y", Price: 9, Ref: "market_bar:Y:" + run.Day}}, studyBars: map[string][]indicators.TopicBar{"X": {{Date: "2026-12-18", High: 11, Low: 9, Close: 10}, {Date: "2026-12-21", High: 10, Low: 8, Close: 9, Volume: 120}}, "Y": {{Date: "2026-12-21", Close: 99}}}}
	state := sectorState{Boards: []sectorBoardPick{{BoardCode: "B"}}}
	visible := map[string]bool{ref: true}
	tool := run.sectorHistoryTool(&state, visible)
	if !nativeSourceAllowed(tool) || strings.Contains(marketJSONString(run.Daily), "2026-12-18") {
		t.Fatal("history exposure or registration")
	}
	args := json.RawMessage(`{"codes":["X"],"through":"2026-12-18","days":2}`)
	if _, err := tool.Handler(t.Context(), args); err != llm.OutsideScope {
		t.Fatal(err)
	}
	visible["B/"+ref] = true
	out, err := tool.Handler(t.Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	ev := out.(llm.EvidenceResult)
	payload := ev.Payload.(map[string]any)
	rows := payload["rows"].([]map[string]any)
	if len(rows) != 1 || rows[0]["session_age"] != 2 || rows[0]["volume_shares"] != nil || payload["refs"] != nil || len(ev.Gaps) != 1 || payload["adjustment"] != "forward" {
		t.Fatal(payload)
	}
	for _, bad := range []string{`{"codes":["X","Y"]}`, `{"codes":["X","X"]}`, `{"codes":["X"],"through":"2026-12-22"}`, `{"codes":["X"],"adjustment":"raw"}`} {
		if _, err := tool.Handler(t.Context(), json.RawMessage(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	run.Replay = true
	if _, err := run.sectorHistoryTool(&state, visible).Handler(t.Context(), args); err != llm.OutsideScope {
		t.Fatal(err)
	}
}
