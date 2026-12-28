package research

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

type Finding struct {
	Citations      []Citation        `json:"citations,omitempty"`
	Revision       *RevisionDecision `json:"revision,omitempty"`
	Conclusion     string            `json:"conclusion"`
	Population     string            `json:"population"`
	Counterexample string            `json:"counterexample"`
	Invalidation   string            `json:"invalidation"`
	Gaps           string            `json:"gaps"`
	Handles        []string          `json:"handles"`
	Forecast       *Forecast         `json:"forecast,omitempty"`
	CaseUses       []CaseUse         `json:"case_uses,omitempty"`
	Hypothesis     *Hypothesis       `json:"hypothesis,omitempty"`
}

type Shadow struct {
	AllowHints   bool                `json:"-"`
	EvaluationID int64               `json:"evaluation_id,omitempty"`
	Template     string              `json:"conclusion_template,omitempty"`
	Origin       *FrozenOrigin       `json:"origin,omitempty"`
	Reassessment *Reassessment       `json:"reassessment,omitempty"`
	Scope        Scope               `json:"scope"`
	ModelID      int64               `json:"model_id"`
	AgentVersion int64               `json:"agent_version"`
	Question     string              `json:"question"`
	Evidence     map[string]Evidence `json:"evidence"`
	Finding      *Finding            `json:"finding"`
	Issues       []string            `json:"issues"`
	ForDate      string              `json:"for_date,omitempty"`
	Recalled     map[string]CaseSet  `json:"recalled,omitempty"`
}

func (s *Shadow) Accept(f Finding) error {
	if s.Origin != nil && (f.Forecast != nil || f.Hypothesis != nil || f.Revision != nil || len(f.CaseUses) > 0) {
		return errors.New("SUBMISSION_REJECTED: 冻结对照仅限事后观察")
	}
	if err := s.checkRevision(f); err != nil {
		return err
	}
	if _, err := s.hypothesisSource(f.Hypothesis); err != nil {
		return err
	}
	if err := s.checkUses(f); err != nil {
		return err
	}
	for _, text := range []string{f.Conclusion, f.Population, f.Counterexample, f.Invalidation, f.Gaps} {
		if strings.TrimSpace(text) == "" || len(text) > 3000 {
			return errors.New("SUBMISSION_REJECTED: 需结论、母集、反证、撤回条件及缺口")
		}
	}
	if len(f.Handles) == 0 || len(f.Handles) > 12 {
		return errors.New("SUBMISSION_REJECTED: 需引用本轮非空计算结果")
	}
	seen := map[string]bool{}
	for _, h := range f.Handles {
		e, ok := s.Evidence[h]
		if !ok || e.Scope != s.Scope || e.Analysis == nil || e.Rows == 0 || seen[h] {
			return errors.New("SUBMISSION_REJECTED: 引用需为本分支非空计算句柄，不要重复或引用原数据")
		}
		seen[h] = true
	}
	s.Finding = &f
	return nil
}
func (s *Shadow) Save(ctx context.Context, store *storage.Store) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	ref, _, err := store.Blobs.Put(data)
	if err != nil {
		return err
	}
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		stamp := time.Now().UTC()
		if s.Scope.Mode() == "" {
			return errors.New("INVALID_SCOPE")
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO research_shadow(run_id,manifest_ref,created_at) SELECT id,?,? FROM job_run WHERE id=? AND scope_key=? AND formal=0 AND side_effect_policy='none' AND attempt_count=? AND status IN ('running','acquiring')`, ref, stamp.Format(time.RFC3339Nano), s.Scope.RunID, s.Scope.Mode(), s.Scope.Attempt)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.New("SHADOW_SCOPE_CHANGED")
		}
		if err := s.saveCaseLinks(ctx, tx); err != nil {
			return err
		}
		if s.Finding != nil && s.Finding.Forecast != nil {
			return s.registerForecast(ctx, tx, stamp)
		}
		if s.Finding != nil && s.Finding.Hypothesis != nil {
			return s.registerTrial(ctx, tx, stamp)
		}
		return nil
	})
}
func LoadShadow(ctx context.Context, store *storage.Store, id int64) (Shadow, error) {
	var ref string
	var s Shadow
	var mode string
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT manifest_ref,r.scope_key FROM research_shadow m JOIN job_run r ON r.id=m.run_id WHERE r.id=? AND r.scope_key IN ('trend_shadow','market_shadow','chip_shadow','relay_shadow') AND r.formal=0 AND r.side_effect_policy='none'`, id).Scan(&ref, &mode)
	if err != nil {
		return s, err
	}
	raw, err := store.Blobs.Get(ref)
	if err != nil || storage.BlobPrefix+digest(raw) != ref {
		return s, errors.New("EVIDENCE_UNAVAILABLE")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&s) != nil || s.Scope.RunID != id || s.Scope.Mode() != mode {
		return Shadow{}, errors.New("EVIDENCE_MISMATCH")
	}
	return s, nil
}
func (s Shadow) Report() string {
	if s.Finding == nil {
		return "影子研究未完成，不参与正式发布。"
	}
	f := s.Finding
	title := map[string]string{TrendGrant: "趋势", MarketGrant: "大盘", ChipGrant: "筹码短线", RelayGrant: "情绪接力"}[s.Scope.Grant]
	text := fmt.Sprintf("# %s影子研究 · 未经主审，不入池\n\n%s\n\n%s\n\n母集与口径：%s\n\n反例：%s\n\n撤回条件：%s\n\n缺口：%s\n\n证据：%s", title, s.Question, f.Conclusion, f.Population, f.Counterexample, f.Invalidation, f.Gaps, strings.Join(f.Handles, "、"))
	for _, u := range f.CaseUses {
		text += fmt.Sprintf("\n\n案例 %s（%s）：%s；影响：%s", u.ID, u.Decision, u.Reason, u.Impact)
	}
	return text
}
