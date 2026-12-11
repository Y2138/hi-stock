package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestAgentTaskRunRetry(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var first, second atomic.Int32
	var recovered, blockModel atomic.Bool
	modelStarted := make(chan struct{}, 1)
	const secret = "fixture-only-agent-task-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+secret || !strings.Contains(body.Messages[1].Content, "2026-01-05") {
			t.Error("missing credentials or target date")
			w.WriteHeader(400)
			return
		}
		if body.Model == "model-a" {
			first.Add(1)
			if !strings.Contains(body.Messages[0].Content, "first persona") || !strings.Contains(body.Messages[1].Content, "custom workflow") || len(body.Tools) == 0 {
				t.Error("missing prompt or allowed tools")
			}
			for _, tool := range body.Tools {
				if strings.Contains(tool.Function.Name, "portfolio") || strings.Contains(tool.Function.Name, "sector") {
					t.Errorf("unexpected tool %s", tool.Function.Name)
				}
			}
			if len(body.Messages) == 2 {
				io.WriteString(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_market_bars","arguments":"{\"codes\":[\"A.SH\"]}"}}]}}]}`)
				return
			}
			if text := body.Messages[len(body.Messages)-1].Content; !strings.Contains(text, `"close":11`) || strings.Contains(text, `"close":99`) {
				t.Errorf("wrong evidence: %s", text)
			}
		} else {
			second.Add(1)
			if !recovered.Load() {
				w.WriteHeader(400)
				io.WriteString(w, secret)
				return
			}
			if body.Model != "model-b-v2" || body.Messages[0].Content != "updated persona" {
				t.Error("retry did not use current configured version")
			}
			if blockModel.Load() {
				modelStarted <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
					t.Error("closing executor did not cancel upstream model request")
				}
				return
			}
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, "model output "+secret)
	}))
	defer server.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,name,kind) VALUES (1,'A.SH','A','stock')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,prev_close,fetched_at) VALUES (1,'day','2026-01-05','2026-01-05 07:00:00+00',11,10,'2026-01-05 08:00:00+00'),(1,'day','2026-01-06','2026-01-06 07:00:00+00',99,11,'2026-01-06 08:00:00+00')`,
	} {
		if _, err := store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(10,'fixture','openai-completions',?,?,1)`, server.URL, secret)
	exec(`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(10,10,'model-a',1),(11,10,'model-b',1),(12,10,'model-b-v2',1)`)
	exec(`INSERT INTO job_prompt_revision(id,prompt_id,revision_no,content) VALUES(10,10,1,'first persona'),(11,11,1,'second persona'),(12,12,1,'updated persona'),(13,13,1,'custom workflow')`)
	exec(`INSERT INTO agent(id,name,status) VALUES(10,'First','enabled'),(11,'Second','enabled')`)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(10,10,1,10,10,'["market"]'),(11,11,1,11,11,'["board","web_search"]')`)
	exec(`INSERT INTO job_definition(id,code,name,config) VALUES(10,'agent_task_test','Fixture task','{"pipeline":"agent_branches","agents":["10","11"]}')`)
	exec(`INSERT INTO agent_task_prompt(agent_id,task_code,prompt_id) VALUES(10,'agent_task_test',13)`)
	tasks := NewAgentTasks(store)
	defer tasks.Close()
	view := func(result any, err error) map[string]any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result.(map[string]any)
	}
	initial := view(tasks.Run(ctx, 10, "2026-01-05", false))
	if initial["status"] != "partial" || first.Load() != 2 || second.Load() != 1 {
		t.Fatalf("initial = %#v (calls %d/%d)", initial, first.Load(), second.Load())
	}
	id, _ := strconv.ParseInt(initial["run_id"].(string), 10, 64)
	if reuse := view(tasks.Run(ctx, 10, "2026-01-05", false)); reuse["run_id"] != initial["run_id"] || reuse["reused"] != true {
		t.Fatalf("dedup = %#v", reuse)
	}
	count := func(q string, want int) {
		t.Helper()
		var got int
		if err := store.OLTP.Reader.QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, want %d (%v)", q, got, want, err)
		}
	}
	count(`SELECT count(*) FROM agent_tool_evidence`, 1)
	count(`SELECT count(*) FROM model_call_slot`, 0)
	exec(`UPDATE job_run SET artifacts=json_insert(artifacts,'$[#]',json('{"kind":"keep_me","value":9007199254740993}')) WHERE id=?`, id)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(12,11,2,12,12,'["board"]')`)
	recovered.Store(true)
	retried := view(tasks.Retry(ctx, id))
	if retried["run_id"] != initial["run_id"] || retried["date"] != "2026-01-05" || retried["status"] != "success" || retried["reused"] != false || first.Load() != 2 || second.Load() != 2 {
		t.Fatalf("retry = %#v (calls %d/%d)", retried, first.Load(), second.Load())
	}
	slots := retried["slots"].([]json.RawMessage)
	if string(slots[0]) != string(initial["slots"].([]json.RawMessage)[0]) || !strings.Contains(string(slots[1]), `"attempts":2`) || !strings.Contains(string(slots[1]), `"agent_version_id":"11"`) || !strings.Contains(string(slots[1]), `"executed_version_id":"12"`) || strings.Contains(string(slots[1]), secret) {
		t.Fatalf("slots not preserved/redacted: %s", slots)
	}
	count(`SELECT count(*) FROM job_run WHERE artifacts LIKE '%9007199254740993%' AND attempt_count=2`, 1)
	if reuse := view(tasks.Retry(ctx, id)); reuse["reused"] != true || second.Load() != 2 {
		t.Fatalf("retry no-op = %#v", reuse)
	}
	if force := view(tasks.Run(ctx, 10, "2026-01-05", true)); force["run_id"] == initial["run_id"] || force["status"] != "success" || force["reused"] != false {
		t.Fatalf("force = %#v", force)
	}

	blockModel.Store(true)
	type outcome struct {
		view any
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := tasks.Run(ctx, 10, "2026-01-05", true)
		done <- outcome{result, err}
	}()
	select {
	case <-modelStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("model did not start")
	}
	inFlight := view(tasks.Run(ctx, 10, "2026-01-05", false))
	if inFlight["reused"] != true || inFlight["status"] != "running" {
		t.Fatalf("concurrent run = %v", inFlight)
	}
	tasks.Close()
	finished := <-done
	terminal := view(finished.view, finished.err)
	if terminal["status"] != "partial" || terminal["run_id"] != inFlight["run_id"] {
		t.Fatalf("shutdown result = %v", terminal)
	}
	count(`SELECT count(*) FROM job_run WHERE status='running'`, 0)
	count(`SELECT count(*) FROM model_call_slot`, 0)
}
