package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestMeteredScheduledChildKeepsParentIsolated(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count) VALUES (89,'running',1),(90,'running',2)`); err != nil {
		t.Fatal(err)
	}
	parent, err := withRunUsage(ctx, s, 89)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = withRunUsage(parent, s, 90); err == nil {
		t.Fatal("branch rebound without scheduler admission")
	}
	h := RunUsage(s, func(child context.Context, id int64, _ map[string]any) (string, error) {
		owner, ok := llm.BoundOwner(child)
		if !ok || owner.RunID != 90 || owner.Attempt != 2 || owner.RunKey != "job_run:90" {
			t.Fatalf("child: %+v", owner)
		}
		return "ok", nil
	})
	if _, err = h(parent, 90, nil); err != nil {
		t.Fatal(err)
	}
	if owner, _ := llm.BoundOwner(parent); owner.RunID != 89 {
		t.Fatal(owner)
	}
}

// Independent requests on the same run may finish in any order. Each reserves
// its own key, reports the provider's input/output usage, and closes only its
// own running record. Unknown values stay nil rather than becoming zero.
func TestMeteredLocalOpenAIUsage(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	defer store.OLTP.Checkpoint(ctx)
	if _, err := store.OLTP.Writer.ExecContext(ctx, `INSERT INTO job_run(id,status,attempt_count,created_at,target_date) VALUES (42,'running',1,'2026-01-05T00:00:00Z','2026-01-05')`); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":120,"completion_tokens":8,"total_tokens":128}}`)
	}))
	defer srv.Close()
	cfg := &llm.ModelConfig{ModelID: 7, BaseURL: srv.URL, ModelKey: "fixture"}
	ctx, err = WithRunUsage(ctx, store, 42, "step", 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp, err := llm.NewClient(0).ChatWithOptions(ctx, cfg, nil, nil, llm.ChatOptions{}); err != nil || resp == nil {
				t.Errorf("response=%v err=%v", resp, err)
			}
		}()
	}
	wg.Wait()
	var count int
	var input, output int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(input_tokens),0),COALESCE(SUM(output_tokens),0) FROM agent_run_metric WHERE run_key LIKE 'job_run:42:step:turn:%:1' AND status='complete'`).Scan(&count, &input, &output); err != nil || count != 8 || input != 960 || output != 64 {
		t.Fatalf("rows=%d input=%d output=%d err=%v", count, input, output, err)
	}
}

func TestMeteredProviderAbsenceAndInactiveAttempt(t *testing.T) {

	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	defer store.OLTP.Checkpoint(ctx)
	if _, err := store.OLTP.Writer.ExecContext(ctx, `INSERT INTO job_run(id,status,attempt_count,created_at,target_date) VALUES (99,'running',2,'2026-01-05T00:00:00Z','2026-01-05')`); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"done"}}]}`)
	}))
	defer srv.Close()
	cfg := &llm.ModelConfig{ModelID: 7, BaseURL: srv.URL, ModelKey: "fixture"}
	ctx, err = WithRunUsage(ctx, store, 99, "step", 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := llm.NewClient(0).ChatWithOptions(ctx, cfg, nil, nil, llm.ChatOptions{})
	var input, output *int64
	var status string
	if resp == nil {
		t.Fatalf("model response=%v", err)
	}
	if qerr := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status,input_tokens,output_tokens FROM agent_run_metric WHERE run_key LIKE 'job_run:99:step:turn:%:2'`).Scan(&status, &input, &output); qerr != nil || input != nil || output != nil || status != "complete" {
		t.Fatalf("unknown usage was invented: %v %v %v %v", input, output, status, qerr)
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_run SET attempt_count=3 WHERE id=99`); err != nil {
		t.Fatal(err)
	}
	if _, err := llm.NewClient(0).Chat(ctx, cfg, nil, nil); err == nil {
		t.Fatal("inactive attempt admitted")
	}
	var n int
	if err := store.OLTP.Reader.QueryRow(`SELECT COUNT(*) FROM agent_run_metric`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("inactive attempt reserved a row: %d %v", n, err)
	}
}

func TestMeteredLoopRetryAndCancellation(t *testing.T) {
	store, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.OLTP.Exec(t.Context(), `INSERT INTO job_run(id,status,attempt_count,created_at,target_date) VALUES (42,'running',2,'2026-01-05T00:00:00Z','2026-01-05')`); err != nil {
		t.Fatal(err)
	}
	root, err := withRunUsage(t.Context(), store, 42)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"retry", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, err := BranchUsage(root, 42, mode, 2, 7)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var hits atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				switch mode {
				case "retry":
					if n == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
				case "cancel":
					cancel()
				case "timeout":
					time.Sleep(300 * time.Millisecond)
				}
			}))
			defer srv.Close()
			acquired, released := 0, 0
			opts := llm.LoopOptions{Timeout: 5 * time.Second, BeforeModel: func(context.Context) (func(), error) { acquired++; return func() { released++ }, nil }}
			if mode == "timeout" {
				opts.ModelTurnTimeout = 150 * time.Millisecond
			}
			result, err := llm.RunAgentLoopWithOptions(ctx, &llm.Client{HTTP: srv.Client()}, &llm.ModelConfig{BaseURL: srv.URL}, "", "ping", nil, opts)
			if acquired != 1 || released != 1 {
				t.Fatalf("acquired=%d released=%d", acquired, released)
			}
			var rows, failed, complete, cancelled, tokens int
			if qerr := store.OLTP.Reader.QueryRow(`SELECT COUNT(*),COUNT(*) FILTER (WHERE status='failed'),COUNT(*) FILTER (WHERE status='complete'),COUNT(*) FILTER (WHERE status='cancelled'),COALESCE(SUM(input_tokens+output_tokens),0) FROM agent_run_metric WHERE run_key LIKE ? AND model_id=7 AND finished_at IS NOT NULL`, "job_run:42:"+mode+":turn:%:2").Scan(&rows, &failed, &complete, &cancelled, &tokens); qerr != nil {
				t.Fatal(qerr)
			}
			if mode == "retry" {
				if err != nil || hits.Load() != 2 || rows != 2 || failed != 1 || complete != 1 || tokens != 7 || result.Usage.TotalTokens != 7 {
					t.Fatalf("hits=%d rows=%d failed=%d complete=%d tokens=%d err=%v", hits.Load(), rows, failed, complete, tokens, err)
				}
			} else {
				want := context.Canceled
				if mode == "timeout" {
					want = context.DeadlineExceeded
				}
				if !errors.Is(err, want) || hits.Load() != 1 || rows != 1 || cancelled != 1 {
					t.Fatalf("hits=%d rows=%d cancelled=%d err=%v", hits.Load(), rows, cancelled, err)
				}
			}
		})
	}
}
