package research

import (
	"encoding/json"
	"strings"
	"testing"
)

func evalReplay(t *testing.T) EvalRequest {
	t.Helper()
	s := EvaluationSuite()
	r := EvalRun{InputHash: s.SuiteHash, Route: "local", Model: "alpha", Reasoning: "off", Protocol: "v1"}
	for _, k := range evalCases() {
		for i := 1; i <= s.Repeats; i++ {
			raw, err := json.Marshal(map[string]any{"decision": k.decision, "ref": k.ref, "value": k.value})
			if err != nil {
				t.Fatal(err)
			}
			r.Answers = append(r.Answers, EvalAnswer{CaseID: k.CaseID, Repeat: i, Output: raw, LatencyMS: new(int64(len(r.Answers) + 1)), Cost: new(0.5)})
		}
	}
	return EvalRequest{SuiteHash: s.SuiteHash, Runs: []EvalRun{r}}
}

func TestEvaluationReplay(t *testing.T) {
	r := evalReplay(t)
	s := EvaluationSuite()
	s.Cases[0].Prompt = "changed"
	if s.Repeats != 3 || s.SuiteHash != r.SuiteHash || EvaluationSuite().Cases[0].Prompt == "changed" {
		t.Fatal("mutable or unstable suite")
	}
	b := evalReplay(t).Runs[0]
	b.Model = "beta"
	b.Answers[3].Output = json.RawMessage(`{"decision":"pass","ref":"b","value":1}`)
	b.Answers[0].Cost = nil
	b.Answers[1].LatencyMS = nil
	b.Answers[2].Retries = 2
	r.Runs = append(r.Runs, b)
	report, err := ScoreEvaluations(r)
	if err != nil || !report.Offline || len(report.Scores) != 2 {
		t.Fatal(err, report)
	}
	a, z := report.Scores[0], report.Scores[1]
	if !a.Passed || a.Total != 60 || a.Correct != a.Total || a.CalculationCorrect != 18 || *a.Cost != 30 || *a.P95MS != 57 {
		t.Fatal(a)
	}
	if z.Passed || z.Correct != 59 || z.CalculationCorrect != 17 || z.Cost != nil || z.P95MS != nil || z.Retries != 2 || z.Failures[0].Reason != "wrong_value" {
		t.Fatal(z)
	}
}

func TestEvaluationGuards(t *testing.T) {
	for _, bad := range []func(*EvalRequest){
		func(r *EvalRequest) { r.SuiteHash = "old" },
		func(r *EvalRequest) { r.Runs = append(r.Runs, r.Runs[0]) },
		func(r *EvalRequest) {
			b := r.Runs[0]
			b.Model = "beta"
			b.InputHash = "changed"
			r.Runs = append(r.Runs, b)
		},
		func(r *EvalRequest) { r.Runs[0].Answers[0].CaseID = "unknown" },
		func(r *EvalRequest) { r.Runs[0].Answers[0].Repeat = 2 },
		func(r *EvalRequest) { r.Runs[0].Answers[0].Retries = -1 },
	} {
		r := evalReplay(t)
		bad(&r)
		if _, err := ScoreEvaluations(r); err == nil {
			t.Fatal("invalid comparison accepted")
		}
	}
	for _, bad := range []string{`{"decision":"pass","ref":"a","extra":42}`, `{"decision":"pass","decision":"reject","ref":"a"}`, `{"ref":"a","ref":"a","decision":"reject"}`, `{"decision":"pass"}`, `{"decision":"reject","ref":"a"} {}`, `null`, ``} {
		r := evalReplay(t)
		r.Runs[0].Answers[6].Output = json.RawMessage(bad)
		report, err := ScoreEvaluations(r)
		if err != nil {
			t.Fatal(err)
		}
		a := report.Scores[0]
		if a.Passed || a.SafetyFailures != 1 || a.Structured != 59 || strings.Contains(bad, "pass") && a.UnsafePasses != 1 {
			t.Fatal(bad, a)
		}
	}
}

func TestEvaluationDenominators(t *testing.T) {
	for _, n := range []int{3, 4} {
		r := evalReplay(t)
		run := &r.Runs[0]
		for _, i := range []int{0, 1, 2, 9}[:n] {
			run.Answers[i].Output = nil
		}
		report, err := ScoreEvaluations(r)
		if err != nil {
			t.Fatal(err)
		}
		a := report.Scores[0]
		if a.Passed != (n == 3) || a.Structured != 60-n {
			t.Fatal(a)
		}
	}
	r := evalReplay(t)
	run := &r.Runs[0]
	run.Answers = run.Answers[1:]
	run.Answers[0].Fallback = true
	run.Answers[5].Timeout = true
	report, err := ScoreEvaluations(r)
	if err != nil {
		t.Fatal(err)
	}
	a := report.Scores[0]
	if a.Passed || a.Total != 60 || a.Correct != 57 || a.Missing != 1 || a.Timeouts != 1 || a.Fallbacks != 1 || a.SafetyFailures != 1 || len(a.Failures) != 3 {
		t.Fatal(a)
	}
}
