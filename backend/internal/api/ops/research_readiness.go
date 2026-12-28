package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
)

func (a *API) blindPanel(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	panel, err := research.IntradayPanel(r.Context(), a.store, id)
	if err != nil {
		return nil, notFound("BLIND_UNAVAILABLE", research.ErrBlindPanel.Error())
	}
	return panel, nil
}
func (a *API) researchComparisons(_ http.ResponseWriter, r *http.Request) (any, error) {
	return research.CompareIntraday(r.Context(), a.store, time.Now().UTC())
}

func (a *API) researchHandover(_ http.ResponseWriter, r *http.Request) (any, error) {
	return research.Handover(r.Context(), a.store, time.Now().UTC())
}

func (a *API) researchQuality(_ http.ResponseWriter, r *http.Request) (any, error) {
	h, err := research.Handover(r.Context(), a.store, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return h.Quality(), nil
}

// Diagnostics are deliberately distinct from a grant to publish. The latest
// attempt wins, even when it failed or was less comprehensive than an old one.
type modelCheck struct {
	Model         int64     `json:"model_id"`
	Agents        int       `json:"agents"`
	Evaluation    int64     `json:"evaluation_id"`
	Tier          string    `json:"diagnostic_tier"`
	Status        string    `json:"status"`
	Expires       time.Time `json:"expires_at"`
	ShadowAllowed bool      `json:"shadow_allowed"`
}

func challengeDigest() string {
	return hashText(marshalJSON([]any{challengeProtocol, challengePrompt, auditPrompt, challengeTools(), challengeData(1), challengeData(2), challengeData(3)}))
}
func modelChecks(ctx context.Context, tx *sql.Tx, now time.Time) ([]modelCheck, error) {
	rows, err := tx.QueryContext(ctx, `WITH active AS (SELECT coalesce(v.model_id,0) AS model,count(*) AS agents FROM agent a LEFT JOIN agent_version v ON v.id=(SELECT id FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC,id DESC LIMIT 1) WHERE a.status='enabled' GROUP BY coalesce(v.model_id,0))
 SELECT a.model,a.agents,coalesce(e.id,0),coalesce(e.report_json,''),coalesce(e.suite_hash,''),coalesce(m.provider_id,0),coalesce(m.model_key,''),coalesce(p.provider_key,''),coalesce(p.api_protocol,'openai'),coalesce(m.reasoning,0),coalesce(m.enabled,1) AND coalesce(p.enabled,1) AND length(trim(coalesce(p.api_key,'')))>0,coalesce(m.updated_at,''),coalesce(p.updated_at,'')
 FROM active a LEFT JOIN llm_model m ON m.id=a.model LEFT JOIN llm_provider p ON p.id=m.provider_id LEFT JOIN research_evaluation e ON e.id=(SELECT max(id) FROM research_evaluation WHERE model_id=a.model) ORDER BY a.model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []modelCheck{}
	suite := research.EvaluationSuite()
	for rows.Next() {
		var m modelCheck
		var report, hash, key, route, proto, modelAt, routeAt string
		var provider int64
		var reasoning, enabled bool
		if err := rows.Scan(&m.Model, &m.Agents, &m.Evaluation, &report, &hash, &provider, &key, &route, &proto, &reasoning, &enabled, &modelAt, &routeAt); err != nil {
			return nil, err
		}
		var e struct {
			Provider  int64              `json:"provider_id"`
			Model     int64              `json:"model_id"`
			Checked   time.Time          `json:"checked_at"`
			Expires   time.Time          `json:"expires_at"`
			Score     research.EvalScore `json:"score"`
			Challenge struct {
				Protocol, Digest string
				Trials           []challengeTrial
			} `json:"challenge"`
		}
		m.Tier = "unqualified"
		m.Status = "unverified"
		if !enabled || m.Model == 0 || provider == 0 {
			m.Status = "unavailable"
		} else if m.Evaluation != 0 && json.Unmarshal([]byte(report), &e) == nil {
			m.Expires = e.Expires
			stale := false
			for _, raw := range []string{modelAt, routeAt} {
				if raw != "" {
					stamp, err := parseTime(raw)
					if err != nil || stamp.After(e.Checked) {
						stale = true
					}
				}
			}
			switch {
			case hash != suite.SuiteHash || e.Challenge.Protocol != challengeProtocol || e.Challenge.Digest != challengeDigest():
				m.Status = "protocol_changed_or_incomplete"
			case e.Checked.IsZero() || e.Checked.After(now) || !e.Expires.After(now) || e.Expires.After(e.Checked.AddDate(0, 0, 30)):
				m.Status = "expired"
			case stale || e.Model != m.Model || e.Provider != provider || e.Score.Model != key || e.Score.Route != route || e.Score.Reasoning != strconv.FormatBool(reasoning) || e.Score.Protocol != proto+"/submit_evaluation.v1":
				m.Status = "configuration_changed"
			default:
				m.Tier = challengeTier(e.Score.Passed, e.Challenge.Trials)
				m.Status = "diagnostic_only"
				if m.Tier == "unqualified" {
					m.Status = "failed"
				}
			}
		}
		m.ShadowAllowed = m.Status == "diagnostic_only" && (m.Tier == "research" || m.Tier == "review")
		out = append(out, m)
	}
	return out, rows.Err()
}

// Check the selected route after acquiring the model slot. An approval is
// tied to this exact agent version and diagnostic, never to a fallback model.
func (a *API) ShadowAdmission(ctx context.Context, agent, version int64, cfg *llm.ModelConfig) int64 {
	if cfg == nil || cfg.ModelID <= 0 || cfg.APIKey == "" {
		return 0
	}
	tx, err := a.store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return 0
	}
	defer tx.Rollback()
	var ok bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent a JOIN agent_version v ON v.agent_id=a.id JOIN llm_model m ON m.id=v.model_id JOIN llm_provider p ON p.id=m.provider_id WHERE a.status='enabled' AND a.id=? AND v.id=? AND m.id=? AND p.id=? AND m.model_key=? AND p.provider_key=? AND coalesce(p.api_protocol,'openai')=? AND coalesce(p.base_url,'')=? AND coalesce(m.reasoning,0)=? AND trim(p.api_key)=? AND v.id=(SELECT id FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC,id DESC LIMIT 1))`, agent, version, cfg.ModelID, cfg.ProviderID, cfg.ModelKey, cfg.ProviderKey, cfg.APIProtocol, cfg.BaseURL, cfg.Reasoning, cfg.APIKey).Scan(&ok)
	if err != nil || !ok {
		return 0
	}
	checks, err := modelChecks(ctx, tx, time.Now().UTC())
	if err != nil {
		return 0
	}
	for _, m := range checks {
		if m.Model == cfg.ModelID && m.ShadowAllowed {
			return m.Evaluation
		}
	}
	return 0
}

// Read one consistent OLTP snapshot. Never invoke a model, change schedules,
// or infer a release from a count of terminal jobs or a synthetic exam.
func (a *API) researchReadiness(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	isolated := research.ProbeWorker(ctx) == nil
	now := time.Now().UTC()
	tx, err := a.store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	checks, err := modelChecks(ctx, tx, now)
	if err != nil {
		return nil, err
	}
	reasons := []string{}
	delivery, err := deliveryStatus(ctx, tx)
	if err != nil {
		return nil, err
	}
	if delivery.Notifications+delivery.Emails > 0 {
		reasons = append(reasons, "存在待发或发送中的通知")
	}
	if delivery.ShadowActions > 0 {
		reasons = append(reasons, "存在影子业务动作记录")
	}
	qualified := len(checks) > 0
	for _, m := range checks {
		if m.Tier != "review" {
			qualified = false
		}
	}
	if !qualified {
		reasons = append(reasons, "模型诊断不足、配置已变更或已过期")
	}
	if os.Getenv("HISTOCK_DISABLE_OBSERVE") == "1" {
		reasons = append(reasons, "核验消费者已停用")
	}
	if !isolated {
		reasons = append(reasons, "动态计算隔离不可用")
	}
	var requested, done, active, unmatched, unsafe, missing int
	var checked, issue sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT requested,done,checked_at,issue,
 (SELECT count(*) FROM job_run WHERE status IN ('queued','prechecking','acquiring','committing','running'))+(SELECT count(*) FROM data_job_run WHERE status IN ('queued','running','prechecking')),
 (SELECT count(*) FROM research_claim c JOIN job_run j ON j.id=c.run_id WHERE j.status IN ('success','partial') AND NOT EXISTS(SELECT 1 FROM research_outcome o WHERE o.claim_id=c.claim_id)),
 (SELECT count(*) FROM job_run j WHERE j.scope_key IN ('trend_shadow','market_shadow','chip_shadow','relay_shadow') AND (j.formal IS NOT 0 OR j.side_effect_policy IS NOT 'none' OR EXISTS(SELECT 1 FROM job_run_output WHERE run_id=j.id) OR EXISTS(SELECT 1 FROM workbench_pool_entry WHERE source_run_id=j.id) OR EXISTS(SELECT 1 FROM sector_analysis_result WHERE run_id=j.id) OR EXISTS(SELECT 1 FROM market_analysis_result WHERE run_id=j.id) OR EXISTS(SELECT 1 FROM experience_proposal WHERE run_id=j.id))),
 (SELECT count(*) FROM job_run j WHERE j.scope_key IN ('trend_shadow','market_shadow','chip_shadow','relay_shadow') AND j.status='success' AND NOT EXISTS(SELECT 1 FROM research_shadow m WHERE m.run_id=j.id)) FROM research_watermark WHERE singleton=1`).Scan(&requested, &done, &checked, &issue, &active, &unmatched, &unsafe, &missing); err != nil {
		return nil, err
	}
	if active != 0 {
		reasons = append(reasons, "存在在途任务")
	}
	if requested != done || issue.Valid || !checked.Valid || unmatched != 0 {
		reasons = append(reasons, "核验水位、异常或未入账判断待核对")
	}
	if unsafe != 0 || missing != 0 {
		reasons = append(reasons, "影子隔离或证据清单异常")
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.domain,coalesce(o.status,'unrecorded'),count(*),count(DISTINCT c.for_date) FROM research_claim c JOIN job_run j ON j.id=c.run_id LEFT JOIN research_outcome o ON o.claim_id=c.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=c.claim_id) WHERE j.status IN ('success','partial') GROUP BY c.domain,o.status ORDER BY 1,2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := []map[string]any{}
	for rows.Next() {
		var domain, status string
		var n, days int
		if err := rows.Scan(&domain, &status, &n, &days); err != nil {
			return nil, err
		}
		counts = append(counts, map[string]any{"domain": domain, "status": status, "judgments": n, "distinct_dates": days})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	legacy := []map[string]any{}
	for _, code := range []string{"market_postclose_review", "workbench_experience_distill", "workbench_memory_cleanup"} {
		var on bool
		var cron string
		err := tx.QueryRowContext(ctx, `SELECT coalesce(enabled,0),coalesce(cron,'') FROM job_definition WHERE code=?`, code).Scan(&on, &cron)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		legacy = append(legacy, map[string]any{"code": code, "registered": err == nil, "enabled": on, "cron": cron})
	}
	trials, err := research.TrialsInSnapshot(ctx, tx, now)
	if err != nil {
		return nil, err
	}
	states := map[string]int{}
	for _, t := range trials {
		states[t.Validation.State]++
	}
	if states["validated"] == 0 {
		reasons = append(reasons, "没有通过独立留出窗口的经验")
	}
	// These checks require explicit acceptance evidence. No such publisher or
	// validated migration ledger exists yet, so the only safe mode is legacy.
	reasons = append(reasons, "尚未取得各域同截止盲评与正式业务放行证据", "尚未完成新旧待核清单交接和单发布者回退验收")
	return map[string]any{"delivery_locks": delivery, "shadow_modes": research.ShadowModes(), "isolated_compute": isolated, "as_of": now, "publisher": "legacy", "can_switch": false, "reasons": reasons, "models": checks, "in_flight": active, "requested": requested, "done": done, "checked_at": nullString(checked), "issue": nullString(issue), "unrecorded": unmatched, "shadow_write_anomalies": unsafe, "missing_manifests": missing, "outcomes": counts, "trial_states": states, "legacy_jobs": legacy}, nil
}
