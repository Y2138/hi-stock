package research

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// CaseUse records an influence on a shadow finding only. It does not promote a
// method, update a model, or treat agreement with another model as evidence.
type CaseUse struct {
	ID       string `json:"claim_id"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Impact   string `json:"impact"`
}

func (s *Session) Recall(ctx context.Context, sh *Shadow, code string) (CaseSet, error) {
	var empty CaseSet
	if s.scope.Grant != MarketGrant || s.scope != sh.Scope || !slices.Contains([]string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}, code) || sh.ForDate == "" {
		return empty, errors.New("INVALID_SCOPE")
	}
	if prior, ok := sh.Recalled[code]; ok {
		// Keep the original use trace, but never return a cached numeric hint
		// after withdrawal or source correction during a multi-turn run.
		if prior.Lesson != nil {
			var body string
			var anchor MarketClaim
			previous := prior.Lesson
			prior.Lesson = nil
			err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT c.body FROM research_claim c JOIN job_run j ON j.id=c.run_id WHERE c.claim_id=? AND c.domain='market' AND j.formal=1 AND j.status IN ('success','partial')`, prior.Anchor).Scan(&body)
			if err == nil && json.Unmarshal([]byte(body), &anchor) == nil && anchor.ID == prior.Anchor && anchor.Code == code && anchor.ForDate == sh.ForDate {
				if hint, err := recallHint(ctx, s.store.OLTP.Reader, sh, anchor); err == nil && hint != nil && *hint == *previous {
					prior.Lesson = hint
				}
			}
		}
		return prior, nil
	}
	// No caller-selected run or date. Only public numerical forecast fields from
	// the corresponding task may anchor retrieval, not private agent memories.
	rows, err := s.store.OLTP.Reader.QueryContext(ctx, `SELECT c.body FROM research_claim c JOIN job_run r ON c.run_id=r.id WHERE c.domain='market' AND r.formal=1 AND r.status IN ('success','partial') AND c.for_date=? AND json_extract(c.body,'$.kind')='postclose' AND json_extract(c.body,'$.code')=? ORDER BY c.run_id DESC`, sh.ForDate, code)
	if err != nil {
		return empty, errors.New("CASE_READ_FAILED")
	}
	defer rows.Close()
	var anchor MarketClaim
	for rows.Next() {
		var raw string
		var c MarketClaim
		if rows.Scan(&raw) != nil {
			return empty, errors.New("CASE_READ_FAILED")
		}
		if json.Unmarshal([]byte(raw), &c) == nil && !c.FinishedAt.After(s.scope.At) && c.Code == code && c.Kind == "postclose" && c.ForDate == sh.ForDate {
			anchor = c
			break
		}
	}
	rows.Close()
	if rows.Err() != nil || anchor.ID == "" {
		return empty, errors.New("NO_VISIBLE_ANCHOR: 当前无已发布的同日盘后预测，不用历史补齐")
	}
	set, err := FindCases(ctx, s.store.OLTP.Reader, anchor.ID, s.scope.At)
	if err != nil {
		return empty, errors.New("CASE_READ_FAILED")
	}
	if sh.Recalled == nil {
		sh.Recalled = map[string]CaseSet{}
	}
	if sh.AllowHints {
		hint, err := recallHint(ctx, s.store.OLTP.Reader, sh, anchor)
		if err == nil {
			set.Lesson = hint
		} else {
			sh.Issues = append(sh.Issues, "LESSON_UNAVAILABLE")
		}
	}
	sh.Recalled[code] = set
	return set, nil
}

func (sh *Shadow) checkUses(f Finding) error {
	if sh.Scope.Grant != MarketGrant && (len(f.CaseUses) > 0 || len(sh.Recalled) > 0) || sh.Scope.Grant == MarketGrant && f.Forecast != nil {
		return errors.New("SUBMISSION_REJECTED: 非授权领域")
	}
	visible := map[string]bool{}
	for _, set := range sh.Recalled {
		for _, c := range set.Cases {
			if c.Revision > 0 && c.Result != nil && c.Result.ActualPct != nil && slices.Contains([]string{"supported", "refuted", "mixed"}, c.Status) {
				visible[c.ID] = true
			}
		}
	}
	for _, u := range f.CaseUses {
		if !visible[u.ID] || !slices.Contains([]string{"adopt", "reject", "defer"}, u.Decision) || strings.TrimSpace(u.Reason) == "" || strings.TrimSpace(u.Impact) == "" || len(u.Reason) > 800 || len(u.Impact) > 800 {
			return errors.New("SUBMISSION_REJECTED: 仅引用本轮可见已核案例，每条给出唯一取舍、理由与影响")
		}
		delete(visible, u.ID)
	}
	if len(visible) > 0 {
		return errors.New("SUBMISSION_REJECTED: 所有已召回且有实际收益的案例都要说明采用、拒绝或保留，不可只选支持例")
	}
	return nil
}
