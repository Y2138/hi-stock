package research

import (
	"encoding/json"
	"errors"
	"hi-stock/backend/internal/storage"
	"runtime"
	"testing"
	"time"
)

func TestShadowReplay(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("no process sandbox")
	}
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "0")
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.OLTP.Exec(ctx, `INSERT INTO job_run(id,attempt_count,status,scope_key,formal,side_effect_policy) VALUES(501,1,'running','trend_shadow',0,'none')`)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{RunID: 501, Branch: "test", At: time.Now().UTC(), Grant: TrendGrant, Attempt: 1}
	s, err := NewSession(store, scope)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.save(ctx, Evidence{}, exampleCalculation().Inputs["bars"], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, _ := NewSession(store, scope)
	if _, err := other.Read(p.Handle, 0, 5); err == nil {
		t.Fatal("cross session read")
	}
	a := Analysis{Inputs: []string{p.Handle}, SQL: "SELECT code, price * qty AS amount FROM " + p.Handle + " WHERE price > ? ORDER BY code", Params: []any{1}, Purpose: "test", Grain: "code"}
	first, err := s.Analyze(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Analyze(ctx, Analysis{Inputs: []string{first.Handle}, SQL: "SELECT sum(amount) AS total FROM " + first.Handle, Purpose: "sum", Grain: "all"})
	if err != nil {
		t.Fatal(err)
	}
	sh := Shadow{Scope: scope, Evidence: s.Manifest()}
	f := Finding{Conclusion: "a", Population: "b", Counterexample: "c", Invalidation: "d", Gaps: "e", Handles: []string{p.Handle}}
	if sh.Accept(f) == nil {
		t.Fatal("raw accepted")
	}
	f.Handles = []string{second.Handle}
	f.Conclusion = "合计 {{1}}"
	f.Citations = []Citation{{Handle: second.Handle, Row: new(0), Column: "total", Value: new(json.Number("27.0"))}}
	for _, bad := range []string{"合计 {{2}}", "合计 100", "合计 {{1}}，另有２"} {
		wrong := f
		wrong.Conclusion = bad
		if s.Submit(&sh, wrong) == nil {
			t.Fatal(bad)
		}
	}
	for _, c := range []Citation{{second.Handle, new(0), "total", new(json.Number("26"))}, {second.Handle, new(1), "total", new(json.Number("27"))}, {second.Handle, new(0), "secret", new(json.Number("27"))}, {p.Handle, new(0), "qty", new(json.Number("4"))}} {
		wrong := f
		wrong.Citations = []Citation{c}
		if s.Submit(&sh, wrong) == nil {
			t.Fatal(c)
		}
	}
	if err = s.Submit(&sh, f); err != nil {
		t.Fatal(err)
	}
	if sh.Finding.Conclusion != "合计 27" {
		t.Fatal(sh.Finding)
	}
	if err := sh.Save(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	copy, err := LoadShadow(ctx, store, 501)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HISTOCK_DISABLE_TREND_SHADOW", "1")
	t.Setenv("HISTOCK_DISABLE_RELAY_SHADOW", "0")
	if ShadowModes()["trend_shadow"] || !ShadowModes()["relay_shadow"] {
		t.Fatal("wrong scope paused")
	}
	if n, err := VerifyCitations(ctx, store, copy); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	copy.Finding.Conclusion = "合计 26"
	if _, err := VerifyCitations(ctx, store, copy); err == nil {
		t.Fatal("edited conclusion accepted")
	}
	scope.Branch = "other"
	if Replay(ctx, store, scope, copy.Evidence, first.Handle) == nil {
		t.Fatal("cross branch replay")
	}
	delete(copy.Evidence, first.Handle)
	if Replay(ctx, store, copy.Scope, copy.Evidence, second.Handle) == nil {
		t.Fatal("missing source")
	}
	s.calls = 12
	if _, err := s.Analyze(ctx, a); !errors.Is(err, errBudget) {
		t.Fatal(err)
	}
}
