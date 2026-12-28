package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/research"
	"hi-stock/backend/internal/scheduler"
)

// Runtime locks are evaluated on the same read snapshot as the manifest.
// They are not part of its identity: a delivered message must never be replayed.
type deliveryLocks struct {
	Notifications int `json:"notifications"`
	Emails        int `json:"emails"`
	ShadowActions int `json:"shadow_actions"`
}

func deliveryStatus(ctx context.Context, tx *sql.Tx) (deliveryLocks, error) {
	var d deliveryLocks
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM notification_delivery WHERE status IN ('pending','sending')),
 (SELECT count(*) FROM email_delivery WHERE status IN ('pending','sending')),
 (SELECT count(*) FROM analysis_action_intent i JOIN job_run r ON r.id=i.run_id WHERE r.scope_key IN ('market_shadow','trend_shadow','chip_shadow','relay_shadow'))`).Scan(&d.Notifications, &d.Emails, &d.ShadowActions)
	return d, err
}

// Keep only operational IDs, schedule state and version references. Do not
// store model snapshots, raw job configuration, memory text or credentials.
func checkpointManifest(ctx context.Context, tx *sql.Tx) (map[string]any, bool, error) {
	var requested, done, active, missing int
	var issue, checked sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT requested,done,issue,checked_at,
 (SELECT count(*) FROM job_run WHERE status IN ('queued','prechecking','acquiring','running','committing'))+(SELECT count(*) FROM data_job_run WHERE status IN ('queued','running','prechecking')),
 (SELECT count(*) FROM research_claim c JOIN job_run r ON r.id=c.run_id WHERE r.status IN ('success','partial') AND NOT EXISTS(SELECT 1 FROM research_outcome o WHERE o.claim_id=c.claim_id)) FROM research_watermark WHERE singleton=1`).Scan(&requested, &done, &issue, &checked, &active, &missing)
	if err != nil {
		return nil, false, err
	}
	m := map[string]any{"protocol": "legacy.inventory.v2", "publisher": "legacy", "dependencies": scheduler.BlockingPlan(), "shadow_modes": research.ShadowModes(), "observer": os.Getenv("HISTOCK_DISABLE_OBSERVE") != "1", "lesson_hints": os.Getenv("HISTOCK_DISABLE_LESSON_HINTS") != "1", "requested": requested, "done": done, "active": active, "missing": missing}
	// Only aggregate fingerprints leave this transaction. Never include provider
	// credentials, session contents, or mutable last-run timestamps.
	for key, query := range map[string]string{
		"task_policy":       `SELECT json_group_array(json_array(id,job_type,strategy_code,agent_role,execution_scope,prompt_id,config) ORDER BY id) FROM job_definition`,
		"agent_permissions": `SELECT json_group_array(json_array(v.id,v.agent_id,v.tools) ORDER BY v.id) FROM agent_version v WHERE v.id=(SELECT id FROM agent_version WHERE agent_id=v.agent_id ORDER BY version_no DESC,id DESC LIMIT 1)`,
		"model_routes":      `SELECT json_group_array(json_array(m.id,m.provider_id,m.model_key,m.reasoning,m.context_window,m.max_tokens,m.enabled,p.enabled,p.provider_key,p.api_protocol,p.base_url,(SELECT max(id) FROM research_evaluation e WHERE e.model_id=m.id)) ORDER BY m.id) FROM llm_model m JOIN llm_provider p ON p.id=m.provider_id`,
		"trial_policy":      `SELECT json_group_array(json_array(lesson_id,scope,method,plan_json,source_json) ORDER BY lesson_id) FROM research_trial`,
	} {
		var raw string
		if err := tx.QueryRowContext(ctx, query).Scan(&raw); err != nil {
			return nil, false, err
		}
		m[key] = hashText(raw)
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.claim_id,c.body FROM research_claim c JOIN job_run j ON j.id=c.run_id JOIN research_outcome o ON o.claim_id=c.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=c.claim_id) WHERE j.status IN ('success','partial') AND o.status IN ('pending','unknown')`)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	bodies := map[string]string{}
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, false, err
		}
		bodies[id] = hashText(body)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	m["claim_digests"] = bodies
	for _, section := range []struct{ name, query string }{
		{"jobs", `SELECT json_group_array(json_object('id',d.id,'code',d.code,'enabled',d.enabled,'cron',d.cron,'trading_day_only',d.trading_day_only,'prompt_revision',p.current_revision_id,'model',d.model_id,'priority',d.priority,'phase',d.phase) ORDER BY d.id) FROM job_definition d LEFT JOIN job_prompt p ON p.id=d.prompt_id`},
		{"agents", `SELECT json_group_array(json_array(a.id,a.status,v.id,v.model_id,v.prompt_revision_id) ORDER BY a.id) FROM agent a LEFT JOIN agent_version v ON v.id=(SELECT id FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC,id DESC LIMIT 1)`},
		{"strategies", `SELECT json_group_array(json_array(id,sha256,injection_order) ORDER BY id) FROM strategy_document`},
		{"memory_versions", `SELECT json_group_array(json_array(id,memory_version,status,supersedes_id,updated_at) ORDER BY id) FROM agent_memory_artifact`},
		{"trials", `SELECT json_group_array(json_array(t.lesson_id,t.locked_at,e.revision,e.state) ORDER BY t.lesson_id) FROM research_trial t LEFT JOIN research_trial_event e ON e.lesson_id=t.lesson_id AND e.revision=(SELECT max(revision) FROM research_trial_event WHERE lesson_id=t.lesson_id)`},
		{"pending", `SELECT json_group_array(json_array(c.claim_id,c.run_id,c.domain,c.for_date,o.revision,o.status,o.fact_version) ORDER BY c.claim_id) FROM research_claim c JOIN job_run r ON r.id=c.run_id JOIN research_outcome o ON o.claim_id=c.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=c.claim_id) WHERE r.status IN ('success','partial') AND o.status IN ('pending','unknown')`},
	} {
		var raw string
		if err := tx.QueryRowContext(ctx, section.query).Scan(&raw); err != nil {
			return nil, false, err
		}
		m[section.name] = json.RawMessage(raw)
	}
	return m, active == 0 && missing == 0 && requested == done && checked.Valid && !issue.Valid, nil
}

func (a *API) researchCheckpoint(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	var input struct {
		Digest string `json:"digest"`
	}
	if r.Method == http.MethodPost {
		if err := httpserver.ReadJSON(r, &input); err != nil {
			return nil, err
		}
		if len(input.Digest) != 64 {
			return nil, badRequest("请先读取当前检查点指纹")
		}
	}
	var response map[string]any
	inspect := func(tx *sql.Tx) error {
		m, idle, err := checkpointManifest(ctx, tx)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		key := hashText(string(raw))
		delivery, err := deliveryStatus(ctx, tx)
		if err != nil {
			return err
		}
		idle = idle && delivery == (deliveryLocks{})
		response = map[string]any{"delivery_locks": delivery, "digest": key, "can_record": idle, "can_switch": false, "manifest": m}
		if r.Method == http.MethodPost {
			if !idle || key != input.Digest {
				return conflict("CHECKPOINT_STALE", "任务或通知在途、影子动作异常、核验未完成或版本已变化，请重新盘点")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO research_checkpoint(digest,created_at,manifest) VALUES(?,?,?) ON CONFLICT(digest) DO NOTHING`, key, time.Now().UTC().Format(time.RFC3339Nano), string(raw)); err != nil {
				return err
			}
		}
		lookup := r.URL.Query().Get("digest")
		if lookup == "" || r.Method == http.MethodPost {
			lookup = key
		}
		var stored, stamp string
		err = tx.QueryRowContext(ctx, `SELECT manifest,created_at FROM research_checkpoint WHERE digest=?`, lookup).Scan(&stored, &stamp)
		if errors.Is(err, sql.ErrNoRows) {
			if lookup != key {
				return notFound("CHECKPOINT_NOT_FOUND", "没有该版本")
			}
			response["recorded"] = false
			return nil
		}
		if err != nil {
			return err
		}
		if hashText(stored) != lookup {
			return conflict("CHECKPOINT_INVALID", "检查点内容未通过校验")
		}
		diff, err := checkpointContinuity(ctx, tx, []byte(stored), raw)
		if err != nil {
			return err
		}
		response["continuity"] = diff
		response["recorded"] = true
		response["created_at"] = stamp
		response["matches_current"] = lookup == key
		response["digest"] = lookup
		response["manifest"] = json.RawMessage(stored)
		response["can_record"] = idle && lookup == key
		return nil
	}
	if r.Method == http.MethodPost {
		err := a.store.OLTP.WithTx(ctx, inspect)
		return response, err
	}
	tx, err := a.store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	err = inspect(tx)
	return response, err
}
