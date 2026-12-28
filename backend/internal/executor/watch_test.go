package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func TestWatchDailyResearchAndReplay(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var recovered atomic.Bool
	var a, b atomic.Int32
	const secret = "watch-fixture-key-not-for-use"
	model := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		var body struct {
			Model string
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
			Messages []struct{ Role, Content string }
		}
		if e := json.NewDecoder(req.Body).Decode(&body); e != nil {
			t.Error(e)
			res.WriteHeader(400)
			return
		}
		if req.Header.Get("Authorization") != "Bearer "+secret || len(body.Messages) < 2 || !strings.Contains(body.Messages[1].Content, `"close":11`) || strings.Contains(body.Messages[1].Content, `"close":999`) {
			t.Error("expected frozen evidence and model credentials")
			res.WriteHeader(400)
			return
		}
		for _, tool := range body.Tools {
			if tool.Function.Name == "search_experiences" {
				t.Error("market-only watch received memory")
			}
		}
		if body.Model == "one" {
			a.Add(1)
		} else if body.Model == "two" {
			b.Add(1)
			if !recovered.Load() {
				res.WriteHeader(400)
				fmt.Fprint(res, secret)
				return
			}
		} else {
			t.Errorf("unexpected model %s", body.Model)
			res.WriteHeader(400)
			return
		}
		args := `{"summary":"fixture analysis","points":["point"],"evidence":["bar:A.SH:2026-01-05:raw"],"counter_evidence":[],"invalidation":"invalidated below evidence range","gaps":[]}`
		fmt.Fprintf(res, `{"choices":[{"message":{"tool_calls":[{"id":"call","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, watchSubmit, args)
	}))
	defer model.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := st.OLTP.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	olap := func(q string) {
		t.Helper()
		if _, e := st.OLAP.DB.ExecContext(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO job_definition(code,name) VALUES('workbench_watch_daily','fixture daily')`)
	exec(`INSERT INTO workbench_watch_item(id,instrument_code,active,daily_enabled,daily_agent_ids) VALUES(1,'A.SH',1,1,'["11","10"]'),(2,'B.SH',1,1,'["10"]'),(3,'C.SH',1,0,'["10"]'),(4,'D.SH',0,1,'["10"]')`)
	exec(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(10,'fixture','openai-completions',?,?,1)`, model.URL, secret)
	exec(`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(10,10,'one',1),(11,10,'two',1)`)
	exec(`INSERT INTO job_prompt_revision(id,prompt_id,revision_no,content) VALUES(10,10,1,'persona one'),(11,11,1,'persona two')`)
	exec(`INSERT INTO agent(id,name,status) VALUES(10,'one','enabled'),(11,'two','enabled')`)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(20,10,1,10,10,'["market"]'),(21,11,1,11,11,'["market"]')`)
	olap(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2026-01-02',true,'2026-01-01 00:00:00+00'),('2026-01-05',true,'2026-01-01 00:00:00+00')`)
	olap(`INSERT INTO market_instrument(id,code,name,kind) VALUES(1,'A.SH','A','stock')`)
	olap(`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,fetched_at,adjustment) VALUES (1,'day','2026-01-02','2026-01-02 07:00:00+00',10,'2026-01-02 08:00:00+00','raw'),(1,'day','2026-01-05','2026-01-05 07:00:00+00',11,'2026-01-05 08:00:00+00','raw'),(1,'day','2026-01-05','2026-01-05 07:00:00+00',999,'2026-01-06 08:00:00+00','raw')`)
	s := scheduler.New(st)
	w := NewWatchExecutors(st, s)
	s.Register(watchDailyCode, w.Daily)
	s.Register(watchResearchCode, w.Research)
	const day = "2026-01-05"
	due, err := w.Due(ctx, s, map[string]any{"date": day})
	if err != nil {
		t.Fatal(err)
	}
	d := due.(map[string]any)
	ran := d["ran"].([]any)
	waiting := d["waiting"].([]any)
	if len(ran) != 1 || len(waiting) != 1 || d["skipped"] != float64(1) || a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("due=%#v calls=%d/%d", d, a.Load(), b.Load())
	}
	child := ran[0].(map[string]any)
	id := child["run_id"].(string)
	key := watchKey(day, 1, "scheduled", []string{"10", "11"}, "")
	var raw string
	if e := st.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=?`, id).Scan(&raw); e != nil {
		t.Fatal(e)
	}
	var artifacts []watchArtifact
	if e := sectorDecode(st, raw, &artifacts); e != nil {
		t.Fatal(e)
	}
	if len(artifacts) != 1 || artifacts[0].Kind != agentBranches || artifacts[0].Key != key || artifacts[0].Slots["10"].VersionID != "20" || child["status"] != "partial" || strings.Contains(raw, secret) {
		t.Fatalf("unexpected child artifact: %s", raw)
	}
	if _, e := w.Due(ctx, s, map[string]any{"date": day}); e != nil || a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("same due reran existing children: %v", e)
	}
	olap(`DELETE FROM market_bar`)
	recovered.Store(true)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(22,11,2,10,10,'["market"]')`)
	if _, e := w.Retry(ctx, s, map[string]any{"run_id": id}); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status string
		if e := st.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run WHERE id=?`, id).Scan(&status); e != nil {
			t.Fatal(e)
		}
		if status == "success" {
			break
		}
		if status != "running" || time.Now().After(deadline) {
			t.Fatalf("retry status %s", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if a.Load() != 1 || b.Load() != 2 {
		t.Fatalf("retry did not exclusively replay failed frozen version: %d/%d", a.Load(), b.Load())
	}
}

func TestWatchBusinessKeyOrderAndRerun(t *testing.T) {
	a := watchKey("2026-01-05", 7, "manual", []string{"11", "10"}, "retry_123")
	if a != "workbench_watch_research:manual:2026-01-05:7:cc8a76beb67f:retry_123" {
		t.Fatalf("key %s", a)
	}
	if a != watchKey("2026-01-05", 7, "manual", []string{"10", "11"}, "retry_123") {
		t.Fatal("agent order changed the key")
	}
}
