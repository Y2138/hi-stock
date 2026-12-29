package executor

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func TestSectorFocusBoundsDelivery(t *testing.T) {
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	day := "2026-12-22"
	run := sectorRun{Attempt: 1, Phase: "postclose", Day: day, Anchor: at, Cutoff: at}
	run.Daily = &sectorSnapshot{AsOf: at, CapturedAt: at, ResearchVersion: "entry.v1", Eligible: map[string]bool{"A": true, "B": true}, Stocks: map[string]sectorStock{}}
	run.Boards = map[string]sectorBoard{"A": {Members: map[string]int64{"Z": 3}}, "B": {Members: map[string]int64{"X": 1, "Y": 2, "Z": 0}}}
	for _, code := range []string{"X", "Y", "Z"} {
		run.Daily.Stocks[code] = sectorStock{Code: code, Price: 10, Ref: "market_bar:" + code + ":" + day}
	}
	sectorRef := "sector:B:" + day
	visible := map[string]bool{sectorRef: true}
	stage := func(focus ...string) (sectorState, error) {
		pick := sectorBoardPick{BoardCode: "B", Reason: "核实承接", Refs: []string{sectorRef}, Focus: focus}
		_, next, err := validateSectorStage(run, sectorState{}, sectorStageRequest{Stage: "boards", Boards: []sectorBoardPick{pick}}, visible)
		return next, err
	}
	for _, bad := range [][]string{{"X", "X"}, {"Z"}, {"X", "unknown"}} {
		if _, err := stage(bad...); err == nil {
			t.Fatal(bad)
		}
	}
	next, err := stage("X")
	if err != nil || len(visible) != 1 || !slices.Equal(next.Boards[0].Focus, []string{"X"}) {
		t.Fatal(next, err)
	}
	run.Daily.ResearchVersion = "entry.v2"
	tool := run.frozenMemberTool(&next)
	replay := run
	replay.Replay = true
	replayed := replay.frozenMemberTool(&next)
	if replayed.Version != tool.Version || replayed.Version != "sector-daily.v4" || replayed.Spec.Parameters["properties"].(map[string]any)["codes"] != nil {
		t.Fatal("replay changed cache key or opened discovery")
	}
	if got := run.feedbackCodes(next.Boards); !slices.Equal(got, []string{"X"}) {
		t.Fatal("feedback exceeded focus", got)
	}
	for _, bad := range []string{`{"board_code":"A","codes":["Z"]}`, `{"board_code":"B","codes":["X"],"offset":0}`, `{"board_code":"B","codes":[]}`, `{"board_code":"B","codes":null}`} {
		if _, err := tool.Handler(t.Context(), json.RawMessage(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	out, err := tool.Handler(t.Context(), json.RawMessage(`{"board_code":"B","codes":["X"]}`))
	if err != nil {
		t.Fatal(err)
	}
	payload := out.(llm.EvidenceResult).Payload.(map[string]any)
	if !slices.Equal(payload["refs"].([]string), []string{"market_bar:X:" + day}) || len(payload["rows"].([]sectorStock)) != 1 || payload["next_offset"] != nil {
		t.Fatal(payload)
	}
	run.Daily.Stocks["X"] = sectorStock{Code: "X", Price: 10, Ref: "market_bar:X:2026-12-21"}
	if _, err := stage("X"); err == nil {
		t.Fatal("stale focus accepted")
	}
}
