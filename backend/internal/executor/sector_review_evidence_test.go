package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/llm"
	"strings"
	"testing"
	"time"
)

func TestSectorReviewEvidenceFrozenRows(t *testing.T) {
	for _, phase := range []string{"intraday", "postclose"} {
		t.Run(phase, func(t *testing.T) {
			at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
			if phase == "intraday" {
				at = at.Add(-time.Hour)
			}
			run := sectorRun{Day: "2026-12-22", Phase: phase, Anchor: at, Cutoff: at.Add(time.Minute), Attempt: 1}
			snap := &sectorSnapshot{AsOf: at, CapturedAt: run.Cutoff, Stocks: map[string]sectorStock{}}
			run.Daily = snap
			if phase == "intraday" {
				run.Live, run.Daily = snap, nil
			}
			for _, code := range []string{"A", "B", "C"} {
				ref := "market_bar:" + code + ":" + run.Day
				if phase == "intraday" {
					ref = "quote:" + code + ":" + at.Format(time.RFC3339Nano)
				}
				snap.Stocks[code] = sectorStock{Code: code, Price: 12, Ref: ref, Deep: "private"}
			}
			codes := []string{"B", "A", "A"}
			tool, ok := sectorReviewEvidence(run, codes)
			if !ok || !nativeSourceAllowed(tool) || codes[0] != "B" {
				t.Fatal("missing candidate-only source")
			}
			if _, err := tool.Handler(t.Context(), json.RawMessage(`{"code":"C"}`)); err == nil {
				t.Fatal("model expanded nominations")
			}
			out, err := tool.Handler(t.Context(), json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			raw := mustNativeJSON(out.(llm.EvidenceResult).Payload)
			var data struct {
				Rows []map[string]any `json:"rows"`
			}
			if json.Unmarshal(raw, &data) != nil || len(data.Rows) != 2 || data.Rows[0]["code"] != "A" || data.Rows[1]["code"] != "B" || data.Rows[0]["low"] != nil || strings.Contains(string(raw), "private") {
				t.Fatal(string(raw))
			}
			run.Replay = true
			if _, ok := sectorReviewEvidence(run, codes); ok {
				t.Fatal("replay granted")
			}
			run.Replay = false
			snap.Stocks["A"] = snap.Stocks["C"]
			if _, ok := sectorReviewEvidence(run, codes); ok {
				t.Fatal("code mismatch")
			}
		})
	}
}
