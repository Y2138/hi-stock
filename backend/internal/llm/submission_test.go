package llm

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"hi-stock/backend/internal/storage"
)

func TestSubmissionValidatesAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tool := SubmissionTool(store, SubmissionScope{RunID: 1, TaskCode: "report", BranchID: "main", Stage: "conclusion", SchemaVersion: "v1"}, ToolSpec{Name: "submit_report"}, func(args json.RawMessage) (any, error) {
		var v struct {
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal(args, &v); err != nil || v.Summary == "" {
			return nil, errors.New("missing summary")
		}
		return v, nil
	})
	if _, err := tool.Handler(ctx, json.RawMessage(`{}`)); err == nil {
		t.Fatal("missing summary accepted")
	}
	a, err := tool.Handler(ctx, json.RawMessage(`{"summary":"ok"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := tool.Handler(ctx, json.RawMessage(`{ "summary": "ok" }`))
	if err != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("receipt mismatch: %v %v %v", a, b, err)
	}
	var count int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM task_submission`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("submissions=%d err=%v", count, err)
	}
}
