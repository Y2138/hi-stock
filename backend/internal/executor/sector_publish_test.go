package executor

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestFormalSectorAutoAdoption(t *testing.T) {
	t.Setenv("WORKBENCH_READONLY", "0")
	t.Setenv("WORKBENCH_MODE", "takeover")
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := store.OLTP.Reader.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const day = "2026-12-07"
	const scheduled = day + "T09:55:00Z"
	anchor, _ := time.Parse(time.RFC3339, day+"T07:00:00Z")
	agents := []sectorIdentity{{Branch: "agent:7", Agent: 7, Version: 70, Model: 9}, {Branch: "agent:8", Agent: 8, Version: 80, Model: 9}}
	exec(`INSERT INTO job_definition(id,code) VALUES(1,?)`, sectorTask)
	newRun := func(id int64) sectorRun {
		exec(`INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,session_phase,scope_key,formal,side_effect_policy,scheduled_for) VALUES(?,1,?,'cron','running',1,'postclose','global',1,'full',?)`, id, day, scheduled)
		return sectorRun{ID: id, Attempt: 1, Formal: true, Day: day, Phase: "postclose", Policy: "full", Scope: "global", Trigger: "cron", Anchor: anchor, sectorFrozen: sectorFrozen{ForDate: "2026-12-08", Agents: agents}}
	}
	submit := func(id int64, b sectorIdentity, stage, raw string) {
		exec(`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES(?,?,?,?, 'v1',1,?,?,?,?)`, id, sectorTask, b.Branch, stage, b.Agent, b.Version, b.Model, raw)
	}
	const picks = `{"candidates":[{"code":"600001.SH","board_code":"A","reason":"走势确认","entry":{"invalidation":"跌破支撑"}},{"code":"600001.SH","board_code":"B"},{"code":"600002.SH","board_code":"A"},{"code":"600003.SH","board_code":"A"}]}`
	populate := func(id int64, complete bool) {
		submit(id, agents[0], "sector_candidates", picks)
		submit(id, agents[0], "sector_complete", `{}`)
		submit(id, agents[1], "sector_candidates", `{"candidates":[{"code":"600001.SH","board_code":"A"}]}`)
		if complete {
			submit(id, agents[1], "sector_complete", `{}`)
		}
	}

	run := newRun(1)
	populate(1, true)
	// Failure during index insert must roll back sector_analysis_result as well.
	exec(`CREATE TRIGGER reject_sector_index BEFORE INSERT ON analysis_run_index BEGIN SELECT RAISE(ABORT,'test rollback'); END`)
	if _, err := publishSectorRun(ctx, store, run, nil); err == nil || !strings.Contains(err.Error(), "test rollback") {
		t.Fatalf("expected projection error, got %v", err)
	}
	if count(`SELECT count(*) FROM sector_analysis_result`) != 0 {
		t.Fatalf("failed publish leaked result")
	}
	exec(`DROP TRIGGER reject_sector_index`)
	if _, err := publishSectorRun(ctx, store, run, nil); err != nil {
		t.Fatal(err)
	}
	var headline, artifacts string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.headline_json,j.artifacts FROM sector_analysis_result r JOIN analysis_run_index i USING(run_id) JOIN job_run j ON j.id=r.run_id WHERE r.run_id=1 AND i.formal=1 AND i.status='complete'`).Scan(&headline, &artifacts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(headline, `"formal":true`) || count(`SELECT count(*) FROM workbench_pool_entry WHERE source_run_id=1`) != 0 {
		t.Fatalf("bad published summary or leaked pool entries: %s", headline)
	}
	if _, err := publishSectorRun(ctx, store, run, nil); err != nil {
		t.Fatalf("same-attempt publish failed: %v", err)
	}
	exec(`UPDATE job_run SET attempt_count=2,evidence_replay_only=1 WHERE id=1`)
	run.Attempt, run.Replay = 2, true
	if _, err := publishSectorRun(ctx, store, run, nil); err != nil {
		t.Fatalf("replay publish failed: %v", err)
	}

	for i, tc := range []struct{ name, update string }{
		{"partial", ""},
		{"simulation", `run_snapshot='{"simulation":true}'`},
		{"replay", `evidence_replay_only=1`},
		{"manual", `trigger_kind='manual'`},
		{"intraday", `session_phase='intraday'`},
		{"forced", `force_refresh=1`},
		{"before close", `scheduled_for='2026-12-07T06:55:00Z'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(i + 2)
			r := newRun(id)
			populate(id, tc.name != "partial")
			if tc.update != "" {
				exec(`UPDATE job_run SET `+tc.update+` WHERE id=?`, id)
			} else {
				wrongAgent := agents[1]
				wrongAgent.Version++
				submit(id, wrongAgent, "sector_complete", `{}`)
			}
			_, err := publishSectorRun(ctx, store, r, nil)
			if (err != nil) != (tc.name == "partial") || count(`SELECT count(*) FROM analysis_run_index WHERE run_id=? AND formal=0`, id) != 1 || count(`SELECT count(*) FROM workbench_pool_entry WHERE source_run_id=?`, id) != 0 {
				t.Fatalf("unexpected write or publish error: %v", err)
			}
		})
	}

	// Legacy review runs still validate review integrity without writing pool entries.
	for i, mode := range []string{"missing", "changed", "empty", "selected"} {
		t.Run("review/"+mode, func(t *testing.T) {
			id := int64(50 + i)
			r := newRun(id)
			r.Reviewer = &sectorIdentity{Agent: 1, Version: 2, VersionNo: 1, Model: 9, Branch: sectorReviewBranch}
			r.Agents = []sectorIdentity{{Branch: "agent:17", Agent: 17, Version: 170, Model: 9}, {Branch: "agent:18", Agent: 18, Version: 180, Model: 9}}
			submit(id, r.Agents[0], "sector_candidates", `{"candidates":[{"code":"600001.SH","board_code":"A"},{"code":"600002.SH","board_code":"A"}]}`)
			submit(id, r.Agents[1], "sector_candidates", `{"candidates":[{"code":"600002.SH","board_code":"B"},{"code":"600003.SH","board_code":"B"},{"code":"600004.SH","board_code":"B"}]}`)
			var states []sectorState
			for _, agent := range r.Agents {
				submit(id, agent, "sector_complete", `{}`)
				s, err := loadSectorState(ctx, store, id, agent)
				if err != nil {
					t.Fatal(err)
				}
				states = append(states, s)
			}
			r.ReviewHash = sha256.Sum256([]byte(marketJSONString(states)))
			if mode != "missing" {
				r.Review = &sectorReview{Shortfall: "其余风险大"}
				for i, code := range []string{"600001.SH", "600002.SH", "600003.SH", "600004.SH"} {
					rank := 0
					if mode != "empty" && i == 1 {
						rank = 1
					}
					r.Review.Items = append(r.Review.Items, sectorReviewItem{Code: code, Rank: rank, Reason: "比较依据", Condition: "等待确认", Risk: "跌破"})
				}
			}
			if mode == "changed" {
				exec(`UPDATE task_submission SET content=replace(content,'600004.SH','600005.SH') WHERE run_id=?`, id)
			}
			report, err := publishSectorRun(ctx, store, r, nil)
			failed := mode == "missing" || mode == "changed"
			if (err != nil) != failed || count(`SELECT count(*) FROM analysis_run_index WHERE run_id=? AND formal=?`, id, !failed) != 1 {
				t.Fatal(report, err)
			}
			if count(`SELECT count(*) FROM workbench_pool_entry WHERE source_run_id=?`, id) != 0 {
				t.Fatal("retired pool received entries", report)
			}
			if !failed && count(`SELECT count(*) FROM job_run WHERE id=? AND json_extract(artifacts,'$[0].review.status')='complete' AND json_array_length(artifacts,'$[0].review.items')=4`, id) != 1 {
				t.Fatal("incomplete persisted review")
			}
		})
	}

	t.Run("retry_branch_preserves_formal_and_excludes_superseded", func(t *testing.T) {
		r := newRun(90)
		populate(90, true)
		// Archive agent:1's old receipts and add a fresh v1 receipt.
		exec(`UPDATE task_submission SET schema_version='superseded.v1.a1' WHERE run_id=90 AND branch_id=?`, agents[1].Branch)
		submit(90, agents[1], "sector_complete", `{"empty_reason":"fresh"}`)
		if _, err := publishSectorRun(ctx, store, r, nil); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE job_run SET attempt_count=2,evidence_replay_only=1 WHERE id=90`)
		r.Attempt, r.Replay, r.RetryBranch = 2, true, agents[1].Branch
		if _, err := publishSectorRun(ctx, store, r, nil); err != nil {
			t.Fatal(err)
		}
		var formal bool
		var subs int
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.formal<>0, json_extract(r.branches_json,'$.submissions') FROM analysis_run_index i JOIN sector_analysis_result r USING(run_id) WHERE i.run_id=90`).Scan(&formal, &subs); err != nil {
			t.Fatal(err)
		}
		// Only active v1 rows count (2 for agent:0 + 1 for agent:1 = 3, excluding 2 superseded rows).
		if !formal || subs != 3 {
			t.Fatalf("expected formal=true and submissions=3, got formal=%v subs=%d", formal, subs)
		}
	})
}
