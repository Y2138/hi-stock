package executor

import (
	"hi-stock/backend/internal/datasource"
	"testing"
	"time"
)

func TestManualEventTimeAndSource(t *testing.T) {
	cutoff := time.Date(2026, 12, 15, 17, 0, 0, 0, marketTZ)
	r := manualRequest{Kind: "events", Subject: "all", Day: "2026-12-15", Phase: "postclose", Cutoff: cutoff}
	raw := []datasource.NewsItem{
		{ExternalID: "late", PublishedAt: "2026-12-15T17:00:00.000000001+08:00", Title: "future"},
		{ExternalID: "bad", PublishedAt: "unknown", Title: "bad"},
		{ExternalID: "old", PublishedAt: "2026-12-13 09:00:00", Title: "stale"},
		{ExternalID: "a", PublishedAt: "2026-12-15 14:59:58", Title: "session"},
		{ExternalID: "b", PublishedAt: "2026-12-15T08:00:00Z", Content: "after"},
		{ExternalID: "c", PublishedAt: "2026-12-15 16:00:00", Title: "after"},
	}
	got := mergeManualEvents(r, manualFlashMessages(raw, r.Cutoff))
	if len(got) != 2 || got[0].Ref != "news:jin10:b" || !got[0].AfterQuote || got[1].AfterQuote {
		t.Fatal(got)
	}
	if !sameEventSession(r, cutoff.Add(time.Minute)) || sameEventSession(r, cutoff.AddDate(0, 0, 1)) {
		t.Fatal("wrong postclose session")
	}
	r.Phase = "intraday"
	r.Cutoff = cutoff.Add(-2*time.Hour - time.Second)
	if sameEventSession(r, r.Cutoff.Add(time.Second)) {
		t.Fatal("crossed session")
	}
}

func TestManualEventFrozenContext(t *testing.T) {
	ctx := t.Context()
	store := maintenanceTestStore(t)
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,name) VALUES(82,'workbench_manual_research','手动研究')`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(10,'fixture','openai-completions','http://127.0.0.1:1','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(10,10,'one',1)`,
		`INSERT INTO job_prompt_revision(id,prompt_id,revision_no,content) VALUES(10,10,1,'main prompt')`,
		`INSERT INTO agent(id,name,status,is_main) VALUES(10,'one','enabled',1)`,
		`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(20,10,1,10,10,'["market"]')`,
	} {
		if _, err := store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	r := manualRequest{Kind: "events", Subject: "all", Day: "2020-01-02", Phase: "postclose", Cutoff: time.Date(2020, 1, 2, 17, 0, 0, 0, marketTZ)}
	targets, err := manualEventTargets(ctx, store, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].AgentID != 10 || targets[0].VersionID != 20 || targets[0].ModelID != 10 || targets[0].Prompt != "main prompt" || !targets[0].AsOf.Equal(r.Cutoff) || len(targets[0].Gaps) == 0 {
		t.Fatal(targets)
	}
	valid := marketMessage{Ref: "news:jin10:1", PublishedAt: "2020-01-02T16:59:59+08:00", Title: "valid", SourceURL: marketNewsFeed}
	late := marketMessage{Ref: "news:jin10:2", PublishedAt: "2020-01-02T17:00:01+08:00", Title: "late", SourceURL: marketNewsFeed}
	targets[0].Facts = manualEventFacts{FetchedAt: r.Cutoff.Add(2 * time.Second), Messages: []marketMessage{valid, late}}
	frozen := marketJSONString(map[string]any{"manual_frozen": map[string]any{"request": r, "targets": targets}})
	ref, _, err := store.Blobs.Put([]byte(frozen))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.OLTP.Exec(ctx, `INSERT INTO job_run(job_id,scope_key,session_phase,target_date,status,finished_at,run_snapshot) VALUES(82,'manual:events:all','postclose','2020-01-02','success','2020-01-02T09:00:03.000000001Z',?)`, ref); err != nil {
		t.Fatal(err)
	}
	r.Cutoff = r.Cutoff.Add(3 * time.Second)
	if msgs, err := manualEventContext(ctx, store, r); err != nil || len(msgs) != 0 {
		t.Fatalf("late run: %v %v", msgs, err)
	}
	r.Cutoff = r.Cutoff.Add(time.Second)
	if msgs, err := manualEventContext(ctx, store, r); err != nil || len(msgs) != 1 || msgs[0].Title != "valid" || !msgs[0].AfterQuote {
		t.Fatalf("frozen: %v %v", msgs, err)
	}
	r.Phase = "intraday"
	if msgs, err := manualEventContext(ctx, store, r); err != nil || len(msgs) != 0 {
		t.Fatalf("wrong phase: %v %v", msgs, err)
	}
}
