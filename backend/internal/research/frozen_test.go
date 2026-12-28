package research

import (
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestFrozenQuestions(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Now().UTC()
	src := Shadow{Scope: Scope{RunID: 1, Attempt: 1, At: at, Grant: TrendGrant, Branch: "a"}, AgentVersion: 2, ModelID: 3, Finding: &Finding{Conclusion: "must not be copied"}}
	first, _ := NewSession(store, src.Scope)
	stamp := at.Format(time.RFC3339Nano)
	input, err := first.save(ctx, Evidence{Request: &BarRequest{Dataset: "daily_bars", Days: 2, Kind: "stock", Adjustment: "forward", Channel: "hithink"}, Projection: &BarProjection{AsOf: stamp, AvailableAt: stamp, DataVersion: "frozen"}}, exampleCalculation().Inputs["bars"], at)
	if err != nil {
		t.Fatal(err)
	}
	_, err = first.save(ctx, Evidence{Analysis: &Analysis{SQL: "not a source"}}, exampleCalculation().Inputs["bars"], at)
	if err != nil {
		t.Fatal(err)
	}
	src.Evidence = first.Manifest()
	var digest string
	for _, id := range []int64{2, 3} {
		sh := Shadow{Scope: src.Scope, AgentVersion: 2, ModelID: 3}
		sh.Scope.RunID = id
		s, _ := NewSession(store, sh.Scope)
		sh.Evidence = s.Manifest()
		preview, err := s.SeedFrozen(ctx, &sh, src)
		if err != nil || len(preview) != 1 || len(sh.Evidence) != 1 || preview[0].Handle == input.Handle || sh.Finding != nil {
			t.Fatal(preview, err)
		}
		if digest != "" && sh.Origin.InputDigest != digest {
			t.Fatal("input drift")
		}
		digest = sh.Origin.InputDigest
		if _, err := s.Read(input.Handle, 0, 1); err == nil {
			t.Fatal("parent handle reused")
		}
		if sh.Accept(Finding{Forecast: &Forecast{}}) == nil {
			t.Fatal("backdated forecast")
		}
	}
	for _, change := range []func(*Shadow){func(x *Shadow) { x.Scope.Grant = ChipGrant }, func(x *Shadow) { x.Scope.At = at.Add(-time.Second) }, func(x *Shadow) { x.ModelID++ }, func(x *Shadow) { x.AgentVersion++ }, func(x *Shadow) { x.Scope.Branch = "other" }} {
		dest := Shadow{Scope: src.Scope, ModelID: 3, AgentVersion: 2}
		dest.Scope.RunID = 5
		change(&dest)
		s, _ := NewSession(store, dest.Scope)
		if _, err := s.SeedFrozen(ctx, &dest, src); err == nil {
			t.Fatal("changed scope accepted")
		}
	}
}
