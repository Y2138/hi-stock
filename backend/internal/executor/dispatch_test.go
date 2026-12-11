package executor

import (
	"context"
	"errors"
	"testing"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func TestWorkbenchTriggerDispatch(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := scheduler.New(store)
	defer s.Stop()
	// The data the fixture runs depend on is already published, so neither run
	// enters prechecking and both handlers execute inline.
	if err = scheduler.PublishDataReadiness(ctx, store, "2026-12-03", "facts", true, 1, nil, nil, 0, "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES (1,'market_postclose_expectation'),(2,'market_preopen_adjust')`); err != nil {
		t.Fatal(err)
	}
	seen := make(chan map[string]any, 2)
	s.Register("market_postclose_expectation", func(_ context.Context, _ int64, input map[string]any) (string, error) {
		seen <- input
		return "", errors.New("fixture failure")
	})
	s.Register("market_preopen_adjust", func(_ context.Context, _ int64, input map[string]any) (string, error) { seen <- input; return "", nil })
	dispatch := WorkbenchTrigger(s, nil)
	res, err := dispatch(ctx, "analysis.trigger", map[string]any{"domain": "market", "target_date": "2026-12-03", "scope_key": "global"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.(map[string]any)["run_id"].(string); !ok {
		t.Fatalf("expected string run ID: %v", res)
	}
	first := <-seen
	if first["formal"] != false || first["side_effect_policy"] != "none" || first["pipeline_protocol"] != EvidenceProtocol {
		t.Fatalf("unsafe manual options: %v", first)
	}
	res, err = dispatch(ctx, "expectation.preopen", map[string]any{"date": "2026-12-03"})
	if err != nil {
		t.Fatal(err)
	}
	second := <-seen
	if second["session_phase"] != "preopen" || second["target_date"] != "2026-12-03" {
		t.Fatalf("wrong dispatch: %v", second)
	}
	_, err = dispatch(ctx, "watch.due", nil)
	var apiErr *httpserver.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != 409 {
		t.Fatalf("expected 409 for unwired handler, got %v", err)
	}
}
