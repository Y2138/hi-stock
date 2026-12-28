package ops

import (
	"database/sql"
	"encoding/json"
	"errors"
	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/research"
	"net/http"
	"time"
)

func (a *API) industrySnapshot(_ http.ResponseWriter, r *http.Request) (any, error) {
	at := time.Now().UTC()
	if r.URL.Query().Has("at") {
		var err error
		at, err = time.Parse(time.RFC3339Nano, r.URL.Query().Get("at"))
		if err != nil {
			return nil, badRequest("截止时点非法")
		}
	}
	var m research.Membership
	var err error
	if code := r.PathValue("concept"); code != "" {
		m, err = research.ConceptSnapshot(r.Context(), a.store, code, at)
	} else {
		m, err = research.IndustrySnapshot(r.Context(), a.store, r.PathValue("board"), at.In(time.FixedZone("CST", 28800)).Format(time.DateOnly), at)
	}
	if errors.Is(err, research.ErrMembership) {
		return nil, badRequest(err.Error())
	}
	return m, err
}
func (a *API) researchTrials(_ http.ResponseWriter, r *http.Request) (any, error) {
	return research.Trials(r.Context(), a.store.OLTP.Reader, time.Now().UTC())
}
func (a *API) withdrawTrial(_ http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Revision int  `json:"revision"`
		Confirm  bool `json:"confirm"`
	}
	if err := httpserver.ReadJSON(r, &input); err != nil {
		return nil, err
	}
	if !input.Confirm || input.Revision <= 0 || len(r.PathValue("id")) != 64 {
		return nil, badRequest("请确认要撤回的试验和当前版本")
	}
	err := research.WithdrawTrial(r.Context(), a.store, r.PathValue("id"), input.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("TRIAL_NOT_FOUND", "未找到该试验版本")
	}
	if errors.Is(err, research.ErrTrialConflict) {
		return nil, conflict("TRIAL_CHANGED", err.Error())
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"state": "withdrawn", "revision": input.Revision + 1}, nil
}
func (a *API) caseLinks(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	var id int64
	var err error
	if q.Has("run_id") {
		id, err = parsePositiveID(q.Get("run_id"), "run_id")
		if err != nil {
			return nil, err
		}
	}
	if id == 0 && q.Get("claim_id") == "" {
		return nil, badRequest("请给出来源判断或影子运行号")
	}
	return research.CaseLinks(r.Context(), a.store.OLTP.Reader, q.Get("claim_id"), id)
}
func (a *API) researchCases(_ http.ResponseWriter, r *http.Request) (any, error) {
	if r.URL.Query().Has("original") {
		if r.URL.Query().Get("original") != "1" || r.URL.Query().Has("at") {
			return nil, badRequest("原时点回看不能指定其他截止")
		}
		set, err := research.OriginalCases(r.Context(), a.store.OLTP.Reader, r.PathValue("claim"))
		if err != nil {
			return nil, notFound("CASE_UNAVAILABLE", "原时点案例不可用")
		}
		return set, nil
	}
	at := time.Now().UTC()
	if raw := r.URL.Query().Get("at"); raw != "" {
		v, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || v.After(at) {
			return nil, badRequest("截止时间非法")
		}
		at = v
	}
	set, err := research.FindCases(r.Context(), a.store.OLTP.Reader, r.PathValue("claim"), at)
	if err != nil {
		return nil, notFound("CASE_UNAVAILABLE", "案例不可用或未到可见时间")
	}
	return set, nil
}
func (a *API) disclosureReview(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	start, err := time.Parse(time.RFC3339Nano, q.Get("start"))
	if err != nil {
		return nil, badRequest("请给出带时区的观察起点")
	}
	now := time.Now().UTC()
	at := now
	if q.Get("at") != "" {
		at, err = time.Parse(time.RFC3339Nano, q.Get("at"))
		if err != nil || at.After(now) {
			return nil, badRequest("截止时间非法")
		}
	}
	c := research.DisclosureClaim{Code: q.Get("code"), ReportPeriod: q.Get("period"), ForDate: q.Get("end"), PublishedAt: start}
	if c.Validate() != nil || at.Before(start) {
		return nil, badRequest("代码、报告期或观察窗口非法")
	}
	out, err := research.EvaluateDisclosure(r.Context(), a.store.OLTP.Reader, c, at)
	if err != nil {
		return nil, err
	}
	return map[string]any{"retrospective_only": true, "as_of": at, "result": out}, nil
}

func (a *API) researchOutcomes(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, err := parseLimit(r, 50, 200)
	if err != nil {
		return nil, err
	}
	var runID any
	if raw := r.URL.Query().Get("run_id"); raw != "" {
		id, err := parsePositiveID(raw, "run_id")
		if err != nil {
			return nil, err
		}
		runID = id
	}
	ctx := r.Context()
	tx, err := a.store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var requested, done int64
	var stamp, issue sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT requested,done,checked_at,issue FROM research_watermark WHERE singleton=1`).Scan(&requested, &done, &stamp, &issue); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.claim_id,c.run_id,c.domain,c.body,
 (SELECT json_group_array(json_object('revision',revision,'status',status,'evaluator',evaluator,'fact_version',fact_version,'observed_at',observed_at,'result',json(body)) ORDER BY revision DESC) FROM research_outcome o WHERE o.claim_id=c.claim_id)
 FROM research_claim c JOIN job_run r ON r.id=c.run_id WHERE (?1 IS NULL OR c.run_id=?1) AND r.status IN ('success','partial') ORDER BY c.for_date DESC,c.run_id DESC,c.claim_id LIMIT ?2`, runID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, domain, claim, history string
		var run int64
		if err := rows.Scan(&id, &run, &domain, &claim, &history); err != nil {
			return nil, err
		}
		items = append(items, map[string]any{"claim_id": id, "run_id": run, "domain": domain, "claim": json.RawMessage(claim), "revisions": json.RawMessage(history)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"requested": requested, "done": done, "checked_at": nullString(stamp), "issue": nullString(issue), "items": items}, nil
}
